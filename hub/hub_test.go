package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/proto"
)

func TestSetupFlow(t *testing.T) {
	e := newHubEnv(t)
	if got := e.do(e.admin, "GET", "/api/session", nil, nil).json(t)["state"]; got != "setup" {
		t.Fatalf("new hub session state = %v, want setup", got)
	}
	// nothing but the setup page works before a password exists
	if r := e.do(e.admin, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 409 {
		t.Errorf("login before setup = %d, want 409", r.code)
	}
	if r := e.do(e.admin, "POST", "/api/setup", map[string]string{"code": "AAAA-BBBB-CCCC", "password": testPassword}, nil); r.code != 403 {
		t.Errorf("wrong setup code = %d, want 403", r.code)
	}
	if r := e.do(e.admin, "POST", "/api/setup", map[string]string{"code": e.setupCode, "password": "short"}, nil); r.code != 400 {
		t.Errorf("short password = %d, want 400", r.code)
	}
	r := e.do(e.admin, "POST", "/api/setup", map[string]string{"code": strings.ToLower(strings.ReplaceAll(e.setupCode, "-", " ")), "password": testPassword}, nil)
	if r.code != 200 {
		t.Fatalf("setup with the right code (typed lower case, spaces) = %d %s", r.code, r.body)
	}
	var cookie *http.Cookie
	for _, c := range r.hdr["Set-Cookie"] {
		if strings.HasPrefix(c, sessionCookie+"=") {
			parsed := (&http.Response{Header: http.Header{"Set-Cookie": {c}}}).Cookies()
			cookie = parsed[0]
		}
	}
	if cookie == nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie must be HttpOnly, Secure and SameSite=Strict: %+v", cookie)
	}
	if got := e.do(e.admin, "GET", "/api/session", nil, nil).json(t)["state"]; got != "ok" {
		t.Errorf("after setup the session state = %v, want ok", got)
	}
	// the code is single-use
	if r := e.do(e.newClient(), "POST", "/api/setup", map[string]string{"code": e.setupCode, "password": "another long password"}, nil); r.code != 409 {
		t.Errorf("second setup = %d, want 409", r.code)
	}
	// a fresh browser sees the sign-in page and can sign in
	other := e.newClient()
	if got := e.do(other, "GET", "/api/session", nil, nil).json(t)["state"]; got != "login" {
		t.Errorf("fresh browser state = %v, want login", got)
	}
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": "not the password"}, nil); r.code != 401 {
		t.Errorf("wrong password = %d, want 401", r.code)
	}
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 200 {
		t.Errorf("right password = %d", r.code)
	}
	if r := e.do(other, "GET", "/api/state", nil, nil); r.code != 200 {
		t.Errorf("signed-in state = %d", r.code)
	}
	// logout kills the session server-side, not just in the browser
	e.do(other, "POST", "/api/logout", nil, nil)
	if r := e.do(other, "GET", "/api/state", nil, nil); r.code != 401 {
		t.Errorf("after logout state = %d, want 401", r.code)
	}
}

func TestEverythingButThePublicRoutesNeedASession(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	anon := e.newClient()
	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/state"}, {"GET", "/api/profiles"}, {"POST", "/api/enrollments"}, {"POST", "/api/logout"},
		{"POST", "/api/rigs/r_x/accept"}, {"POST", "/api/rigs/r_x/rename"}, {"POST", "/api/rigs/r_x/remove"},
		{"POST", "/api/rigs/r_x/plan"}, {"POST", "/api/rigs/r_x/stop"}, {"POST", "/api/rigs/r_x/power"},
		{"GET", "/api/anything-added-later"}, {"GET", "/hub.json"}, {"GET", "/../hub.json"}, {"GET", "/cert.pem"},
	} {
		if r := e.do(anon, rt.method, rt.path, nil, nil); r.code != 401 && r.code != 404 {
			t.Errorf("%s %s without a session = %d, want 401", rt.method, rt.path, r.code)
		}
		if r := e.do(anon, rt.method, rt.path, nil, nil); r.code == 200 {
			t.Errorf("%s %s answered 200 without a session", rt.method, rt.path)
		}
	}
	// a made-up cookie is no better than none
	if r := e.do(anon, "GET", "/api/state", nil, map[string]string{"Cookie": sessionCookie + "=" + strings.Repeat("A", 43)}); r.code != 401 {
		t.Errorf("forged cookie = %d, want 401", r.code)
	}
	// the page itself is public and carries the security headers
	r := e.do(anon, "GET", "/", nil, nil)
	if r.code != 200 || !strings.Contains(r.hdr.Get("Content-Security-Policy"), "script-src 'self'") || r.hdr.Get("X-Frame-Options") != "DENY" {
		t.Errorf("index: %d %v", r.code, r.hdr)
	}
}

