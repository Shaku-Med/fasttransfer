package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/ulikunitz/xz"
)

type fakeToolHost struct {
	mu        sync.Mutex
	files     map[string][]byte
	sums      map[string]string
	redirects map[string]string
}

func (f *fakeToolHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if to, ok := f.redirects[r.URL.Path]; ok {
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	if lines, ok := f.sums[r.URL.Path]; ok {
		_, _ = w.Write([]byte(lines))
		return
	}
	if body, ok := f.files[r.URL.Path]; ok {
		_, _ = w.Write(body)
		return
	}
	http.NotFound(w, r)
}

func sumOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// makeFFmpegArchive builds a tar.xz laid out like the real ffmpeg release.
func makeFFmpegArchive(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	xw, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(xw)
	top := "ffmpeg-master-latest-linux64-gpl/"
	entries := []struct {
		name string
		body []byte
		dir  bool
	}{
		{top, nil, true},
		{top + "bin/", nil, true},
		{top + "bin/ffprobe", []byte("probe"), false},
		{top + "bin/ffmpeg", body, false},
		{top + "doc/ffmpeg.html", []byte("docs"), false},
	}
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.dir {
			hdr.Typeflag, hdr.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := xw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func toolsTest(t *testing.T) (http.Handler, *fakeToolHost, string) {
	t.Helper()
	s := testServer(t)
	gh := &fakeToolHost{files: map[string][]byte{}, sums: map[string]string{}, redirects: map[string]string{}}
	srv := httptest.NewTLSServer(gh)
	dir := filepath.Join(t.TempDir(), "tools")
	oldYTB, oldFFB, oldHosts, oldTransport := ytBase, ffBase, toolHosts, toolHTTP.Transport
	oldDirFor, oldRuns, oldSupported, oldYT, oldFF, oldLimit := toolsDirFor, toolRuns, toolSetupSupported, lookupYT, lookupFF, toolLimit
	ytBase = srv.URL + "/yt/"
	ffBase = srv.URL + "/ff/"
	toolHosts = map[string]bool{"127.0.0.1": true}
	toolHTTP.Transport = srv.Client().Transport
	toolsDirFor = func() string { return dir }
	toolRuns = func(context.Context, string, string) error { return nil }
	toolSetupSupported = func() bool { return true }
	lookupYT = func() string { return fetchedTool("yt-dlp") }
	lookupFF = func() string { return fetchedTool("ffmpeg") }
	toolLimit = newLimiter(1000, 1000)
	toolsNow = &toolJob{}
	fetchedMu.Lock()
	fetchedDir = ""
	fetchedMu.Unlock()
	t.Cleanup(func() {
		toolsNow.stop()
		waitFor(t, "setup to stop", func() bool { return !toolsNow.view().Running })
		srv.Close()
		ytBase, ffBase, toolHosts, toolHTTP.Transport = oldYTB, oldFFB, oldHosts, oldTransport
		toolsDirFor, toolRuns, toolSetupSupported, lookupYT, lookupFF, toolLimit = oldDirFor, oldRuns, oldSupported, oldYT, oldFF, oldLimit
		fetchedMu.Lock()
		fetchedDir = ""
		fetchedMu.Unlock()
	})
	return s.routes(), gh, dir
}

func serveTools(gh *fakeToolHost, yt, ff []byte) {
	srcs := toolSources()
	gh.files["/yt/"+srcs[0].asset] = yt
	gh.sums["/yt/SHA2-256SUMS"] = sumOf(yt) + "  " + srcs[0].asset + "\n" + strings.Repeat("0", 64) + "  yt-dlp.exe\n"
	gh.files["/ff/"+srcs[1].asset] = ff
	gh.sums["/ff/checksums.sha256"] = sumOf(ff) + "  " + srcs[1].asset + "\n"
}

func TestToolSetupFetchesAndChecksBoth(t *testing.T) {
	mux, gh, dir := toolsTest(t)
	yt := []byte("#!/bin/sh\necho yt\n")
	ffBody := []byte("#!/bin/sh\necho ff\n")
	serveTools(gh, yt, makeFFmpegArchive(t, ffBody))
	if w := serve(mux, deskReq("POST", "/api/desk/tools", `{"action":"start"}`)); w.Code != http.StatusOK {
		t.Fatalf("start got %d %s", w.Code, w.Body)
	}
	waitFor(t, "setup", func() bool { return !toolsNow.view().Running })
	v := toolsNow.view()
	if v.Error != "" || !v.YT || !v.FFmpeg {
		t.Fatalf("got %+v", v)
	}
	for name, want := range map[string][]byte{"yt-dlp": yt, "ffmpeg": ffBody} {
		p := filepath.Join(dir, name)
		got, err := os.ReadFile(p)
		st, _ := os.Stat(p)
		if err != nil || string(got) != string(want) || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o755) {
			t.Fatalf("%s: %q %v %v", name, got, err, st.Mode())
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".download-*")); len(left) != 0 {
		t.Fatalf("leftovers %v", left)
	}
	if lookupFF() != filepath.Join(dir, "ffmpeg") {
		t.Fatal("ffmpeg is not used after setup")
	}
	if w := serve(mux, deskReq("POST", "/api/desk/tools", `{"action":"start"}`)); w.Code != http.StatusBadRequest {
		t.Fatal("setup ran again with nothing missing")
	}
}

func TestToolSetupThrowsAwayABadDownload(t *testing.T) {
	_, gh, dir := toolsTest(t)
	serveTools(gh, []byte("real"), makeFFmpegArchive(t, []byte("ff")))
	gh.files["/yt/"+toolSources()[0].asset] = []byte("tampered")
	if err := toolsNow.start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "setup", func() bool { return !toolsNow.view().Running })
	if e := toolsNow.view().Error; !strings.Contains(e, "checksum") {
		t.Fatalf("got %q", e)
	}
	if _, err := os.Stat(filepath.Join(dir, "yt-dlp")); err == nil {
		t.Fatal("a file that failed its checksum was kept")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("left %v", entries)
	}
}

func TestToolSetupRefusesOtherHostsAndMissingSums(t *testing.T) {
	_, gh, _ := toolsTest(t)
	serveTools(gh, []byte("yt"), makeFFmpegArchive(t, []byte("ff")))
	gh.redirects["/yt/"+toolSources()[0].asset] = "https://example.com/evil"
	if err := toolsNow.start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "setup", func() bool { return !toolsNow.view().Running })
	if e := toolsNow.view().Error; !strings.Contains(e, "GitHub") && !strings.Contains(e, "unexpected") {
		t.Fatalf("redirect gave %q", e)
	}

	delete(gh.redirects, "/yt/"+toolSources()[0].asset)
	gh.sums["/yt/SHA2-256SUMS"] = strings.Repeat("a", 64) + "  something-else\n"
	if err := toolsNow.start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "setup", func() bool { return !toolsNow.view().Running })
	if e := toolsNow.view().Error; !strings.Contains(e, "does not list a checksum") {
		t.Fatalf("missing sum gave %q", e)
	}
}

