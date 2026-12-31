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

// A folder another user owns is theirs to rearrange even at mode 0755: they
// could swap in their own token file or miner binary.
func TestLayoutRefusesFoldersAndTokensOwnedByAnotherUser(t *testing.T) {
	needRoot(t)
	root := privateTempDir(t)
	os.Chown(root, nobody, nobody)
	if err := newLayout(root).prepare(); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("data folder owned by another user accepted: %v", err)
	}

	// each subfolder is checked too, not just the root
	root = privateTempDir(t)
	l := newLayout(root)
	if err := l.prepare(); err != nil {
		t.Fatal(err)
	}
	os.Chown(l.MinersDir, nobody, nobody)
	if err := l.prepare(); err == nil {
		t.Error("miners folder owned by another user accepted")
	}

	// a token file the other user owns, even at 0600, is theirs to choose
	root = privateTempDir(t)
	tokenPath := filepath.Join(root, "agent.token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("a", 43)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chown(tokenPath, nobody, nobody)
	if _, _, err := ensureToken(tokenPath); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("token file owned by another user accepted: %v", err)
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