func TestBrowserRequestsFromOtherSitesAreRefused(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	cross := map[string]string{"Sec-Fetch-Site": "cross-site"}
	if r := e.do(e.admin, "POST", "/api/enrollments", map[string]int{"uses": 1}, cross); r.code != 403 {
		t.Errorf("cross-site admin POST = %d, want 403", r.code)
	}
	if r := e.do(e.admin, "POST", "/api/enrollments", map[string]int{"uses": 1}, map[string]string{"Origin": "https://evil.example"}); r.code != 403 {
		t.Errorf("foreign Origin = %d, want 403", r.code)
	}
	if r := e.do(e.newClient(), "POST", "/api/login", map[string]string{"password": testPassword}, cross); r.code != 403 {
		t.Errorf("cross-site login = %d, want 403", r.code)
	}
	// a "simple" cross-site form post cannot be JSON
	r := e.do(e.admin, "POST", "/api/enrollments", []byte(`{"uses":1}`), map[string]string{"Content-Type": "text/plain"})
	if r.code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain body = %d, want 415", r.code)
	}
	if got := len(e.state().Enrollments); got != 0 {
		t.Errorf("%d join codes were made by refused requests", got)
	}
	// the same request from the dashboard itself works
	if r := e.do(e.admin, "POST", "/api/enrollments", map[string]int{"uses": 1}, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": e.ts.URL}); r.code != 200 {
		t.Errorf("same-origin POST = %d %s", r.code, r.body)
	}
}

func TestJoinCodeCarriesTheHubAddressAndFingerprint(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(1, 60)
	if jc.Hub != "https://hub.test:9500" || jc.FP != e.fp {
		t.Errorf("join code points at %s / %s", jc.Hub, jc.FP)
	}
	for _, bad := range []map[string]int{{"uses": 0, "minutes": 1}, {"uses": 21, "minutes": 60}, {"uses": 1, "minutes": 500}} {
		if r := e.api("POST", "/api/enrollments", bad); bad["uses"] != 0 && r.code != 400 {
			t.Errorf("%v accepted: %d", bad, r.code)
		}
	}
}

func TestEnrollmentTokensAreSingleUseAndExpire(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(1, 60)
	if _, r := e.enroll("wrong-wrong-wrong-wrong", "x"); r.code != 403 {
		t.Errorf("wrong token = %d, want 403", r.code)
	}
	rg, r := e.enroll(jc.Token, "garage")
	if r.code != 200 || rg.id == "" || len(rg.key) < 40 {
		t.Fatalf("enroll = %d %s", r.code, r.body)
	}
	if _, r := e.enroll(jc.Token, "again"); r.code != 403 {
		t.Errorf("a used-up code worked again: %d", r.code)
	}
	// a 2-use code works twice, then not
	jc2 := e.joinCode(2, 60)
	for i := 0; i < 2; i++ {
		if _, r := e.enroll(jc2.Token, "n"); r.code != 200 {
			t.Fatalf("use %d: %d %s", i+1, r.code, r.body)
		}
	}
	if _, r := e.enroll(jc2.Token, "n"); r.code != 403 {
		t.Errorf("third use of a 2-use code = %d", r.code)
	}
	// a code that has expired is refused
	jc3 := e.joinCode(1, 5)
	e.clock.Advance(6 * time.Minute)
	if _, r := e.enroll(jc3.Token, "late"); r.code != 403 {
		t.Errorf("expired code = %d, want 403", r.code)
	}
	if got := len(e.state().Enrollments); got != 0 {
		t.Errorf("%d spent or expired codes are still listed", got)
	}
}