func TestToolSetupIsDeskOnly(t *testing.T) {
	mux, _, _ := toolsTest(t)
	if w := serve(mux, phoneReq("POST", "/api/desk/tools", `{"action":"start"}`)); w.Code == http.StatusOK {
		t.Fatal("a phone must not start tool setup")
	}
	if w := serve(mux, deskReq("POST", "/api/desk/tools", `{"action":"rm"}`)); w.Code != http.StatusBadRequest {
		t.Fatal(w.Code)
	}
}

func TestToolMemberOnlyMatchesTheBinary(t *testing.T) {
	for _, ok := range []string{"ffmpeg-master-latest-linux64-gpl/bin/ffmpeg", "./ffmpeg-n7/bin/ffmpeg"} {
		if !toolMemberRe.MatchString(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"../bin/ffmpeg", "a/b/bin/ffmpeg", "-x/bin/ffmpeg", "x/bin/ffprobe", "/abs/bin/ffmpeg"} {
		if toolMemberRe.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestUnpackToolRefusesAnArchiveWithoutFFmpeg(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.tar.xz")
	_ = os.WriteFile(good, makeFFmpegArchive(t, []byte("ff")), 0o644)
	out := filepath.Join(dir, "ffmpeg")
	if err := unpackTool(context.Background(), good, "ffmpeg", out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out); string(got) != "ff" {
		t.Fatalf("got %q", got)
	}
	if err := unpackTool(context.Background(), good, "ffmpeg", out); err == nil {
		t.Fatal("an existing file was overwritten")
	}
	bad := filepath.Join(dir, "bad.tar.xz")
	_ = os.WriteFile(bad, []byte("not an archive"), 0o644)
	if err := unpackTool(context.Background(), bad, "ffmpeg", filepath.Join(dir, "x")); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("got %v", err)
	}
}
