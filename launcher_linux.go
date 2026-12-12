package main

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
)

//go:embed icon256.png
var launcherIcon []byte

// installLauncher puts FastTransfer in the desktop's app list, so after the
// first run it opens from Activities like any other app instead of the file
// manager handing the binary to whatever claims executables.
func installLauncher() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" || !filepath.IsAbs(data) {
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		data = filepath.Join(home, ".local", "share")
	}
	icon := filepath.Join(data, "icons", "hicolor", "256x256", "apps", "fasttransfer.png")
	entry, ok := launcherEntry(exe, icon)
	if !ok {
		return
	}
	if _, err := os.Stat(icon); err != nil {
		if os.MkdirAll(filepath.Dir(icon), 0o755) == nil {
			_ = writeAtom(icon, launcherIcon)
		}
	}
	desktop := filepath.Join(data, "applications", "fasttransfer.desktop")
	if old, err := os.ReadFile(desktop); err == nil && string(old) == entry {
		return
	}
	if os.MkdirAll(filepath.Dir(desktop), 0o755) == nil {
		_ = writeAtom(desktop, []byte(entry))
	}
}

// launcherEntry builds the .desktop file. Paths the desktop spec would need
// escaping for are skipped rather than risk a broken or misread Exec line,
// and so are throwaway builds from go run.
func launcherEntry(exe, icon string) (string, bool) {
	for _, p := range []string{exe, icon} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "\"`$\\%;\n\r\t") || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return "", false
		}
	}
	if strings.Contains(exe, "/go-build") || strings.HasPrefix(exe, os.TempDir()+"/") {
		return "", false
	}
	return "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=FastTransfer\n" +
		"Comment=Send files between this PC and your phone\n" +
		"Exec=\"" + exe + "\"\n" +
		"Icon=" + icon + "\n" +
		"Terminal=false\n" +
		"Categories=Network;FileTransfer;\n" +
		"StartupNotify=false\n", true
}