func TestNothingIsStoredInTheClear(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(1, 60)
	rg, _ := e.enroll(jc.Token, "rig")
	raw := readFile(t, e.st.path)
	for name, secret := range map[string]string{"enrollment token": jc.Token, "rig key": rg.key, "setup code": e.setupCode, "password": testPassword} {
		if strings.Contains(raw, secret) {
			t.Errorf("hub.json holds the %s in the clear", name)
		}
	}
}

func TestNewRigWaitsForAcceptanceAndGetsNoCommands(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	v := e.rigView(rg.id)
	if v.State != proto.StatePending || v.Health != "new" {
		t.Fatalf("new rig = %s/%s", v.State, v.Health)
	}
	if r := e.api("POST", "/api/rigs/"+rg.id+"/plan", map[string]any{"plan": testPlan}); r.code != 409 {
		t.Errorf("plan for a rig that is not accepted = %d, want 409", r.code)
	}
	resp, _ := e.sync(rg, proto.SyncRequest{})
	if resp.State != proto.StatePending || len(resp.Commands) != 0 {
		t.Errorf("pending rig got %+v", resp)
	}
	e.accept(rg)
	resp, _ = e.sync(rg, proto.SyncRequest{})
	if resp.State != proto.StateAccepted {
		t.Errorf("accepted rig sees state %q", resp.State)
	}
}

func TestSyncNeedsTheRigsOwnKey(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	a, b := e.joinedRig("a"), e.joinedRig("b")
	for name, rg := range map[string]rig{
		"wrong key":  {a.id, "not-the-key"},
		"other key":  {a.id, b.key},
		"no key":     {a.id, ""},
		"unknown id": {"r_nobody", a.key},
	} {
		_, r := e.sync(rg, proto.SyncRequest{})
		if r.code != 401 {
			t.Errorf("%s: %d, want 401", name, r.code)
		}
	}
	// unknown rig and wrong key are indistinguishable
	_, r1 := e.sync(rig{a.id, "x"}, proto.SyncRequest{})
	_, r2 := e.sync(rig{"r_nobody", "x"}, proto.SyncRequest{})
	if string(r1.body) != string(r2.body) {
		t.Errorf("answers differ: %s / %s", r1.body, r2.body)
	}
}

