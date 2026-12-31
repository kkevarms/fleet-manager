//go:build !windows

package fsperm

import (
	"os"
	"path/filepath"
	"strings"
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

// privateDir is a folder in the shape the checks insist on. t.TempDir() makes
// its folder 0777 minus the umask, so under a loose umask (002 on stock Ubuntu)
// it would be refused as writable by others.
func privateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPrivateDirRules(t *testing.T) {
	dir := privateDir(t)
	if err := CheckPrivateDir(dir); err != nil {
		t.Fatalf("a private folder was refused: %v", err)
	}
	for _, mode := range []os.FileMode{0o770, 0o707, 0o777, 0o720} {
		os.Chmod(dir, mode)
		if err := CheckPrivateDir(dir); err == nil || !strings.Contains(err.Error(), "writable by other users") {
			t.Errorf("mode %o accepted: %v", mode, err)
		}
	}
	os.Chmod(dir, 0o755) // readable by others is fine for a folder
	if err := CheckPrivateDir(dir); err != nil {
		t.Errorf("mode 755 refused: %v", err)
	}
	file := filepath.Join(dir, "f")
	os.WriteFile(file, nil, 0o600)
	if err := CheckPrivateDir(file); err == nil {
		t.Error("a file was accepted as a folder")
	}
	if err := CheckPrivateDir(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing folder was accepted")
	}
}

func TestSecretFileRules(t *testing.T) {
	dir := privateDir(t)
	f := filepath.Join(dir, "secret")
	os.WriteFile(f, []byte("x"), 0o600)
	if err := CheckSecretFile(f, "FIXME"); err != nil {
		t.Fatalf("private secret refused: %v", err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660} {
		os.Chmod(f, mode)
		err := CheckSecretFile(f, "do the fix")
		if err == nil || !strings.Contains(err.Error(), "accessible to other users") || !strings.Contains(err.Error(), "do the fix") {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
}

// A folder another user owns is theirs to rearrange even at mode 0755: they
// could swap in their own secret or program.
func TestFilesOwnedByAnotherUserAreRefused(t *testing.T) {
	needRoot(t)
	dir := privateDir(t)
	mustChown(t, dir, nobody)
	if err := CheckPrivateDir(dir); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("folder owned by another user accepted: %v", err)
	}
	dir = privateDir(t)
	f := filepath.Join(dir, "secret")
	os.WriteFile(f, []byte("x"), 0o600)
	mustChown(t, f, nobody)
	err := CheckSecretFile(f, "run: chmod 600 "+f)
	if err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("secret owned by another user accepted: %v", err)
	}
	// the owner is what is wrong, so the caller's mode fix would be a red herring
	if err != nil && strings.Contains(err.Error(), "chmod") {
		t.Errorf("an ownership problem was met with a chmod hint: %v", err)
	}
}

func TestRunnableMustBeTrusted(t *testing.T) {
	dir := privateDir(t)
	bin := filepath.Join(dir, "miner")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckRunnable(bin); err != nil {
		t.Fatalf("a private executable should pass: %v", err)
	}
	os.Chmod(bin, 0o644)
	if err := CheckRunnable(bin); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Errorf("non-executable accepted: %v", err)
	}
	for _, mode := range []os.FileMode{0o757, 0o707, 0o777} {
		os.Chmod(bin, mode)
		if err := CheckRunnable(bin); err == nil {
			t.Errorf("binary mode %o accepted", mode)
		}
	}
	os.Chmod(bin, 0o755)

	if os.Geteuid() == 0 {
		// as root, group write is a hole too (a normal user's own group is not)
		os.Chmod(bin, 0o775)
		if err := CheckRunnable(bin); err == nil {
			t.Error("group-writable binary accepted for a root agent")
		}
		os.Chmod(bin, 0o755)
		mustChown(t, bin, nobody)
		if err := CheckRunnable(bin); err == nil || !strings.Contains(err.Error(), "uid") {
			t.Errorf("binary owned by another user accepted: %v", err)
		}
		mustChown(t, bin, 0)
		mustChown(t, dir, nobody)
		if err := CheckRunnable(bin); err == nil {
			t.Error("binary in a folder owned by another user accepted")
		}
		mustChown(t, dir, 0)
	}
	os.Chmod(dir, 0o777)
	if err := CheckRunnable(bin); err == nil {
		t.Error("binary in a world-writable folder accepted")
	}
	os.Chmod(dir, 0o700)
	os.Remove(bin)
	os.Mkdir(bin, 0o755)
	if err := CheckRunnable(bin); err == nil {
		t.Error("a folder was accepted as a program")
	}
}

func TestDefaultDirHonoursOverride(t *testing.T) {
	want := t.TempDir()
	t.Setenv("X_TEST_DIR", want)
	got, err := DefaultDir("X_TEST_DIR", "app", "App")
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
	t.Setenv("X_TEST_DIR", "")
	got, err = DefaultDir("X_TEST_DIR", "app", "App")
	if err != nil || !strings.HasSuffix(got, "app") {
		t.Errorf("default dir %q, %v", got, err)
	}
}
