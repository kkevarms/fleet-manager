package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/agent/minerconfig"
)

const (
	pearlAddr = "prl1plf70sz4m87nxf9g9pvgfgmsnmv4ufmkxrr5fc94gca4gzy37anyqu9dh9n"
	qubicAddr = "LGORXDHKSCYDUFYTLZYCFNBVYLEABVIYLPCNJDWFEFPYWQFLDAGHADIHFAJF"
)

func wildrigSheet() map[string]any {
	return map[string]any{
		"miner": "wildrig-multi", "algo": "pearlhash", "pool_url": "pool.pearlhash.xyz:9000",
		"worker": "rig1", "wallet": map[string]string{"primary": pearlAddr},
	}
}

// The old API let a request pick any executable, config file and log path.
// None of those fields may be accepted any more, whatever their value.
func TestApplyRejectsPathFields(t *testing.T) {
	e := newTestEnv(t)
	for _, field := range []string{"binary_path", "config_path", "log_path"} {
		for _, endpoint := range []string{"/flightsheet/apply", "/flightsheet/render"} {
			sheet := wildrigSheet()
			sheet[field] = "/bin/sh"
			code, body := e.authed("POST", endpoint, sheet)
			if code != http.StatusBadRequest {
				t.Errorf("%s with %s: got %d (%s), want 400", endpoint, field, code, body)
			}
			if !strings.Contains(string(body), "unknown field") {
				t.Errorf("%s with %s: error should name the rejected field: %s", endpoint, field, body)
			}
		}
	}
}

// Profile validation is the first lock; pathsFor is the second. Even a profile
// that skipped validation cannot resolve outside its own directories.
func TestPathsForRefusesToLeaveTheDataDirectory(t *testing.T) {
	layout := newLayout(t.TempDir())
	good := minerconfig.MinerProfile{ID: "wildrig-multi", Invocation: "cli_args", Binary: "wildrig-multi"}
	mp, err := layout.pathsFor(good)
	if err != nil {
		t.Fatal(err)
	}
	if mp.Dir != filepath.Join(layout.MinersDir, "wildrig-multi") || filepath.Dir(mp.Binary) != mp.Dir || mp.Log != filepath.Join(layout.LogsDir, "wildrig-multi.log") {
		t.Errorf("unexpected paths: %+v", mp)
	}
	for _, bad := range []minerconfig.MinerProfile{
		{ID: "../escape", Binary: "x"},
		{ID: "a/b", Binary: "x"},
		{ID: "..", Binary: "x"},
		{ID: "ok", Binary: "../../bin/sh"},
		{ID: "ok", Binary: "/bin/sh"},
		{ID: "ok", ConfigFile: "../../etc/passwd"},
		{ID: "ok", ConfigFile: "sub/dir.json"},
	} {
		if mp, err := layout.pathsFor(bad); err == nil {
			t.Errorf("pathsFor(%+v) = %+v, want an error", bad, mp)
		}
	}
}