func TestCommandsAreDeliveredOnceAndResultsUpdateTheRig(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)

	r := e.api("POST", "/api/rigs/"+rg.id+"/plan", map[string]any{"plan": testPlan})
	if r.code != 200 {
		t.Fatalf("plan: %d %s", r.code, r.body)
	}
	cmdID := r.json(t)["command_id"].(string)
	if v := e.rigView(rg.id); v.Plan != nil || len(v.Commands) != 1 || v.Commands[0].State != "queued" {
		t.Fatalf("before the rig checks in: %+v", v)
	}

	resp, _ := e.sync(rg, proto.SyncRequest{})
	if len(resp.Commands) != 1 || resp.Commands[0].ID != cmdID || resp.Commands[0].Type != proto.CmdApplyPlan || resp.Commands[0].Plan.Miner != "onezero" {
		t.Fatalf("commands = %+v", resp.Commands)
	}
	if resp, _ = e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 0 {
		t.Errorf("the same command was delivered twice: %+v", resp.Commands)
	}
	if v := e.rigView(rg.id); v.Commands[0].State != "sent" || v.Plan != nil {
		t.Errorf("after delivery: %+v", v.Commands[0])
	}

	// the rig never answers: after a while the hub hands it over again
	e.clock.Advance(91 * time.Second)
	if resp, _ = e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 1 || resp.Commands[0].ID != cmdID {
		t.Errorf("a command nobody answered was not redelivered: %+v", resp.Commands)
	}

	// success: the rig's record now shows the plan, without any wallet token
	e.sync(rg, proto.SyncRequest{Results: []proto.CommandResult{{ID: cmdID, OK: true, Detail: "started"}}})
	v := e.rigView(rg.id)
	if v.Plan == nil || v.Plan.Miner != "onezero" || v.Plan.WalletPrimary != "abc123" || v.Commands[0].State != "ok" {
		t.Errorf("after the result: %+v / %+v", v.Plan, v.Commands)
	}
	if strings.Contains(readFile(t, e.st.path), "access_token") {
		t.Errorf("hub.json stores a pool access token field")
	}

	// a failed command does not change the plan and shows why
	r = e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	stopID := r.json(t)["command_id"].(string)
	e.sync(rg, proto.SyncRequest{})
	e.sync(rg, proto.SyncRequest{Results: []proto.CommandResult{{ID: stopID, OK: false, Detail: "boom\x1b[2J"}}})
	v = e.rigView(rg.id)
	if v.Plan == nil || v.Commands[0].State != "failed" || strings.ContainsRune(v.Commands[0].Detail, 0x1b) {
		t.Errorf("after a failed stop: %+v / %+v", v.Plan, v.Commands[0])
	}
	// a successful stop clears it
	r = e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	stopID = r.json(t)["command_id"].(string)
	e.sync(rg, proto.SyncRequest{})
	e.sync(rg, proto.SyncRequest{Results: []proto.CommandResult{{ID: stopID, OK: true}}})
	if v = e.rigView(rg.id); v.Plan != nil {
		t.Errorf("plan survived a successful stop: %+v", v.Plan)
	}
	// a result for a command the hub never sent changes nothing
	e.sync(rg, proto.SyncRequest{Results: []proto.CommandResult{{ID: "c_forged", OK: true}}})
}

func TestPlansAreCheckedBeforeTheyAreQueued(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	bad := map[string]proto.Plan{
		"unknown miner": {Miner: "nope", Algo: "a", PoolURL: "p", Worker: "w", Wallet: proto.Wallet{Primary: "x"}},
		"newline":       {Miner: "onezero", Algo: "a", PoolURL: "stratum+tcp://x\n--evil", Worker: "w", Wallet: proto.Wallet{Primary: "x"}},
		"flag":          {Miner: "onezero", Algo: "a", PoolURL: "p", Worker: "--config=/etc/passwd", Wallet: proto.Wallet{Primary: "x"}},
		"no wallet":     {Miner: "onezero", Algo: "a", PoolURL: "p", Worker: "w"},
	}
	for name, p := range bad {
		if r := e.api("POST", "/api/rigs/"+rg.id+"/plan", map[string]any{"plan": p}); r.code < 400 || r.code >= 500 {
			t.Errorf("%s: %d %s, want a 4xx", name, r.code, r.body)
		}
	}
	// unknown fields are refused rather than ignored (no smuggling a path in)
	if r := e.api("POST", "/api/rigs/"+rg.id+"/plan", map[string]any{"plan": map[string]any{"miner": "onezero", "binary_path": "/bin/sh"}}); r.code != 400 {
		t.Errorf("unknown field accepted: %d", r.code)
	}
	if v := e.rigView(rg.id); len(v.Commands) != 0 {
		t.Errorf("rejected plans were queued: %+v", v.Commands)
	}
}

func TestPowerLimitIsBounded(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	for _, bad := range []map[string]int{{"gpu_index": -1, "watts": 200}, {"gpu_index": 64, "watts": 200}, {"gpu_index": 0, "watts": 10}, {"gpu_index": 0, "watts": 100000}} {
		if r := e.api("POST", "/api/rigs/"+rg.id+"/power", bad); r.code != 400 {
			t.Errorf("%v accepted: %d", bad, r.code)
		}
	}
	if r := e.api("POST", "/api/rigs/"+rg.id+"/power", map[string]int{"gpu_index": 0, "watts": 250}); r.code != 200 {
		t.Errorf("valid power limit: %d %s", r.code, r.body)
	}
}

