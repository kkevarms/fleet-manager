package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenIsCreatedPrivateAndStable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.token")

	tok, created, err := ensureToken(path)
	if err != nil || !created {
		t.Fatalf("first call: tok=%q created=%v err=%v", tok, created, err)
	}
	if len(tok) < 43 {
		t.Errorf("token %q is shorter than 256 bits of base64url", tok)
	}
	if runtimeHasUnixModes() {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("token file mode = %o, want 600", fi.Mode().Perm())
		}
	}
	again, created, err := ensureToken(path)
	if err != nil || created || again != tok {
		t.Errorf("second call: tok=%q created=%v err=%v, want the same token and created=false", again, created, err)
	}
	other, _ := generateToken()
	if other == tok {
		t.Error("two generated tokens were equal")
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".agent.token.*"))
	if len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestWeakOrOpenTokenFilesAreRefused(t *testing.T) {
	skipOnWindows(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.token")

	if err := os.WriteFile(path, []byte("1234\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureToken(path); err == nil || !strings.Contains(err.Error(), "token rotate") {
		t.Errorf("short token accepted or unhelpful error: %v", err)
	}

	if err := os.WriteFile(path, []byte(strings.Repeat("a", 43)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureToken(path); err == nil || !strings.Contains(err.Error(), "accessible to other users") {
		t.Errorf("group-readable token accepted: %v", err)
	}

	if err := os.WriteFile(path, []byte(strings.Repeat("a", 40)+"\n\x00\x01"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureToken(path); err == nil {
		t.Error("token with control characters accepted")
	}
}

func TestRotationTakesEffectWithoutRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.token")
	old, _, err := ensureToken(path)
	if err != nil {
		t.Fatal(err)
	}
	store := newTokenStore(path)
	if !store.valid(old) {
		t.Fatal("the current token should be valid")
	}
	if store.valid("") || store.valid(old+"x") || store.valid("x") {
		t.Fatal("wrong tokens must not be valid")
	}

	fresh, err := rotateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if fresh == old {
		t.Fatal("rotate returned the same token")
	}
	if store.valid(old) {
		t.Error("the old token still works after rotation")
	}
	if !store.valid(fresh) {
		t.Error("the new token is not accepted")
	}
	if runtimeHasUnixModes() {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("rotated token mode = %o, want 600", fi.Mode().Perm())
		}
	}
}

func TestMissingOrDamagedTokenFileDeniesEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.token")
	tok, _, _ := ensureToken(path)
	store := newTokenStore(path)
	if !store.valid(tok) {
		t.Fatal("setup: token should be valid")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if store.valid(tok) {
		t.Error("token accepted after its file was deleted")
	}
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if store.valid(tok) || store.valid("short") {
		t.Error("token accepted from a damaged file")
	}
}
