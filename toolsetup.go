package main

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ulikunitz/xz"
)

// On Linux nothing ships inside the app, so a missing ffmpeg or yt-dlp can be
// fetched into FastTransfer's own folder with one click. No password and no
// package manager. Both come from the yt-dlp project's GitHub releases and
// are only kept when they match the SHA-256 that release publishes.

type toolSource struct {
	name    string // file name once installed
	sums    string // checksum file of the release
	asset   string // file listed in sums
	url     string
	archive bool // a tar.xz holding bin/<name>
	limit   int64
}

var (
	ytBase = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/"
	ffBase = "https://github.com/yt-dlp/FFmpeg-Builds/releases/download/latest/"

	toolHosts = map[string]bool{
		"github.com":                           true,
		"objects.githubusercontent.com":        true,
		"release-assets.githubusercontent.com": true,
	}
	toolSumRe   = regexp.MustCompile(`^([0-9a-f]{64}) [ *]?(\S+)$`)
	toolLimit   = newLimiter(0.5, 4)
	toolsDirFor = func() string {
		if appDir == "" {
			return ""
		}
		return filepath.Join(appDir, "tools")
	}
	fetchedMu  sync.RWMutex
	fetchedDir string
)

var toolSetupSupported = func() bool {
	return runtime.GOOS == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
}

func toolSources() []toolSource {
	yt, ff := "yt-dlp_linux", "ffmpeg-master-latest-linux64-gpl.tar.xz"
	if runtime.GOARCH == "arm64" {
		yt, ff = "yt-dlp_linux_aarch64", "ffmpeg-master-latest-linuxarm64-gpl.tar.xz"
	}
	return []toolSource{
		{name: "yt-dlp", sums: ytBase + "SHA2-256SUMS", asset: yt, url: ytBase + yt, limit: 200 << 20},
		{name: "ffmpeg", sums: ffBase + "checksums.sha256", asset: ff, url: ffBase + ff, archive: true, limit: 400 << 20},
	}
}

// useFetchedTools points tool lookups at FastTransfer's own tools folder
// when an earlier setup left them there.
func useFetchedTools() {
	if !toolSetupSupported() {
		return
	}
	dir := toolsDirFor()
	if dir == "" {
		return
	}
	for _, name := range []string{"yt-dlp", "ffmpeg"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			fetchedMu.Lock()
			fetchedDir = dir
			fetchedMu.Unlock()
			return
		}
	}
}

func fetchedTool(name string) string {
	fetchedMu.RLock()
	dir := fetchedDir
	fetchedMu.RUnlock()
	if dir == "" {
		return ""
	}
	p := filepath.Join(dir, name)
	if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 && (runtime.GOOS == "windows" || st.Mode()&0o111 != 0) {
		return p
	}
	return ""
}

type toolJob struct {
	mu      sync.Mutex
	running bool
	step    string
	percent float64
	err     string
	cancel  context.CancelFunc
}

type toolsView struct {
	Supported bool    `json:"supported"`
	YT        bool    `json:"yt"`
	FFmpeg    bool    `json:"ffmpeg"`
	Running   bool    `json:"running"`
	Step      string  `json:"step,omitempty"`
	Percent   float64 `json:"percent"`
	Error     string  `json:"error,omitempty"`
}

var toolsNow = &toolJob{}

func (j *toolJob) view() toolsView {
	yt, ff := lookupYT() != "", lookupFF() != ""
	j.mu.Lock()
	defer j.mu.Unlock()
	return toolsView{Supported: toolSetupSupported(), YT: yt, FFmpeg: ff, Running: j.running, Step: j.step, Percent: j.percent, Error: j.err}
}

func (j *toolJob) set(step string, pct float64) {
	j.mu.Lock()
	j.step, j.percent = step, pct
	j.mu.Unlock()
	hub.emit(feedEvent{Kind: "tools"})
}

func (j *toolJob) start() error {
	if !toolSetupSupported() {
		return errors.New("this PC gets its tools another way")
	}
	dir := toolsDirFor()
	if dir == "" {
		return errors.New("no folder to keep the tools in")
	}
	var need []toolSource
	for _, src := range toolSources() {
		if (src.name == "yt-dlp" && lookupYT() == "") || (src.name == "ffmpeg" && lookupFF() == "") {
			need = append(need, src)
		}
	}
	if len(need) == 0 {
		return errors.New("ffmpeg and yt-dlp are already set up")
	}
	j.mu.Lock()
	if j.running {
		j.mu.Unlock()
		return errors.New("setup is already running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	j.running, j.cancel, j.err, j.step, j.percent = true, cancel, "", "Starting", 0
	j.mu.Unlock()
	hub.emit(feedEvent{Kind: "tools"})
	go func() {
		defer cancel()
		err := os.MkdirAll(dir, 0o755)
		for _, src := range need {
			if err != nil {
				break
			}
			err = installTool(ctx, dir, src, j)
		}
		if err != nil && ctx.Err() != nil {
			err = errors.New("stopped")
		}
		fetchedMu.Lock()
		fetchedDir = dir
		fetchedMu.Unlock()
		encoderMu.Lock()
		encoderCache = map[string]string{}
		encoderMu.Unlock()
		j.mu.Lock()
		j.running, j.cancel, j.step, j.percent = false, nil, "", 0
		if err != nil {
			j.err = err.Error()
		}
		j.mu.Unlock()
		hub.emit(feedEvent{Kind: "tools"})
	}()
	return nil
}

func (j *toolJob) stop() {
	j.mu.Lock()
	if j.cancel != nil {
		j.cancel()
	}
	j.mu.Unlock()
}

var toolHTTP = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 || req.URL.Scheme != "https" || !toolHosts[req.URL.Hostname()] {
			return errors.New("download went somewhere unexpected")
		}
		return nil
	},
}

