package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type testEnv struct {
	t      *testing.T
	srv    *server
	ts     *httptest.Server
	layout dataLayout
	token  string
}

// resetProcessState forgets what earlier tests left in the agent's
// process-wide tables (miners it started, the cached GPU reading), so a test
// sees the same thing whatever order the tests run in.
func resetProcessState(t *testing.T) {
	t.Helper()
	reset := func() {
		stopAllMiners(3 * time.Second)
		runningMu.Lock()
		for name := range running {
			delete(running, name)
		}
		runningMu.Unlock()
		gpuCache.Lock()
		gpuCache.at, gpuCache.gpus, gpuCache.err = time.Time{}, nil, nil
		gpuCache.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// newTestEnv starts the real handler over a throwaway data directory.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	resetProcessState(t)
	layout := newLayout(privateTempDir(t))
	if err := layout.prepare(); err != nil {
		t.Fatal(err)
	}
	srv, err := newServer(layout)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := ensureToken(layout.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)
	return &testEnv{t: t, srv: srv, ts: ts, layout: layout, token: token}
}

type reqOpts struct {
	token       string // empty = no Authorization header
	scheme      string // default "Bearer"
	contentType string // default application/json for a body
	rawBody     []byte
	query       string
}

func (e *testEnv) do(method, path string, body any, o reqOpts) (int, []byte, http.Header) {
	e.t.Helper()
	var rd io.Reader
	if o.rawBody != nil {
		rd = bytes.NewReader(o.rawBody)
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	url := e.ts.URL + path
	if o.query != "" {
		url += "?" + o.query
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if rd != nil {
		ct := o.contentType
		if ct == "" {
			ct = "application/json"
		}
		req.Header.Set("Content-Type", ct)
	}
	if o.token != "" {
		scheme := o.scheme
		if scheme == "" {
			scheme = "Bearer"
		}
		req.Header.Set("Authorization", scheme+" "+o.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.Header
}

// authed is a request carrying the right token.
func (e *testEnv) authed(method, path string, body any) (int, []byte) {
	e.t.Helper()
	code, data, _ := e.do(method, path, body, reqOpts{token: e.token})
	return code, data
}

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell-script stand-in miner and Unix file modes")
	}
}

// fakeMiner installs a harmless shell script as the miner's binary inside its
// real install directory, never a real miner.
func (e *testEnv) fakeMiner(id, binary, script string) string {
	e.t.Helper()
	skipOnWindows(e.t)
	path := e.layout.MinersDir + "/" + id + "/" + binary
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	return path
}

// privateTempDir is a data folder in the shape the agent insists on. t.TempDir()
// makes its folder 0777 minus the umask, so under a loose umask (002 on stock
// Ubuntu) it would be refused as writable by others.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

const standInVar = "FLEET_TEST_STAND_IN"

// standInProgram is a program that keeps running under whatever name it is
// copied to: the test binary itself, started with standInEnv. A copy of
// /bin/sleep will not do: where coreutils is one multi-call program (Ubuntu
// 26.04) it exits at once under any other name.
func standInProgram(t *testing.T) (path string, data []byte) {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if data, err = os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func standInEnv() []string { return append(os.Environ(), standInVar+"=1") }
