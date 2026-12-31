package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/proto"
)

const testPassword = "correct horse battery"

func init() { pbkdf2Iterations = 1000 } // tests do not need the real cost

// privateTempDir is a data folder in the shape the hub insists on (t.TempDir()
// is 0777 minus the umask).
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

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type hubEnv struct {
	t         *testing.T
	h         *hub
	st        *store
	ts        *httptest.Server
	clock     *clock
	setupCode string
	admin     *http.Client // has the session cookie once signed in
	fp        string
}

func newHubEnv(t *testing.T) *hubEnv {
	t.Helper()
	st, err := openStore(filepath.Join(privateTempDir(t), "hub.json"))
	if err != nil {
		t.Fatal(err)
	}
	code, err := ensureSetupCode(st)
	if err != nil {
		t.Fatal(err)
	}
	fp := strings.Repeat("ab", 32)
	h, err := newHub(st, "https://hub.test:9500", fp)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)}
	h.now, h.sessions.now, h.guard.now, h.joinGuard.now, h.authLog.now = clk.Now, clk.Now, clk.Now, clk.Now, clk.Now
	h.minSyncGap = 0 // tests check in as fast as they like; one test covers the limit
	ts := httptest.NewTLSServer(h.handler())
	t.Cleanup(ts.Close)
	e := &hubEnv{t: t, h: h, st: st, ts: ts, clock: clk, setupCode: code, fp: fp}
	e.admin = e.newClient()
	return e
}

// newClient is a browser: it keeps cookies, and trusts the test certificate.
func (e *hubEnv) newClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	c := *e.ts.Client()
	c.Jar = jar
	return &c
}

type result struct {
	code int
	body []byte
	hdr  http.Header
}

func (r result) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("not JSON (%d): %s", r.code, r.body)
	}
	return m
}

func (r result) errText() string {
	var m struct{ Error string }
	json.Unmarshal(r.body, &m)
	return m.Error
}

func (e *hubEnv) do(c *http.Client, method, path string, body any, hdr map[string]string) result {
	e.t.Helper()
	r, err := e.try(c, method, path, body, hdr)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// try is do for goroutines other than the test's own: it returns the error
// instead of failing the test.
func (e *hubEnv) try(c *http.Client, method, path string, body any, hdr map[string]string) (result, error) {
	var rd io.Reader
	switch b := body.(type) {
	case []byte:
		rd = bytes.NewReader(b)
	case nil:
		// The dashboard sends JSON even when it has nothing to say, and the hub
		// insists on it for every change, so body-less writes get "{}".
		if method != "GET" && method != "HEAD" {
			rd = strings.NewReader("{}")
		}
	default:
		raw, err := json.Marshal(body)
		if err != nil {
			return result{}, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rd)
	if err != nil {
		return result{}, err
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		return result{}, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return result{resp.StatusCode, data, resp.Header}, nil
}

// sessionCookie is the signed-in browser's session id.
func (e *hubEnv) sessionCookie(c *http.Client) string {
	e.t.Helper()
	u, _ := url.Parse(e.ts.URL)
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == sessionCookie {
			return ck.Value
		}
	}
	return ""
}

// signIn sets the hub up (first time) and signs the admin client in.
func (e *hubEnv) signIn() {
	e.t.Helper()
	r := e.do(e.admin, "POST", "/api/setup", map[string]string{"code": e.setupCode, "password": testPassword}, nil)
	if r.code != 200 {
		e.t.Fatalf("setup: %d %s", r.code, r.body)
	}
}

func (e *hubEnv) api(method, path string, body any) result {
	e.t.Helper()
	return e.do(e.admin, method, path, body, nil)
}

// joinCode asks the dashboard for a join code and returns it parsed.
func (e *hubEnv) joinCode(uses, minutes int) proto.JoinCode {
	e.t.Helper()
	r := e.api("POST", "/api/enrollments", map[string]int{"uses": uses, "minutes": minutes})
	if r.code != 200 {
		e.t.Fatalf("enrollments: %d %s", r.code, r.body)
	}
	code, err := proto.ParseJoinCode(r.json(e.t)["code"].(string))
	if err != nil {
		e.t.Fatal(err)
	}
	return code
}

type rig struct {
	id, key string
}

// enroll makes a rig join (it lands pending).
func (e *hubEnv) enroll(token, hostname string) (rig, result) {
	e.t.Helper()
	r := e.do(&http.Client{Transport: e.ts.Client().Transport}, "POST", proto.EnrollPath,
		proto.EnrollRequest{Token: token, Host: proto.Host{Hostname: hostname, OS: "linux", Arch: "amd64", AgentVersion: "t"}}, nil)
	var out proto.EnrollResponse
	json.Unmarshal(r.body, &out)
	return rig{out.RigID, out.RigKey}, r
}

func (e *hubEnv) joinedRig(hostname string) rig {
	e.t.Helper()
	jc := e.joinCode(1, 60)
	rg, r := e.enroll(jc.Token, hostname)
	if r.code != 200 {
		e.t.Fatalf("enroll: %d %s", r.code, r.body)
	}
	return rg
}

func (e *hubEnv) accept(rg rig) {
	e.t.Helper()
	if r := e.api("POST", "/api/rigs/"+rg.id+"/accept", nil); r.code != 200 {
		e.t.Fatalf("accept: %d %s", r.code, r.body)
	}
}

func (e *hubEnv) sync(rg rig, req proto.SyncRequest) (proto.SyncResponse, result) {
	e.t.Helper()
	r := e.do(&http.Client{Transport: e.ts.Client().Transport}, "POST", proto.SyncPath, req,
		map[string]string{proto.RigIDHeader: rg.id, "Authorization": "Bearer " + rg.key})
	var out proto.SyncResponse
	json.Unmarshal(r.body, &out)
	return out, r
}

func (e *hubEnv) state() stateView {
	e.t.Helper()
	r := e.api("GET", "/api/state", nil)
	if r.code != 200 {
		e.t.Fatalf("state: %d %s", r.code, r.body)
	}
	var v stateView
	if err := json.Unmarshal(r.body, &v); err != nil {
		e.t.Fatal(err)
	}
	return v
}

func (e *hubEnv) rigView(id string) rigView {
	e.t.Helper()
	for _, r := range e.state().Rigs {
		if r.ID == id {
			return r
		}
	}
	e.t.Fatalf("rig %s not in the dashboard", id)
	return rigView{}
}

var testPlan = proto.Plan{
	Miner: "onezero", Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: "rig1",
	Wallet: proto.Wallet{Primary: "abc123"},
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
