package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Every endpoint that can read or change the rig, plus paths that do not exist.
// If a new route is added it must be listed in handler(); this list is the
// reminder that "no token, no answer" holds for all of them.
var protectedRoutes = []struct{ method, path string }{
	{"GET", "/status"},
	{"POST", "/command"},
	{"GET", "/profiles"},
	{"POST", "/flightsheet/render"},
	{"POST", "/flightsheet/apply"},
	{"POST", "/flightsheet/stop"},
	{"GET", "/flightsheet/running"},
	// wrong method on a real route, and routes that do not exist
	{"GET", "/command"},
	{"POST", "/status"},
	{"GET", "/flightsheet/apply"},
	{"GET", "/does-not-exist"},
	{"GET", "/index.html/"},
	{"GET", "//status"},
	{"GET", "/app.js/../status"},
	{"DELETE", "/"},
	{"POST", "/"},
	{"OPTIONS", "/status"},
}

func TestEveryRouteRequiresToken(t *testing.T) {
	e := newTestEnv(t)
	body := map[string]any{"miner": "wildrig-multi", "action": "set_power_limit"}
	for _, rt := range protectedRoutes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			// no header at all
			if code, _, h := e.do(rt.method, rt.path, body, reqOpts{}); code != http.StatusUnauthorized {
				t.Errorf("no token: got %d, want 401", code)
			} else if h.Get("WWW-Authenticate") == "" {
				t.Error("401 should say how to authenticate")
			}
			// wrong token
			if code, _, _ := e.do(rt.method, rt.path, body, reqOpts{token: "not-the-token"}); code != http.StatusUnauthorized {
				t.Errorf("wrong token: got %d, want 401", code)
			}
			// other schemes carrying the right secret, including ones exactly as
			// long as "Bearer" so that only the scheme check can reject them
			for _, scheme := range []string{"Basic", "Bearex", "Token", "Bearer:", "Digest"} {
				if code, _, _ := e.do(rt.method, rt.path, body, reqOpts{token: e.token, scheme: scheme}); code != http.StatusUnauthorized {
					t.Errorf("%s scheme: got %d, want 401", scheme, code)
				}
			}
			// the token in the URL must never work
			if code, _, _ := e.do(rt.method, rt.path, body, reqOpts{query: "token=" + e.token}); code != http.StatusUnauthorized {
				t.Errorf("token in query string: got %d, want 401", code)
			}
		})
	}
}

func TestOnlyTheUIFilesArePublic(t *testing.T) {
	want := map[string]bool{"/": true, "/index.html": true, "/app.js": true, "/style.css": true}
	if len(publicAssets) != len(want) {
		t.Fatalf("publicAssets = %v, want exactly %v", publicAssets, want)
	}
	for p := range want {
		if !publicAssets[p] {
			t.Errorf("%s should be public", p)
		}
	}
	e := newTestEnv(t)
	for p := range want {
		if code, body, _ := e.do("GET", p, nil, reqOpts{}); code != http.StatusOK {
			t.Errorf("GET %s without a token: %d, want 200 (body %q)", p, code, body)
		}
	}
	// A request that is not a plain GET of those files is not public.
	if code, _, _ := e.do("POST", "/", map[string]string{}, reqOpts{}); code != http.StatusUnauthorized {
		t.Errorf("POST / without a token: %d, want 401", code)
	}
}

func TestPublicPagesCarrySecurityHeaders(t *testing.T) {
	e := newTestEnv(t)
	for _, p := range []string{"/", "/app.js", "/status"} {
		_, _, h := e.do("GET", p, nil, reqOpts{})
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: missing nosniff", p)
		}
		if h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: missing X-Frame-Options", p)
		}
		csp := h.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("%s: weak CSP %q", p, csp)
		}
		if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
			t.Errorf("%s: CSP allows inline/eval: %q", p, csp)
		}
		if h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control = %q", p, h.Get("Cache-Control"))
		}
		if h.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: must not send CORS headers", p)
		}
	}
}