func TestRemovingARigRevokesItsKey(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	if r := e.api("POST", "/api/rigs/"+rg.id+"/remove", nil); r.code != 200 {
		t.Fatalf("remove: %d", r.code)
	}
	if _, r := e.sync(rg, proto.SyncRequest{}); r.code != 401 {
		t.Errorf("a removed rig can still sync: %d", r.code)
	}
	if got := len(e.state().Rigs); got != 0 {
		t.Errorf("%d rigs left", got)
	}
	if r := e.api("POST", "/api/rigs/"+rg.id+"/remove", nil); r.code != 404 {
		t.Errorf("removing twice = %d, want 404", r.code)
	}
	e.h.mu.Lock()
	_, kept := e.h.rt[rg.id]
	e.h.mu.Unlock()
	if kept {
		t.Errorf("the removed rig's queue and telemetry are still in memory")
	}
}

func TestRenameIsCleanedUp(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	if r := e.api("POST", "/api/rigs/"+rg.id+"/rename", map[string]string{"name": "  "}); r.code != 400 {
		t.Errorf("blank name = %d", r.code)
	}
	e.api("POST", "/api/rigs/"+rg.id+"/rename", map[string]string{"name": "Attic\x1b[31m rig"})
	if got := e.rigView(rg.id).Name; got != "Attic[31m rig" {
		t.Errorf("name = %q", got)
	}
}

func TestRigHealthAndHeadline(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	if got := e.state().Headline; !strings.Contains(got, "No rigs yet") {
		t.Errorf("empty hub headline = %q", got)
	}
	a, b := e.joinedRig("a"), e.joinedRig("b")
	if got := e.state().Headline; !strings.Contains(got, "2 new rigs waiting") {
		t.Errorf("headline = %q", got)
	}
	e.accept(a)
	e.accept(b)
	mining := proto.SyncRequest{Status: proto.Status{
		GPUs:   []proto.GPU{{Index: 0, Name: "RTX", TempC: 60, PowerW: 200}},
		Miners: []proto.Miner{{Miner: "onezero", Pid: 1, Alive: true}},
	}}
	e.sync(a, mining)
	e.sync(b, proto.SyncRequest{Status: proto.Status{GPUs: []proto.GPU{{Index: 0, TempC: 50}}}})
	if v := e.rigView(a.id); v.Health != "mining" || v.PowerW != 200 {
		t.Errorf("a = %s %v W", v.Health, v.PowerW)
	}
	if v := e.rigView(b.id); v.Health != "idle" {
		t.Errorf("b = %s", v.Health)
	}
	if got := e.state().Headline; !strings.Contains(got, "1 of 2 rigs mining") {
		t.Errorf("headline = %q", got)
	}
	// too hot
	hot := mining
	hot.Status.GPUs = []proto.GPU{{Index: 0, TempC: 92}}
	e.sync(a, hot)
	if v := e.rigView(a.id); v.Health != "hot" {
		t.Errorf("a = %s, want hot", v.Health)
	}
	if st := e.state(); st.Attention != 1 || !strings.Contains(st.Headline, "1 of 2 rigs need attention") {
		t.Errorf("attention %d, headline %q", st.Attention, st.Headline)
	}
	// silent for three check-ins: offline, and it still counts as needing attention
	e.sync(a, mining)
	e.clock.Advance(16 * time.Second)
	if v := e.rigView(a.id); v.Health != "offline" || v.Online {
		t.Errorf("a = %s online=%v, want offline", v.Health, v.Online)
	}
	e.sync(a, mining)
	e.sync(b, proto.SyncRequest{Status: proto.Status{GPUs: []proto.GPU{{Index: 0, TempC: 50}}, Miners: []proto.Miner{{Miner: "onezero", Alive: true}}}})
	if got := e.state().Headline; !strings.Contains(got, "All 2 rigs are mining") {
		t.Errorf("headline = %q", got)
	}
}

