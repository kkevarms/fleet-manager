package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/kkevarms/fleet-manager/internal/fsperm"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// The API is protected by one bearer token: 32 random bytes, generated on first
// run, kept in a 0600 file. That is 256 bits, so there is nothing to
// brute-force and no login rate limit to get wrong. It travels in the
// Authorization header only (never in a URL, where it would end up in logs,
// history and Referer headers), which also means a web page on another origin
// cannot make a browser send it.

const minTokenLen = 32

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// writeTokenFile writes token to a temp file next to path and returns its name.
// os.CreateTemp makes the file 0600 on Unix; on Windows the private data
// folder's ACL protects it. The caller moves it into place.
func writeTokenFile(path, token string) (tmp string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".agent.token.*")
	if err != nil {
		return "", err
	}
	tmp = f.Name()
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	if _, err = f.WriteString(token + "\n"); err != nil {
		f.Close()
		return "", err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	return tmp, f.Close()
}

// readToken loads and checks the token file.
func readToken(path string) (string, error) {
	if err := fsperm.CheckSecretFile(path, "run `fleet-agent token rotate` to replace it"); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(data))
	if len(tok) < minTokenLen || !tokenRe.MatchString(tok) {
		return "", fmt.Errorf("%s does not hold a valid token (want %d+ characters of A-Z a-z 0-9 - _); run `fleet-agent token rotate`", path, minTokenLen)
	}
	return tok, nil
}

// ensureToken returns the existing token, or creates one. created reports
// whether this call made it.
func ensureToken(path string) (token string, created bool, err error) {
	if _, statErr := os.Lstat(path); statErr == nil {
		tok, err := readToken(path)
		return tok, false, err
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return "", false, statErr
	}
	tok, err := generateToken()
	if err != nil {
		return "", false, err
	}
	tmp, err := writeTokenFile(path, tok)
	if err != nil {
		return "", false, err
	}
	defer os.Remove(tmp)
	// Link, unlike rename, refuses to replace a file another process created
	// in the meantime.
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			tok, err := readToken(path)
			return tok, false, err
		}
		return "", false, err
	}
	return tok, true, nil
}

// rotateToken replaces the token. A running agent notices on its next request.
func rotateToken(path string) (string, error) {
	tok, err := generateToken()
	if err != nil {
		return "", err
	}
	tmp, err := writeTokenFile(path, tok)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tok, nil
}

// tokenStore checks presented tokens against the file, re-reading it whenever
// it changes, so `token rotate` takes effect immediately and the old token
// stops working without restarting the agent. Any failure to read the file
// means "deny".
type tokenStore struct {
	path string

	mu   sync.Mutex
	info os.FileInfo
	sum  [sha256.Size]byte
	ok   bool
	err  error // why the file could not be used, for the log
}

func newTokenStore(path string) *tokenStore { return &tokenStore{path: path} }

func (t *tokenStore) current() ([sha256.Size]byte, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	info, err := os.Stat(t.path)
	if err != nil {
		t.info, t.ok, t.err = nil, false, err
		return [sha256.Size]byte{}, false
	}
	if t.info == nil || !os.SameFile(t.info, info) || !t.info.ModTime().Equal(info.ModTime()) || t.info.Size() != info.Size() {
		tok, err := readToken(t.path)
		if err != nil {
			t.info, t.ok, t.err = nil, false, err
			return [sha256.Size]byte{}, false
		}
		t.sum = sha256.Sum256([]byte(tok))
		t.info, t.ok, t.err = info, true, nil
	}
	return t.sum, t.ok
}

// problem returns why the token file could not be used on the last check, or
// nil if it is fine.
func (t *tokenStore) problem() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// valid reports whether presented is the current token. Comparing digests keeps
// the comparison constant-time regardless of the presented length.
func (t *tokenStore) valid(presented string) bool {
	if presented == "" {
		return false
	}
	want, ok := t.current()
	if !ok {
		return false
	}
	got := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}