func TestCrossOriginPreflightIsNotApproved(t *testing.T) {
	e := newTestEnv(t)
	code, _, h := e.do("OPTIONS", "/flightsheet/apply", nil, reqOpts{})
	if code == http.StatusOK || code == http.StatusNoContent {
		t.Errorf("preflight answered %d; a page on another origin must not be cleared to call the API", code)
	}
	if h.Get("Access-Control-Allow-Origin") != "" || h.Get("Access-Control-Allow-Headers") != "" {
		t.Error("preflight must not carry CORS allow headers")
	}
}

func TestAuthorizedRequestsWork(t *testing.T) {
	e := newTestEnv(t)
	code, body := e.authed("GET", "/profiles", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /profiles with token: %d %s", code, body)
	}
	for _, id := range []string{"qli", "jetski", "onezero", "wildrig-multi"} {
		if !strings.Contains(string(body), `"id":"`+id+`"`) {
			t.Errorf("profile %s missing from /profiles: %s", id, body)
		}
	}
	if !strings.Contains(string(body), e.layout.MinersDir) {
		t.Errorf("/profiles should say where each miner goes: %s", body)
	}
	if code, _ := e.authed("GET", "/flightsheet/running", nil); code != http.StatusOK {
		t.Errorf("GET /flightsheet/running with token: %d", code)
	}
}

func TestBearerSchemeIsCaseInsensitiveButTokenExact(t *testing.T) {
	e := newTestEnv(t)
	if code, _, _ := e.do("GET", "/profiles", nil, reqOpts{token: e.token, scheme: "bearer"}); code != http.StatusOK {
		t.Errorf("lowercase scheme: %d, want 200", code)
	}
	if code, _, _ := e.do("GET", "/profiles", nil, reqOpts{token: e.token + "x"}); code != http.StatusUnauthorized {
		t.Errorf("token with extra char: %d, want 401", code)
	}
	if code, _, _ := e.do("GET", "/profiles", nil, reqOpts{token: e.token[:len(e.token)-1]}); code != http.StatusUnauthorized {
		t.Errorf("token missing a char: %d, want 401", code)
	}
}

// Anything in the URL is attacker-controlled before authentication. A newline
// in the path must not be able to forge a following log line.
func TestRejectedRequestsCannotForgeLogLines(t *testing.T) {
	e := newTestEnv(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	e.srv.authFailures = newFailureLog()

	req, _ := http.NewRequest("GET", e.ts.URL+"/x%0A2026/12/31%2000:41:59%20audit:%20from%20127.0.0.1:%20set_power_limit%20gpu=0%20watts=999%1b[2J", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("one rejected request produced %d log lines:\n%s", len(lines), buf.String())
	}
	if strings.Contains(buf.String(), "\x1b") {
		t.Errorf("a raw escape character reached the log: %q", buf.String())
	}
	if !strings.Contains(lines[0], "auth: rejected") {
		t.Errorf("unexpected log line: %s", lines[0])
	}
}

func TestFailureLogIsRateLimited(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := newFailureLog()
	f.now = func() time.Time { return now }
	r := httptest.NewRequest("GET", "/status", nil)
	r.RemoteAddr = "192.0.2.7:4444"

	for i := 0; i < 50; i++ {
		f.note(r, "missing or wrong token")
	}
	if n := strings.Count(buf.String(), "auth: rejected"); n != 1 {
		t.Fatalf("50 failures in one interval logged %d lines, want 1:\n%s", n, buf.String())
	}
	now = now.Add(11 * time.Second)
	f.note(r, "missing or wrong token")
	if n := strings.Count(buf.String(), "auth: rejected"); n != 2 {
		t.Fatalf("after the interval: %d lines, want 2", n)
	}
	if !strings.Contains(buf.String(), "49 more") {
		t.Errorf("the second line should say how many were skipped:\n%s", buf.String())
	}
}

func TestUnusableTokenFileIsNamedInTheLog(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	e.srv.authFailures = newFailureLog()

	// someone loosens the token file's mode; the right token must stop working
	// and the log must say why, not just "wrong token"
	if err := os.Chmod(e.layout.TokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, _ := e.do("GET", "/profiles", nil, reqOpts{token: e.token})
	if code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401 while the token file is exposed", code)
	}
	if !strings.Contains(buf.String(), "token file cannot be used") || !strings.Contains(buf.String(), "accessible to other users") {
		t.Errorf("log does not explain the failure: %s", buf.String())
	}
}