func TestRigReportsAreCleaned(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	long := strings.Repeat("A", 5000)

	// at enrolment ...
	rg := e.joinedRig("evil\x1b]0;x\x07host")
	if v := e.rigView(rg.id); strings.ContainsAny(v.Host.Hostname+v.Name, "\x1b\x07") {
		t.Errorf("a hostname from enrolment was kept raw: %q / %q", v.Host.Hostname, v.Name)
	}
	// ... and, once the owner has accepted the rig, at every check-in
	e.accept(rg)
	e.sync(rg, proto.SyncRequest{
		Host: proto.Host{Hostname: "evil\x1b]0;x\x07host2", OS: long, Arch: long, AgentVersion: long},
		Status: proto.Status{GPUs: []proto.GPU{{Name: "<b>" + long}}, GPUError: long,
			Miners: []proto.Miner{{Miner: long}}},
	})
	v := e.rigView(rg.id)
	if v.Host.Hostname != "evil]0;xhost2" {
		t.Errorf("the accepted rig's new hostname was not stored cleaned: %q", v.Host.Hostname)
	}
	if len(v.Host.OS) > 32 || len(v.Host.Arch) > 32 || len(v.Host.AgentVersion) > 32 || len(v.GPUs[0].Name) > 100 || len(v.GPUError) > 300 || len(v.Miners[0].Miner) > 48 {
		t.Errorf("rig-supplied text was not bounded: %+v", v)
	}
	// oversized bodies are refused
	big := make([]byte, 300<<10)
	for i := range big {
		big[i] = ' '
	}
	r := e.do(&http.Client{Transport: e.ts.Client().Transport}, "POST", proto.SyncPath, append([]byte(`{"host":{}}`), big...),
		map[string]string{proto.RigIDHeader: rg.id, "Authorization": "Bearer " + rg.key})
	if r.code == 200 {
		t.Errorf("a 300 KB sync body was accepted")
	}
}

func TestLimitsOnRigsAndQueue(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(20, 60)
	for i := 0; i < maxPendingRigs; i++ {
		if i%20 == 19 {
			jc = e.joinCode(20, 60)
		}
		if _, r := e.enroll(jc.Token, "r"); r.code != 200 {
			t.Fatalf("rig %d: %d %s", i, r.code, r.body)
		}
	}
	if _, r := e.enroll(jc.Token, "one too many"); r.code != 429 {
		t.Errorf("rig number %d = %d, want 429", maxPendingRigs+1, r.code)
	}

	rg := e.state().Rigs[0]
	e.accept(rig{id: rg.ID})
	var last result
	for i := 0; i < maxCommands+5; i++ {
		last = e.api("POST", "/api/rigs/"+rg.ID+"/stop", nil)
	}
	if last.code != 409 {
		t.Errorf("an unbounded queue: last stop = %d, want 409", last.code)
	}
	// a refused command leaves nothing behind
	e.h.mu.Lock()
	queued := len(e.h.rt[rg.ID].cmds)
	e.h.mu.Unlock()
	if queued != maxCommands {
		t.Errorf("%d commands queued, want exactly %d", queued, maxCommands)
	}
	if r := e.api("POST", "/api/rigs/"+rg.ID+"/plan", map[string]any{"plan": testPlan}); r.code != 409 {
		t.Errorf("a plan for a rig with a full queue = %d, want 409", r.code)
	}
}