func TestApplyLaunchesOnlyTheProfilesBinaryAndStopsIt(t *testing.T) {
	e := newTestEnv(t)
	e.fakeMiner("wildrig-multi", "wildrig-multi", "echo started \"$@\"\nexec sleep 30")
	t.Cleanup(func() { stopMinerProcess("wildrig-multi") })

	code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet())
	if code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	var resp struct {
		OK   bool     `json:"ok"`
		Mode string   `json:"mode"`
		PID  int      `json:"pid"`
		Args []string `json:"args"`
		Log  string   `json:"log"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Mode != "cli_args" || resp.PID == 0 {
		t.Fatalf("unexpected apply response: %s", body)
	}
	wantLog := filepath.Join(e.layout.LogsDir, "wildrig-multi.log")
	if resp.Log != wantLog {
		t.Errorf("log = %q, want %q", resp.Log, wantLog)
	}
	if fi, err := os.Stat(wantLog); err != nil {
		t.Errorf("log file missing: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("log file mode = %o, want 600", fi.Mode().Perm())
	}

	// a second apply while it runs is refused, not stacked
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusConflict {
		t.Errorf("second apply: %d %s, want 409", code, body)
	}

	if code, body := e.authed("GET", "/flightsheet/running", nil); code != http.StatusOK || !strings.Contains(string(body), `"wildrig-multi"`) {
		t.Errorf("running: %d %s", code, body)
	}

	// stop only works for a known profile id
	if code, _ := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "../../bin/sh"}); code != http.StatusBadRequest {
		t.Errorf("stop with a made-up miner: %d, want 400", code)
	}
	if code, body := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "wildrig-multi"}); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		for _, rm := range listRunningMiners() {
			if rm.Miner == "wildrig-multi" && rm.Alive {
				alive = true
			}
		}
		if !alive {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Error("miner still alive after stop")
}

func TestApplyExplainsAMissingOrUnsafeMiner(t *testing.T) {
	e := newTestEnv(t)

	// not installed: tell the user exactly where to put it
	code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet())
	want := filepath.Join(e.layout.MinersDir, "wildrig-multi", "wildrig-multi")
	if code != http.StatusConflict || !strings.Contains(string(body), want) {
		t.Errorf("missing miner: %d %s, want 409 naming %s", code, body, want)
	}

	skipOnWindows(t)
	path := e.fakeMiner("wildrig-multi", "wildrig-multi", "exit 0")

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusConflict || !strings.Contains(string(body), "not executable") {
		t.Errorf("non-executable miner: %d %s", code, body)
	}

	if err := os.Chmod(path, 0o757); err != nil {
		t.Fatal(err)
	}
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusConflict || !strings.Contains(string(body), "writable by other users") {
		t.Errorf("world-writable miner: %d %s", code, body)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}

	// the folder it sits in matters as much as the file
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusConflict || !strings.Contains(string(body), "writable by other users") {
		t.Errorf("world-writable miner folder: %d %s", code, body)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// a file that is not a program at all: a clear 409, not a 500
	garbage := filepath.Join(dir, "wildrig-multi")
	if err := os.WriteFile(garbage, []byte("\x00\x01 not a program"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusConflict || !strings.Contains(string(body), "cannot start") {
		t.Errorf("unrunnable miner: %d %s, want 409 'cannot start'", code, body)
	}

	// a directory in place of the binary
	os.Remove(path)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusConflict {
		t.Errorf("directory as binary: %d %s", code, body)
	}
}

func qliSheet(token string) map[string]any {
	return map[string]any{
		"miner": "qli", "pool_url": "wss://wps.qubic.li/ws?a=1&b=2", "worker": "rig1",
		"wallet": map[string]string{"primary": qubicAddr, "access_token": token},
	}
}

func TestApplyPatchesTheMinersOwnConfigAndHidesTheToken(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	cfg := filepath.Join(e.layout.MinersDir, "qli", "appsettings.json")
	original := `{"ClientSettings":{"autoUpdate":false,"big":12345678901234567890},"trainer":{"cpuThreads":28}}`
	if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := "eyJhbGciOiJIUzI1NiJ9.SECRETPAYLOAD.signature"

	// render and apply both echo the sheet back; neither may show the token
	for _, ep := range []string{"/flightsheet/render", "/flightsheet/apply"} {
		code, body := e.authed("POST", ep, qliSheet(secret))
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", ep, code, body)
		}
		if strings.Contains(string(body), "SECRETPAYLOAD") {
			t.Errorf("%s echoed the access token: %s", ep, body)
		}
	}

	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{secret, qubicAddr, "wss://wps.qubic.li/ws?a=1&b=2", "12345678901234567890", `"cpuThreads": 28`, `"autoUpdate": false`} {
		if !strings.Contains(text, want) {
			t.Errorf("patched config is missing %q:\n%s", want, text)
		}
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %o, want 600 kept", fi.Mode().Perm())
	}
	leftovers, _ := filepath.Glob(filepath.Join(e.layout.MinersDir, "qli", ".fleet-patch-*"))
	if len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}
}

func TestApplyConfigMinerWithoutConfigSaysWhere(t *testing.T) {
	e := newTestEnv(t)
	code, body := e.authed("POST", "/flightsheet/apply", qliSheet("tok"+strings.Repeat("a", 20)))
	want := filepath.Join(e.layout.MinersDir, "qli", "appsettings.json")
	if code != http.StatusConflict || !strings.Contains(string(body), want) {
		t.Errorf("%d %s, want 409 naming %s", code, body, want)
	}
}

func TestFlightSheetInputIsValidated(t *testing.T) {
	e := newTestEnv(t)
	cases := map[string]func(m map[string]any){
		"newline in worker":       func(m map[string]any) { m["worker"] = "rig\n--api-bind 0.0.0.0" },
		"space in pool":           func(m map[string]any) { m["pool_url"] = "pool.example:9000 --extra" },
		"flag as worker":          func(m map[string]any) { m["worker"] = "--config=/etc/shadow" },
		"flag as wallet":          func(m map[string]any) { m["wallet"] = map[string]string{"primary": "-o"} },
		"huge algo":               func(m map[string]any) { m["algo"] = strings.Repeat("a", 5000) },
		"control char":            func(m map[string]any) { m["worker"] = "rig\x00" },
		"unknown miner":           func(m map[string]any) { m["miner"] = "../../../bin/sh" },
		"empty miner":             func(m map[string]any) { m["miner"] = "" },
		"unicode space in wallet": func(m map[string]any) { m["wallet"] = map[string]string{"primary": "a\u00a0b"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			sheet := wildrigSheet()
			mutate(sheet)
			for _, ep := range []string{"/flightsheet/render", "/flightsheet/apply"} {
				if code, body := e.authed("POST", ep, sheet); code != http.StatusBadRequest {
					t.Errorf("%s: %d %s, want 400", ep, code, body)
				}
			}
		})
	}
	// and a real one still renders
	code, body := e.authed("POST", "/flightsheet/render", wildrigSheet())
	if code != http.StatusOK || !strings.Contains(string(body), pearlAddr) {
		t.Errorf("valid sheet: %d %s", code, body)
	}
	// the profile's own rule (qli needs an access token) is a 422, not a 500
	if code, body := e.authed("POST", "/flightsheet/render", qliSheet("")); code != http.StatusUnprocessableEntity {
		t.Errorf("qli without token: %d %s, want 422", code, body)
	}
}

func TestRequestBodyRules(t *testing.T) {
	e := newTestEnv(t)
	good := `{"miner":"wildrig-multi","algo":"pearlhash","pool_url":"p:1","worker":"w","wallet":{"primary":"x"}}`
	cases := []struct {
		name string
		opts reqOpts
		want int
	}{
		{"form content type", reqOpts{token: e.token, rawBody: []byte(good), contentType: "application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType},
		{"text/plain (a cross-site simple request)", reqOpts{token: e.token, rawBody: []byte(good), contentType: "text/plain"}, http.StatusUnsupportedMediaType},
		{"json with charset", reqOpts{token: e.token, rawBody: []byte(good), contentType: "application/json; charset=utf-8"}, http.StatusOK},
		{"trailing garbage", reqOpts{token: e.token, rawBody: []byte(good + `{"x":1}`)}, http.StatusBadRequest},
		{"not json", reqOpts{token: e.token, rawBody: []byte(`miner=wildrig-multi`)}, http.StatusBadRequest},
		{"empty body", reqOpts{token: e.token, rawBody: []byte(``)}, http.StatusBadRequest},
		{"oversized", reqOpts{token: e.token, rawBody: []byte(`{"miner":"` + strings.Repeat("a", 70<<10) + `"}`)}, http.StatusRequestEntityTooLarge},
		{"unknown field", reqOpts{token: e.token, rawBody: []byte(`{"miner":"wildrig-multi","shell":"rm -rf /"}`)}, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body, _ := e.do("POST", "/flightsheet/render", nil, c.opts)
			if code != c.want {
				t.Errorf("got %d (%s), want %d", code, body, c.want)
			}
		})
	}
	// a wrong content type must not get past auth-free either
	if code, _, _ := e.do("POST", "/flightsheet/apply", nil, reqOpts{rawBody: []byte(good), contentType: "text/plain"}); code != http.StatusUnauthorized {
		t.Errorf("no token + text/plain: %d, want 401", code)
	}
}

// A blank field the profile always uses would be written over a working config
// (the UI sends every field, blank or not) or passed to the miner as "".
func TestApplyRefusesBlankFieldsTheProfileNeeds(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	cfg := filepath.Join(e.layout.MinersDir, "jetski", "appsettings.json")
	original := `{"pool":{"wallet":"MYWALLET","url":"stratum+tcp://real.pool:1","alias":"old"}}`
	if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body := e.authed("POST", "/flightsheet/apply", map[string]any{"miner": "jetski", "worker": "newname"})
	if code != http.StatusUnprocessableEntity || !strings.Contains(string(body), "needs") {
		t.Errorf("jetski with only a worker: %d %s, want 422 saying what is missing", code, body)
	}
	if data, _ := os.ReadFile(cfg); string(data) != original {
		t.Errorf("config was modified by a refused request: %s", data)
	}

	e.fakeMiner("onezero", "onezerominer", "exit 0")
	if code, body := e.authed("POST", "/flightsheet/apply", map[string]any{"miner": "onezero"}); code != http.StatusUnprocessableEntity {
		t.Errorf("onezero with nothing: %d %s, want 422", code, body)
	}
	if running := listRunningMiners(); len(running) > 0 {
		for _, rm := range running {
			if rm.Miner == "onezero" {
				t.Errorf("onezero was launched with empty arguments: %+v", rm)
			}
		}
	}
	// the optional secondary wallet really is optional
	if code, body := e.authed("POST", "/flightsheet/render", wildrigSheet()); code != http.StatusOK {
		t.Errorf("wildrig without a secondary wallet: %d %s", code, body)
	}
}

func TestApplyAcceptsConfigsWithABOMAndExplainsInvalidOnes(t *testing.T) {
	e := newTestEnv(t)
	cfg := filepath.Join(e.layout.MinersDir, "jetski", "appsettings.json")
	sheet := map[string]any{"miner": "jetski", "pool_url": "wss://p/ws", "worker": "w", "wallet": map[string]string{"primary": qubicAddr}}

	if err := os.WriteFile(cfg, []byte("\xef\xbb\xbf{\"pool\":{}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := e.authed("POST", "/flightsheet/apply", sheet); code != http.StatusOK {
		t.Errorf("config with a BOM: %d %s", code, body)
	}

	commented := "{\n  // pool settings\n  \"pool\": {},\n}"
	if err := os.WriteFile(cfg, []byte(commented), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body := e.authed("POST", "/flightsheet/apply", sheet)
	if code != http.StatusUnprocessableEntity || !strings.Contains(string(body), "not valid JSON") {
		t.Errorf("config with comments: %d %s, want 422 explaining it", code, body)
	}
	if data, _ := os.ReadFile(cfg); string(data) != commented {
		t.Error("an unusable config was modified")
	}
}

// Some future profile might put a secret on the command line; the response
// must not echo it back either.
func TestApplyRedactsSecretsInLaunchArguments(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	dir := t.TempDir()
	profile := `{"id":"argtoken","display_name":"Arg Token","invocation":"cli_args","binary":"argtoken",` +
		`"args_template":["--user","{{.Wallet.Primary}}","--password","{{.Wallet.AccessToken}}"]}`
	if err := os.WriteFile(filepath.Join(dir, "argtoken.json"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.registry.LoadDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.layout.MinersDir, "argtoken"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.fakeMiner("argtoken", "argtoken", "exec sleep 30")
	t.Cleanup(func() { stopMinerProcess("argtoken") })

	sheet := map[string]any{"miner": "argtoken", "wallet": map[string]string{"primary": "addr1", "access_token": "SECRETSECRETSECRETSECRETSECRETSECRET"}}
	for _, ep := range []string{"/flightsheet/render", "/flightsheet/apply"} {
		code, body := e.authed("POST", ep, sheet)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", ep, code, body)
		}
		if strings.Contains(string(body), "SECRETSECRET") {
			t.Errorf("%s echoed the secret: %s", ep, body)
		}
	}
}
