//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const nobody = 65534

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to hand files to another user")
	}
}

func mustChown(t *testing.T, path string, uid int) {
	t.Helper()
	if err := os.Chown(path, uid, uid); err != nil {
		t.Fatal(err)
	}
}

// A folder another user owns is theirs to rearrange even at mode 0755: they
// could swap in their own token file or miner binary.
func TestFoldersAndSecretsOwnedByAnotherUserAreRefused(t *testing.T) {
	needRoot(t)
	root := privateTempDir(t)
	mustChown(t, root, nobody)
	if err := newLayout(root).prepare(); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("data folder owned by another user accepted: %v", err)
	}

	// each subfolder is checked too, not just the root
	root = privateTempDir(t)
	l := newLayout(root)
	if err := l.prepare(); err != nil {
		t.Fatal(err)
	}
	mustChown(t, l.MinersDir, nobody)
	if err := l.prepare(); err == nil {
		t.Error("miners folder owned by another user accepted")
	}

	// a token file the other user owns, even at 0600, is theirs to choose
	root = privateTempDir(t)
	tokenPath := filepath.Join(root, "agent.token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("a", 43)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustChown(t, tokenPath, nobody)
	if _, _, err := ensureToken(tokenPath); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("token file owned by another user accepted: %v", err)
	}
}

func TestMinerBinaryAndItsFolderMustBeTrusted(t *testing.T) {
	skipOnWindows(t)
	dir := privateTempDir(t)
	bin := filepath.Join(dir, "miner")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkRunnable(bin); err != nil {
		t.Fatalf("a private executable should pass: %v", err)
	}

	for _, mode := range []os.FileMode{0o757, 0o707, 0o777} {
		os.Chmod(bin, mode)
		if err := checkRunnable(bin); err == nil {
			t.Errorf("binary mode %o accepted", mode)
		}
	}
	os.Chmod(bin, 0o755)

	if os.Geteuid() == 0 {
		// as root, group write is a hole too (a normal user's own group is not)
		os.Chmod(bin, 0o775)
		if err := checkRunnable(bin); err == nil {
			t.Error("group-writable binary accepted for a root agent")
		}
		os.Chmod(bin, 0o755)

		mustChown(t, bin, nobody)
		if err := checkRunnable(bin); err == nil || !strings.Contains(err.Error(), "uid") {
			t.Errorf("binary owned by another user accepted: %v", err)
		}
		mustChown(t, bin, 0)
		mustChown(t, dir, nobody)
		if err := checkRunnable(bin); err == nil {
			t.Error("binary in a folder owned by another user accepted")
		}
		mustChown(t, dir, 0)
	}

	os.Chmod(dir, 0o777)
	if err := checkRunnable(bin); err == nil {
		t.Error("binary in a world-writable folder accepted")
	}
}

// The suite must not depend on the developer's umask (stock Ubuntu is 002).
func TestHelpersWorkUnderALooseUmask(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	e := newTestEnv(t)
	if code, _ := e.authed("GET", "/profiles", nil); code != 200 {
		t.Errorf("GET /profiles under umask 000: %d", code)
	}
}
