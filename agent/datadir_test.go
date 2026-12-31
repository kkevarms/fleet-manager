package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func runtimeHasUnixModes() bool { return runtime.GOOS != "windows" }

func TestPrepareCreatesPrivateDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fleet")
	l := newLayout(root)
	if err := l.prepare(); err != nil {
		t.Fatal(err)
	}
	if !runtimeHasUnixModes() {
		return
	}
	for _, d := range []string{l.Root, l.MinersDir, l.LogsDir} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %o, want 700", d, fi.Mode().Perm())
		}
	}
}

func TestPrepareRefusesADirectoryOthersCanWrite(t *testing.T) {
	skipOnWindows(t)
	for _, mode := range []os.FileMode{0o770, 0o707, 0o777} {
		root := filepath.Join(t.TempDir(), "fleet")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, mode); err != nil {
			t.Fatal(err)
		}
		err := newLayout(root).prepare()
		if err == nil || !strings.Contains(err.Error(), "writable by other users") {
			t.Errorf("mode %o accepted: %v", mode, err)
		}
	}
	// readable by others is tolerated for the root (the token has its own check)
	root := filepath.Join(t.TempDir(), "fleet")
	os.Mkdir(root, 0o700)
	os.Chmod(root, 0o755)
	if err := newLayout(root).prepare(); err != nil {
		t.Errorf("mode 755 should be accepted: %v", err)
	}
}

func TestDefaultDataDirHonoursOverride(t *testing.T) {
	want := t.TempDir()
	t.Setenv("FLEET_AGENT_DATA", want)
	got, err := defaultDataDir()
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}