func toolGet(ctx context.Context, raw string) (*http.Response, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !toolHosts[u.Hostname()] {
		return nil, errors.New("download went somewhere unexpected")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "FastTransfer")
	res, err := toolHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not reach GitHub. Check the internet connection")
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("GitHub answered %d", res.StatusCode)
	}
	return res, nil
}

// wantSum reads the release's checksum file and returns the SHA-256 it lists
// for asset.
func wantSum(ctx context.Context, src toolSource) (string, error) {
	res, err := toolGet(ctx, src.sums)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(io.LimitReader(res.Body, 1<<20))
	for sc.Scan() {
		if m := toolSumRe.FindStringSubmatch(strings.TrimSpace(sc.Text())); m != nil && m[2] == src.asset {
			return m[1], nil
		}
	}
	return "", errors.New("the release does not list a checksum for " + src.name)
}

func installTool(ctx context.Context, dir string, src toolSource, j *toolJob) error {
	j.set("Checking "+src.name, 0)
	want, err := wantSum(ctx, src)
	if err != nil {
		return err
	}
	res, err := toolGet(ctx, src.url)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.ContentLength > src.limit {
		return errors.New(src.name + " is bigger than expected")
	}
	dl, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return errors.New("could not write in " + dir)
	}
	defer os.Remove(dl.Name())
	h := sha256.New()
	total := res.ContentLength
	var got int64
	last := time.Time{}
	buf := make([]byte, 256<<10)
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			got += int64(n)
			if got > src.limit {
				dl.Close()
				return errors.New(src.name + " is bigger than expected")
			}
			h.Write(buf[:n])
			if _, err := dl.Write(buf[:n]); err != nil {
				dl.Close()
				return errors.New("ran out of space for " + src.name)
			}
			if time.Since(last) > 500*time.Millisecond {
				last = time.Now()
				pct := 0.0
				if total > 0 {
					pct = float64(got) * 100 / float64(total)
				}
				j.set(fmt.Sprintf("Downloading %s · %.0f of %.0f MB", src.name, float64(got)/(1<<20), float64(total)/(1<<20)), pct)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			dl.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("the download of " + src.name + " broke off")
		}
	}
	if err := dl.Close(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return errors.New(src.name + " did not match its published checksum, so it was thrown away")
	}

	j.set("Setting up "+src.name, 100)
	final := filepath.Join(dir, src.name)
	tmp := final + ".new"
	_ = os.Remove(tmp)
	if src.archive {
		err = unpackTool(ctx, dl.Name(), src.name, tmp)
	} else {
		err = os.Rename(dl.Name(), tmp)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := toolRuns(ctx, tmp, src.name); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

const toolMaxBinary = 300 << 20

var toolMemberRe = regexp.MustCompile(`^(\./)?[A-Za-z0-9][A-Za-z0-9._-]*/bin/(ffmpeg)$`)

// unpackTool pulls bin/<name> out of a verified tar.xz and writes it to out.
// It is read in Go, so no system tar or xz is needed.
func unpackTool(ctx context.Context, archive, name, out string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	xr, err := xz.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return errors.New("the ffmpeg archive is damaged")
	}
	tr := tar.NewReader(xr)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return errors.New("the ffmpeg archive did not hold ffmpeg")
		}
		if err != nil {
			return errors.New("the ffmpeg archive is damaged")
		}
		m := toolMemberRe.FindStringSubmatch(hdr.Name)
		if m == nil || m[2] != name || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size <= 0 || hdr.Size > toolMaxBinary {
			return errors.New("the ffmpeg in the archive has an unexpected size")
		}
		w, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(w, io.LimitReader(tr, toolMaxBinary))
		closeErr := w.Close()
		if copyErr != nil || closeErr != nil || n != hdr.Size {
			return errors.New("could not unpack ffmpeg")
		}
		return nil
	}
}

// toolRuns makes sure the new file starts on this PC before it replaces
// anything.
var toolRuns = func(ctx context.Context, path, name string) error {
	flag := "--version"
	if name == "ffmpeg" {
		flag = "-version"
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := exec.CommandContext(cctx, path, flag).Run(); err != nil {
		return errors.New(name + " was downloaded but does not run on this PC")
	}
	return nil
}

func (s *server) deskTools(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, toolsNow.view())
}

func (s *server) deskToolsSet(w http.ResponseWriter, r *http.Request) {
	if !toolLimit.allow(clientIP(r)) {
		slowDown(w)
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if !readBody(w, r, &req) {
		return
	}
	var err error
	switch req.Action {
	case "start":
		err = toolsNow.start()
	case "stop":
		toolsNow.stop()
	default:
		err = errors.New("bad request")
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, toolsNow.view())
}
