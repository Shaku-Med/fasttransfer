package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSocialArgsForMP3(t *testing.T) {
	page := "https://youtu.be/abcdefghijk"
	args := socialArgs(page, filepath.Join(string(filepath.Separator), "save"), filepath.Join("app", "ffmpeg.exe"), true)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-x", "--audio-format mp3", "--ffmpeg-location", "-f bestaudio/best"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	if strings.Contains(joined, "--merge-output-format") || args[len(args)-1] != page || args[len(args)-2] != "--" {
		t.Fatalf("got %v", args)
	}
}

func TestSocialMP3NeedsFFmpeg(t *testing.T) {
	mux := testServer(t).routes()
	oldYT, oldFF := lookupYT, lookupFF
	lookupYT = func() string { return "yt-dlp" }
	lookupFF = func() string { return "" }
	defer func() { lookupYT, lookupFF = oldYT, oldFF }()
	w := serve(mux, deskReq("POST", "/api/social", `{"url":"https://youtu.be/abcdefghijk","mp3":true}`))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ffmpeg") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestMP3NameNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	if got, _ := mp3Name(dir, "clip.webm"); got != "clip.mp3" {
		t.Fatal(got)
	}
	_ = os.WriteFile(filepath.Join(dir, "clip.mp3"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "clip (2).mp3"), []byte("x"), 0o644)
	if got, _ := mp3Name(dir, "clip.webm"); got != "clip (3).mp3" {
		t.Fatal(got)
	}
}

func TestDeskMP3RefusesWhatIsNotAVideoInside(t *testing.T) {
	s := testServer(t)
	mux := s.routes()
	mp3Limit = newLimiter(1000, 1000)
	root := saveRoot()
	_ = os.WriteFile(filepath.Join(root, "files", "notes.txt"), []byte("hi"), 0o644)
	outside := filepath.Join(t.TempDir(), "x.mp4")
	_ = os.WriteFile(outside, []byte("x"), 0o644)
	for _, body := range []string{
		`{"action":"start","path":"files/notes.txt"}`,
		`{"action":"start","path":"../x.mp4"}`,
		`{"action":"start","path":` + mustJSON(outside) + `}`,
		`{"action":"start","path":"files/missing.mp4"}`,
		`{"action":"burn","path":"files/a.mp4"}`,
	} {
		if w := serve(mux, deskReq("POST", "/api/desk/mp3", body)); w.Code != http.StatusBadRequest {
			t.Errorf("%s got %d %s", body, w.Code, w.Body)
		}
	}
	if w := serve(mux, phoneReq("POST", "/api/desk/mp3", `{"action":"start","path":"files/a.mp4"}`)); w.Code == http.StatusAccepted {
		t.Fatal("a phone must not start this")
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Runs the real ffmpeg: a VP9 and Opus clip comes out as an MP3 beside it,
// and the video itself is left alone.
func TestExtractMP3FromVideo(t *testing.T) {
	ff := findBin("ffmpeg")
	if ff == "" {
		t.Skip("no ffmpeg")
	}
	if !mp3Encoder(ff) {
		t.Skip("this ffmpeg has no MP3 encoder")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	make := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=3",
		"-f", "lavfi", "-i", "sine=duration=3", "-c:v", "mpeg4", "-c:a", "aac", "-shortest", src)
	if out, err := make.CombinedOutput(); err != nil {
		t.Skipf("could not make a sample: %s", out)
	}
	var last float64
	name, err := extractMP3(context.Background(), ff, dir, src, func(p float64) { last = p })
	if err != nil {
		t.Fatal(err)
	}
	if name != "clip.mp3" {
		t.Fatal(name)
	}
	p := probeMedia(context.Background(), ff, filepath.Join(dir, name))
	if p.audio != "mp3" || p.video != "" || p.seconds < 2 {
		t.Fatalf("mp3 holds %+v", p)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("the video must stay")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".converting-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	if last <= 0 {
		t.Fatal("no progress was reported")
	}

	silent := filepath.Join(dir, "silent.mp4")
	make = exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=1", "-c:v", "mpeg4", silent)
	if make.Run() == nil {
		if _, err := extractMP3(context.Background(), ff, dir, silent, func(float64) {}); err == nil || !strings.Contains(err.Error(), "no sound") {
			t.Fatalf("silent video gave %v", err)
		}
	}
}

func TestDeskMP3EndToEnd(t *testing.T) {
	ff := findBin("ffmpeg")
	if ff == "" || !mp3Encoder(ff) {
		t.Skip("no ffmpeg with MP3")
	}
	s := testServer(t)
	mux := s.routes()
	mp3Limit = newLimiter(1000, 1000)
	src := filepath.Join(saveRoot(), "files", "talk.mkv")
	make := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "mpeg4", "-c:a", "aac", "-shortest", src)
	if out, err := make.CombinedOutput(); err != nil {
		t.Skipf("could not make a sample: %s", out)
	}
	if w := serve(mux, deskReq("POST", "/api/desk/mp3", `{"action":"start","path":"files/talk.mkv"}`)); w.Code != http.StatusAccepted {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	waitFor(t, "the MP3", func() bool { return !mp3Now.view().Running })
	if _, err := os.Stat(filepath.Join(saveRoot(), "files", "talk.mp3")); err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	evs, _ := hub.feedSinceLocked(0)
	hub.mu.Unlock()
	done := false
	for _, ev := range evs {
		if ev.Kind == "mp3" && ev.Text == "done" && ev.Path == "files/talk.mp3" {
			done = true
		}
	}
	if !done {
		t.Fatalf("no done event in %+v", evs)
	}
}