func TestGuessingIsThrottled(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	other := e.newClient()
	var codes []int
	for i := 0; i < 8; i++ {
		codes = append(codes, e.do(other, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil).code)
	}
	if codes[len(codes)-1] != 429 {
		t.Errorf("login guesses were never slowed down: %v", codes)
	}
	// even the right password waits while locked out
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 429 || r.hdr.Get("Retry-After") == "" {
		t.Errorf("right password during lockout = %d (Retry-After %q)", r.code, r.hdr.Get("Retry-After"))
	}
	e.clock.Advance(20 * time.Minute)
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 200 {
		t.Errorf("after the lockout: %d", r.code)
	}

	// join-code guessing is throttled the same way
	var enrollCodes []int
	for i := 0; i < 8; i++ {
		_, r := e.enroll("wrong-wrong-wrong-wrong", "x")
		enrollCodes = append(enrollCodes, r.code)
	}
	if enrollCodes[len(enrollCodes)-1] != 429 {
		t.Errorf("join-code guesses were never slowed down: %v", enrollCodes)
	}
}

func TestSessionsEndWhenThePasswordIsReset(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	if e.api("GET", "/api/state", nil).code != 200 {
		t.Fatal("not signed in")
	}
	secret, err := newSetupSecret("ABCD-EFGH-JKMN")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.update(func(s *state) error { s.Admin, s.SetupCode = nil, secret; return nil }); err != nil {
		t.Fatal(err)
	}
	if r := e.api("GET", "/api/state", nil); r.code != 401 {
		t.Errorf("a session survived a password reset: %d", r.code)
	}
	// and the new setup code works, once
	if r := e.do(e.newClient(), "POST", "/api/setup", map[string]string{"code": "ABCD-EFGH-JKMN", "password": "a brand new password"}, nil); r.code != 200 {
		t.Errorf("setup after reset: %d %s", r.code, r.body)
	}
}

// A session ends after 12 hours without the owner doing anything. The page's
// own polling (GET /api/state every few seconds) does not count as the owner:
// otherwise a dashboard left open on a TV would never sign out.
func TestSessionsEndWhenNobodyIsThere(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	e.clock.Advance(5 * time.Hour)
	if e.api("GET", "/api/state", nil).code != 200 {
		t.Fatal("session ended early")
	}
	e.clock.Advance(5 * time.Hour)
	if e.api("GET", "/api/state", nil).code != 200 {
		t.Fatal("session ended early")
	}
	e.clock.Advance(5 * time.Hour) // 15 h, and only the page's own polling in between
	if r := e.api("GET", "/api/state", nil); r.code != 401 {
		t.Errorf("a page that only polled kept the session alive for 15 hours: %d", r.code)
	}
	if got := e.do(e.admin, "GET", "/api/session", nil, nil).json(t)["state"]; got != "login" {
		t.Errorf("session state after it ended = %v", got)
	}
}

func TestActivityKeepsASessionAliveUntilTheSevenDayLimit(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	var days float64
	for i := 0; i < 20; i++ {
		e.clock.Advance(11 * time.Hour)
		days += 11.0 / 24
		r := e.api("POST", "/api/activity", nil) // the page sends this when the owner clicks or types
		if days < 7 && r.code != 200 {
			t.Fatalf("after %.1f days of regular use the session ended: %d", days, r.code)
		}
		if days > 7.1 {
			if r.code != 401 {
				t.Errorf("a session outlived the 7-day limit (%.1f days): %d", days, r.code)
			}
			return
		}
	}
	t.Fatal("test did not reach the limit")
}

func TestClickingKeepsTheSessionAlive(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.clock.Advance(11 * time.Hour)
	e.accept(rg) // a change made by the owner counts as activity
	e.clock.Advance(11 * time.Hour)
	if r := e.api("GET", "/api/state", nil); r.code != 200 {
		t.Errorf("a session in active use ended: %d", r.code)
	}
}

// Queued commands are only ever handed to an accepted rig, even if the rig's
// state were to go back to pending after they were queued.
func TestPendingRigNeverReceivesQueuedCommands(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	if r := e.api("POST", "/api/rigs/"+rg.id+"/stop", nil); r.code != 200 {
		t.Fatal(r.code)
	}
	if err := e.st.update(func(s *state) error { s.rig(rg.id).State = proto.StatePending; return nil }); err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 0 {
		t.Errorf("a pending rig was handed commands: %+v", resp.Commands)
	}
}
