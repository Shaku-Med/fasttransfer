package main

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Saving just the sound of a video as an MP3 next to it. One at a time, so a
// lab PC is not swamped by several ffmpeg runs.

type mp3Job struct {
	mu      sync.Mutex
	running bool
	name    string
	percent float64
	cancel  context.CancelFunc
}

type mp3View struct {
	Running bool    `json:"running"`
	Name    string  `json:"name,omitempty"`
	Percent float64 `json:"percent"`
}

var (
	mp3Now        = &mp3Job{}
	mp3Limit      = newLimiter(1, 6)
	ffmpegMissing = func() string {
		if runtime.GOOS == "windows" {
			return "ffmpeg is missing. Put ffmpeg.exe in the same folder as FastTransfer"
		}
		return "ffmpeg is not set up yet. Press Set up tools on the Social media page"
	}()
)

func (j *mp3Job) view() mp3View {
	j.mu.Lock()
	defer j.mu.Unlock()
	return mp3View{Running: j.running, Name: j.name, Percent: j.percent}
}

func mp3Encoder(ff string) bool {
	encoderMu.Lock()
	defer encoderMu.Unlock()
	key := ff + "\x00mp3"
	if enc, ok := encoderCache[key]; ok {
		return enc != ""
	}
	cmd := exec.Command(ff, "-hide_banner", "-encoders")
	hideConsole(cmd)
	out, _ := cmd.Output()
	enc := ""
	if strings.Contains(string(out), " libmp3lame ") {
		enc = "libmp3lame"
	}
	encoderCache[key] = enc
	return enc != ""
}

// mp3Name picks name.mp3 beside the video, or name (2).mp3 and so on when
// that is taken, so nothing is ever overwritten.
func mp3Name(dir, video string) (string, error) {
	base := strings.TrimSuffix(video, filepath.Ext(video))
	for n := 1; n < 1000; n++ {
		name := base + ".mp3"
		if n > 1 {
			name = base + " (" + strconv.Itoa(n) + ").mp3"
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			return name, nil
		}
	}
	return "", errors.New("too many MP3s with that name already")
}

// extractMP3 writes the first sound track of src as an MP3 in dir and returns
// its name. It works on a hidden temp file and only renames it into place
// once ffmpeg has finished, so a cancelled run leaves nothing behind.
func extractMP3(ctx context.Context, ff, dir, src string, progress func(float64)) (string, error) {
	p := probeMedia(ctx, ff, src)
	if p.audio == "" {
		return "", errors.New("this video has no sound to save")
	}
	if !mp3Encoder(ff) {
		return "", errors.New("this copy of ffmpeg cannot make MP3s")
	}
	name, err := mp3Name(dir, filepath.Base(src))
	if err != nil {
		return "", err
	}
	tmp := filepath.Join(dir, ".converting-"+name)
	_ = os.Remove(tmp)
	cmd := exec.CommandContext(ctx, ff, "-hide_banner", "-nostdin", "-y", "-i", src,
		"-map", "0:a:0", "-vn", "-sn", "-dn", "-map_metadata", "0", "-c:a", "libmp3lame", "-q:a", "2",
		"-progress", "pipe:1", "-nostats", "-f", "mp3", tmp)
	hideConsole(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", errors.New("could not start ffmpeg")
	}
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if m := ffTimeRe.FindStringSubmatch(strings.TrimSpace(sc.Text())); m != nil && p.seconds > 0 {
			us, _ := strconv.ParseFloat(m[1], 64)
			progress(min(99, us/1e4/p.seconds))
		}
	}
	if err := cmd.Wait(); err != nil {
		_ = os.Remove(tmp)
		if ctx.Err() != nil {
			return "", errors.New("stopped")
		}
		return "", errors.New("ffmpeg could not read the sound in this video")
	}
	// The name was free when picked; check again in case something arrived since.
	if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
		if name, err = mp3Name(dir, filepath.Base(src)); err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmp)
		return "", errors.New("could not save the MP3")
	}
	return name, nil
}

func (s *server) deskMP3Status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, mp3Now.view())
}

func (s *server) deskMP3(w http.ResponseWriter, r *http.Request) {
	if !mp3Limit.allow(clientIP(r)) {
		slowDown(w)
		return
	}
	var req struct {
		Action string `json:"action"`
		Path   string `json:"path"`
	}
	if !readBody(w, r, &req) {
		return
	}
	if req.Action == "stop" {
		mp3Now.mu.Lock()
		if mp3Now.cancel != nil {
			mp3Now.cancel()
		}
		mp3Now.mu.Unlock()
		writeJSON(w, http.StatusOK, mp3Now.view())
		return
	}
	if req.Action != "start" || len(req.Path) > 4096 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	rel, full, info, err := entryInside(req.Path)
	if err != nil || !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 || fileKind(info.Name(), false) != "video" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "only a video file can be saved as MP3"})
		return
	}
	ff := lookupFF()
	if ff == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": ffmpegMissing})
		return
	}
	mp3Now.mu.Lock()
	if mp3Now.running {
		mp3Now.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another MP3 is still being made"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	mp3Now.running, mp3Now.name, mp3Now.percent, mp3Now.cancel = true, info.Name(), 0, cancel
	mp3Now.mu.Unlock()
	hub.emit(feedEvent{Kind: "mp3", Text: "start", Name: info.Name()})

	parent := ""
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		parent = rel[:i]
	}
	go func() {
		defer cancel()
		var last time.Time
		name, err := extractMP3(ctx, ff, filepath.Dir(full), full, func(pct float64) {
			mp3Now.mu.Lock()
			mp3Now.percent = pct
			mp3Now.mu.Unlock()
			if time.Since(last) > 700*time.Millisecond {
				last = time.Now()
				hub.emit(feedEvent{Kind: "mp3", Text: "progress", Name: info.Name()})
			}
		})
		mp3Now.mu.Lock()
		mp3Now.running, mp3Now.cancel, mp3Now.percent = false, nil, 0
		mp3Now.mu.Unlock()
		if err != nil {
			hub.emit(feedEvent{Kind: "mp3", Text: "error", Name: info.Name(), Dest: err.Error()})
			return
		}
		newRel := name
		if parent != "" {
			newRel = parent + "/" + name
		}
		hub.emit(feedEvent{Kind: "mp3", Text: "done", Name: name, Path: newRel})
	}()
	writeJSON(w, http.StatusAccepted, mp3Now.view())
}
