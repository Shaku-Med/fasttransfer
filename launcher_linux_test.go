package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLauncherEntry(t *testing.T) {
	icon := "/home/me/.local/share/icons/hicolor/256x256/apps/fasttransfer.png"
	got, ok := launcherEntry("/home/me/Apps/FastTransfer/fasttransfer", icon)
	if !ok || !strings.Contains(got, "Exec=\"/home/me/Apps/FastTransfer/fasttransfer\"\n") || !strings.Contains(got, "Icon="+icon+"\n") {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{
		"fasttransfer",
		"/home/me/a\"b/fasttransfer",
		"/home/me/$HOME/fasttransfer",
		"/home/me/a`id`/fasttransfer",
		"/home/me/100%/fasttransfer",
		"/home/me/x\nExec=evil/fasttransfer",
		"/home/me/.cache/go-build/abc/exe/fasttransfer",
	} {
		if _, ok := launcherEntry(bad, icon); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestInstallLauncherWritesOnce(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	installLauncher()
	desktop := filepath.Join(data, "applications", "fasttransfer.desktop")
	if exe, _ := os.Executable(); strings.Contains(exe, "/go-build") || strings.HasPrefix(exe, os.TempDir()+"/") {
		if _, err := os.Stat(desktop); err == nil {
			t.Fatal("a test binary must not install a launcher")
		}
		return
	}
	if _, err := os.Stat(desktop); err != nil {
		t.Fatal(err)
	}
}
