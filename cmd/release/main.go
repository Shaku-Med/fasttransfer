// Command release builds FastTransfer for sharing and signs it so installed
// copies trust it as an update.
//
//	go run ./cmd/release -genkey        once, makes the signing key
//	go run ./cmd/release -version 1.2.0 builds and signs into release/
//
// Windows gets the app with ffmpeg and yt-dlp inside. Linux builds are plain
// static binaries that use ffmpeg and yt-dlp from the system when present.
//
// The private key lives outside the repo, in the user's profile. Lose it and
// installed copies can no longer be updated, so keep a backup somewhere safe.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var versionRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})$`)

// target is one download on the release page. The Windows names never
// change because copies already installed look for exactly those.
type target struct {
	goos, goarch, file, manifest string
	tags, ldflags                string
}

var targets = []target{
	{"windows", "amd64", "FastTransfer.exe", "update.json", "bundletools", "-H windowsgui "},
	{"linux", "amd64", "fasttransfer-linux-amd64", "update-linux-amd64.json", "", ""},
	{"linux", "arm64", "fasttransfer-linux-arm64", "update-linux-arm64.json", "", ""},
}

type manifest struct {
	App     string `json:"app"`
	Version string `json:"version"`
	File    string `json:"file"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		fail(err)
	}
	keyPath := flag.String("key", filepath.Join(home, ".fasttransfer", "release-key"), "signing key file")
	genkey := flag.Bool("genkey", false, "make a new signing key")
	version := flag.String("version", "", "version to build, like 1.2.0")
	flag.Parse()

	if *genkey {
		if err := makeKey(*keyPath); err != nil {
			fail(err)
		}
		return
	}
	if !versionRe.MatchString(*version) {
		fail(errors.New("give -version as three numbers, like 1.2.0"))
	}
	priv, err := readKey(*keyPath)
	if err != nil {
		fail(err)
	}
	pub := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	src, err := os.ReadFile("updater.go")
	if err != nil {
		fail(errors.New("run this from the FastTransfer folder"))
	}
	if !strings.Contains(string(src), `"`+pub+`"`) {
		fail(errors.New("updater.go does not hold this key's public half, so installed copies would refuse the release"))
	}

	out := "release"
	if err := os.MkdirAll(out, 0o755); err != nil {
		fail(err)
	}
	var files []string
	for _, t := range targets {
		if err := buildTarget(t, out, *version, priv); err != nil {
			fail(fmt.Errorf("%s/%s: %w", t.goos, t.goarch, err))
		}
		files = append(files, filepath.Join(out, t.file), filepath.Join(out, t.manifest), filepath.Join(out, t.manifest+".sig"))
		if t.goos == "linux" {
			archive := filepath.Join(out, t.file+".tar.gz")
			if err := packLinux(filepath.Join(out, t.file), archive); err != nil {
				fail(fmt.Errorf("%s/%s archive: %w", t.goos, t.goarch, err))
			}
			files = append(files, archive)
		}
	}
	fmt.Printf("Upload these to a GitHub release tagged v%s:\n  %s\n", *version, strings.Join(files, "\n  "))
}

func buildTarget(t target, out, version string, priv ed25519.PrivateKey) error {
	exe := filepath.Join(out, t.file)
	args := []string{"build", "-trimpath", "-ldflags", t.ldflags + "-s -w -X main.appVersion=" + version, "-o", exe}
	if t.tags != "" {
		args = append(args, "-tags", t.tags)
	}
	build := exec.Command("go", append(args, ".")...)
	build.Env = append(os.Environ(), "GOOS="+t.goos, "GOARCH="+t.goarch, "CGO_ENABLED=0")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		return err
	}
	size, sum, err := hashFile(exe)
	if err != nil {
		return err
	}
	body, err := json.Marshal(manifest{App: "fasttransfer", Version: version, File: t.file, Size: size, SHA256: sum})
	if err != nil {
		return err
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, body))
	if err := os.WriteFile(filepath.Join(out, t.manifest), body, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, t.manifest+".sig"), []byte(sig), 0o644); err != nil {
		return err
	}
	fmt.Printf("Built and signed %s (%.1f MB)\n", exe, float64(size)/(1<<20))
	return nil
}

const linuxReadme = `FastTransfer for Linux

Double-click fasttransfer to open it. After the first run it is in your app
list too, so you can start it from there.

If a double-click opens some other program instead, run it from a terminal:

    ./fasttransfer

Social media downloads and Save as MP3 need yt-dlp and ffmpeg. If they
are missing, press Set up tools on the Social media page and FastTransfer
fetches them for you, no password needed.
`

// packLinux wraps a Linux build in a tar.gz. Browsers drop the run
// permission from a plain download, which is why double-clicking the bare
// binary opens it in some other app. Inside the archive it stays runnable.
func packLinux(bin, archive string) error {
	data, err := os.ReadFile(bin)
	if err != nil {
		return err
	}
	f, err := os.Create(archive)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	now := time.Now().Truncate(time.Second)
	entries := []struct {
		name string
		mode int64
		body []byte
	}{
		{"FastTransfer/fasttransfer", 0o755, data},
		{"FastTransfer/README.txt", 0o644, []byte(linuxReadme)},
	}
	if err := tw.WriteHeader(&tar.Header{Name: "FastTransfer/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now}); err != nil {
		f.Close()
		return err
	}
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.body)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			f.Close()
			return err
		}
		if _, err := tw.Write(e.body); err != nil {
			f.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func makeKey(path string) error {
	if _, err := os.Stat(path); err == nil {
		return errors.New("a key already exists at " + path + ", delete it first if you really mean to replace it")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(priv)), 0o600); err != nil {
		return err
	}
	fmt.Printf("Saved the signing key to %s\nKeep a backup of it somewhere safe and never commit it.\nPut this public key in updater.go:\n%s\n", path, base64.StdEncoding.EncodeToString(pub))
	return nil
}

func readKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("no signing key at " + path + ", run with -genkey first")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("the signing key at " + path + " is damaged")
	}
	return ed25519.PrivateKey(key), nil
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "release:", err)
	os.Exit(1)
}
