package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/httpx"
	"github.com/kkevarms/fleet-manager/internal/proto"
)

// A burst of parallel guesses must not all get through before the first one is
// counted: the count happens before the slow password hash, not after it.
func TestParallelGuessesAreCountedBeforeTheyAreChecked(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	const burst = 40
	codes := make([]int, burst)
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.try(e.newClient(), "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			codes[i] = r.code
		}()
	}
	wg.Wait()
	var checked, refused int
	for _, c := range codes {
		switch c {
		case 401:
			checked++
		case 429:
			refused++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if checked != freeAttempts || refused != burst-freeAttempts {
		t.Errorf("%d guesses were checked and %d refused; want exactly %d and %d", checked, refused, freeAttempts, burst-freeAttempts)
	}
}

// A lockout ends: the first try afterwards is allowed (and the right password
// signs in), but a wrong one locks for longer.
func TestLockoutEndsAndGrowsWithMoreMistakes(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	other := e.newClient()
	wrong := func() result {
		return e.do(other, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil)
	}
	for i := 0; i < freeAttempts; i++ {
		if r := wrong(); r.code != 401 {
			t.Fatalf("try %d = %d, want 401", i+1, r.code)
		}
	}
	if r := wrong(); r.code != 429 {
		t.Fatalf("try %d = %d, want 429", freeAttempts+1, r.code)
	}
	e.clock.Advance(baseLockout + time.Second)
	if r := wrong(); r.code != 401 { // allowed again, but wrong
		t.Fatalf("the first try after a lockout = %d, want 401", r.code)
	}
	e.clock.Advance(baseLockout + time.Second) // the second lockout is longer than the first
	if r := wrong(); r.code != 429 {
		t.Errorf("a repeat offender got back in after only the first lockout: %d", r.code)
	}
	e.clock.Advance(2 * baseLockout)
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 200 {
		t.Errorf("the right password after the lockout = %d", r.code)
	}
	// and a right password starts the count over
	other2 := e.newClient()
	for i := 0; i < freeAttempts-1; i++ {
		e.do(other2, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil)
	}
	if r := e.do(other2, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 200 {
		t.Fatal(r.code)
	}
	for i := 0; i < freeAttempts; i++ {
		if r := wrong(); r.code != 401 {
			t.Fatalf("after a good sign-in, try %d = %d, want 401", i+1, r.code)
		}
	}
}

func TestSetupAfterSetupIsRefusedAndStillThrottled(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	body := map[string]string{"code": e.setupCode, "password": "another long password"}
	for i := 0; i < freeAttempts; i++ {
		if r := e.do(e.newClient(), "POST", "/api/setup", body, nil); r.code != 409 {
			t.Fatalf("setup on a hub that is set up (try %d) = %d, want 409", i+1, r.code)
		}
	}
	if r := e.do(e.newClient(), "POST", "/api/setup", body, nil); r.code != 429 {
		t.Errorf("setup spam was never slowed down: %d", r.code)
	}
}

func TestJoiningAndSigningInAreThrottledSeparately(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(1, 60)

	// a flood of wrong passwords must not keep a rig from joining
	other := e.newClient()
	for i := 0; i < 10; i++ {
		e.do(other, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil)
	}
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 429 {
		t.Fatalf("the sign-in lockout did not hold: %d", r.code)
	}
	if _, r := e.enroll(jc.Token, "garage"); r.code != 200 {
		t.Errorf("a rig could not join while someone guessed passwords: %d %s", r.code, r.body)
	}

	// and a flood of wrong join codes must not lock the owner out
	for i := 0; i < 10; i++ {
		e.enroll("wrong-wrong-wrong-wrong", "x")
	}
	if _, r := e.enroll(e.joinCode(1, 60).Token, "x"); r.code != 429 {
		t.Fatalf("the join lockout did not hold: %d", r.code)
	}
	fresh := e.newClient()
	e.clock.Advance(time.Minute) // sign-in lockout from above has passed; join lockout (longer) may not have
	if r := e.do(fresh, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 200 {
		t.Errorf("the owner could not sign in while rigs guessed join codes: %d", r.code)
	}
}

// A good join must not wipe the count of wrong passwords.
func TestAJoinDoesNotForgiveWrongPasswords(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	other := e.newClient()
	for i := 0; i < freeAttempts-1; i++ {
		e.do(other, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil)
	}
	if _, r := e.enroll(e.joinCode(1, 60).Token, "garage"); r.code != 200 {
		t.Fatal(r.code)
	}
	e.do(other, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, nil) // the fifth
	if r := e.do(other, "POST", "/api/login", map[string]string{"password": testPassword}, nil); r.code != 429 {
		t.Errorf("a join reset the sign-in guess counter: %d", r.code)
	}
}

func TestForwardingHeadersDoNotChooseWhoIsThrottled(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	other := e.newClient()
	var last int
	for i := 0; i < freeAttempts+2; i++ {
		last = e.do(other, "POST", "/api/login", map[string]string{"password": "wrong wrong wrong"}, map[string]string{
			"X-Forwarded-For": fmt.Sprintf("10.9.8.%d", i), "X-Real-IP": fmt.Sprintf("10.1.1.%d", i), "Forwarded": fmt.Sprintf("for=10.2.2.%d", i),
		}).code
	}
	if last != 429 {
		t.Errorf("a client picked its own throttle bucket with a forged header: %d", last)
	}
}

func TestClientKeys(t *testing.T) {
	key := func(remote string) string { return clientKey(&http.Request{RemoteAddr: remote}) }
	if got := key("192.168.1.7:5555"); got != "192.168.1.7" {
		t.Errorf("IPv4 key = %q", got)
	}
	a, b := key("[2001:db8:1:2:aaaa:bbbb:cccc:dddd]:1"), key("[2001:db8:1:2::1]:2")
	if a != b {
		t.Errorf("one machine can use any address in its /64, so these must share a key: %q %q", a, b)
	}
	if c := key("[2001:db8:1:3::1]:2"); c == a {
		t.Errorf("different /64s share a key: %q", c)
	}
	if got := key("garbage"); got != "garbage" {
		t.Errorf("unparseable address key = %q", got)
	}
	// a link-local address carries a zone (%eth0); an attacker on the same
	// network must not get a fresh bucket for every address they make up
	z1, z2 := key("[fe80::1%eth0]:5555"), key("[fe80::dead:beef%eth0]:5555")
	if z1 != z2 || strings.Contains(z1, "%") {
		t.Errorf("zoned link-local addresses got separate or zoned keys: %q %q", z1, z2)
	}
	if got := key("[::ffff:192.168.1.7]:80"); got != "192.168.1.7" {
		t.Errorf("an IPv4-mapped address should count as IPv4: %q", got)
	}
}

func TestPeerAddrIsTheRealAddress(t *testing.T) {
	r := &http.Request{RemoteAddr: "[2001:db8:1:2:aaaa:bbbb:cccc:dddd]:1234"}
	if got := peerAddr(r); got != "2001:db8:1:2:aaaa:bbbb:cccc:dddd" {
		t.Errorf("peerAddr = %q (the owner needs the real address, not the /64)", got)
	}
	if got := peerAddr(&http.Request{RemoteAddr: "192.168.1.7:5"}); got != "192.168.1.7" {
		t.Errorf("peerAddr = %q", got)
	}
}

func TestGuessingFromManyAddressesHitsTheGlobalCap(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	th := newThrottle()
	th.now = func() time.Time { return now }
	for i := 0; i < globalTries; i++ {
		if ok, _ := th.attempt(fmt.Sprintf("10.%d.%d.1", i/250, i%250)); !ok {
			t.Fatalf("try %d from its own address was refused", i+1)
		}
	}
	if ok, wait := th.attempt("192.0.2.1"); ok || wait <= 0 {
		t.Errorf("guessing spread over %d addresses was not slowed down", globalTries)
	}
	now = now.Add(globalLockout + time.Second)
	if ok, _ := th.attempt("192.0.2.1"); !ok {
		t.Error("the global lockout never ended")
	}
	// an old burst is forgotten
	now = now.Add(20 * time.Minute)
	for i := 0; i < globalTries-1; i++ {
		th.attempt(fmt.Sprintf("10.%d.%d.2", i/250, i%250))
	}
	if ok, _ := th.attempt("192.0.2.9"); !ok {
		t.Error("tries from long ago still count")
	}
}

func TestLogoutReallyEndsTheSession(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	stolen := e.sessionCookie(e.admin)
	if stolen == "" {
		t.Fatal("no session cookie")
	}
	replay := func() int {
		return e.do(e.newClient(), "GET", "/api/state", nil, map[string]string{"Cookie": sessionCookie + "=" + stolen}).code
	}
	if got := replay(); got != 200 {
		t.Fatalf("the cookie does not work before logout: %d", got)
	}
	e.api("POST", "/api/logout", nil)
	if got := replay(); got != 401 {
		t.Errorf("a copied session cookie still works after the owner signed out: %d", got)
	}
}

// fleet-hub reset-password edits hub.json from outside the running hub. Every
// browser must be signed out, and join codes made earlier must stop working:
// they may be what the owner is worried about.
func TestResetFromTheCommandLineSignsEveryoneOutAndCancelsJoinCodes(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(5, 60)
	if len(e.state().Enrollments) != 1 {
		t.Fatal("no open join code")
	}
	dir := filepath.Dir(e.st.path)
	t.Setenv("FLEET_HUB_DATA", dir)
	var out bytes.Buffer
	if err := run([]string{"reset-password"}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Setup code:") || !strings.Contains(out.String(), dir) {
		t.Errorf("the output should show the code and which hub it reset: %q", out.String())
	}
	if r := e.api("GET", "/api/state", nil); r.code != 401 {
		t.Errorf("a signed-in browser survived the reset: %d", r.code)
	}
	if got := e.do(e.newClient(), "GET", "/api/session", nil, nil).json(t)["state"]; got != "setup" {
		t.Errorf("after a reset the hub should ask for setup, not sign-in: %v", got)
	}
	if _, r := e.enroll(jc.Token, "latecomer"); r.code != 403 {
		t.Errorf("a join code from before the reset still works: %d", r.code)
	}
}

func TestSettingUpAgainAfterAResetNeedsTheNewCodeOnly(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	t.Setenv("FLEET_HUB_DATA", filepath.Dir(e.st.path))
	var out bytes.Buffer
	if err := run([]string{"reset-password"}, &out); err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`Setup code:\s+([A-Z0-9-]+)`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("no setup code in %q", out.String())
	}
	fresh := e.newClient()
	if r := e.do(fresh, "POST", "/api/setup", map[string]string{"code": e.setupCode, "password": "a brand new password"}, nil); r.code != 403 {
		t.Errorf("the old setup code worked after a reset: %d", r.code)
	}
	if r := e.do(fresh, "POST", "/api/setup", map[string]string{"code": m[1], "password": "a brand new password"}, nil); r.code != 200 {
		t.Errorf("the new setup code: %d %s", r.code, r.body)
	}
}

// If the password changes while a sign-in is being checked (it takes a moment
// by design), the old password must not produce a session.
func TestSignInThatRacesAPasswordResetIsRefused(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	// make checking the password take long enough to change it in the middle
	var slow *adminCred
	var err error
	withIterations(slowIterations(400*time.Millisecond), func() { slow, err = newAdminCred(testPassword) })
	if err != nil {
		t.Fatal(err)
	}
	e.st.update(func(s *state) error { s.Admin = slow; return nil })

	done := make(chan result, 1)
	go func() {
		r, err := e.try(e.newClient(), "POST", "/api/login", map[string]string{"password": testPassword}, nil)
		if err != nil {
			t.Error(err)
		}
		done <- r
	}()
	waitForPasswordCheck(t)
	other, _ := newAdminCred("a completely different password")
	e.st.update(func(s *state) error { s.Admin = other; return nil })
	r := <-done
	if r.code == 200 {
		t.Errorf("a sign-in with the old password succeeded after the password changed: %s", r.body)
	}
	if strings.Contains(strings.Join(r.hdr["Set-Cookie"], ";"), sessionCookie+"=") && strings.Contains(string(r.body), "ok") {
		t.Error("a session cookie was issued")
	}
}

func TestEveryDashboardChangeNeedsJSON(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	jc := e.joinCode(1, 60)
	enrollID := e.state().Enrollments[0].ID
	_ = jc
	// every POST route behind the session; a new one must be added here
	routes := []string{
		"/api/logout", "/api/activity", "/api/enrollments", "/api/enrollments/" + enrollID + "/revoke",
		"/api/rigs/" + rg.id + "/accept", "/api/rigs/" + rg.id + "/rename", "/api/rigs/" + rg.id + "/remove",
		"/api/rigs/" + rg.id + "/plan", "/api/rigs/" + rg.id + "/stop", "/api/rigs/" + rg.id + "/power",
	}
	for _, path := range routes {
		for name, ct := range map[string]string{"text/plain": "text/plain", "form": "application/x-www-form-urlencoded", "none": ""} {
			hdr := map[string]string{"Content-Type": ct}
			r := e.do(e.admin, "POST", path, []byte("{}"), hdr)
			if r.code != http.StatusUnsupportedMediaType {
				t.Errorf("POST %s as %s = %d, want 415", path, name, r.code)
			}
		}
	}
	// nothing above changed anything
	if v := e.rigView(rg.id); v.State != proto.StatePending || len(v.Commands) != 0 {
		t.Errorf("a refused request changed the rig: %+v", v)
	}
	if len(e.state().Enrollments) != 1 {
		t.Error("a refused request changed the join codes")
	}
	// the dashboard's own body-less calls send "{}" and work
	if r := e.api("POST", "/api/activity", nil); r.code != 200 {
		t.Errorf("activity = %d", r.code)
	}
}

func TestOpenJoinCodesCanBeCancelled(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	jc := e.joinCode(3, 60)
	ens := e.state().Enrollments
	if len(ens) != 1 || ens[0].UsesLeft != 3 {
		t.Fatalf("open codes: %+v", ens)
	}
	if r := e.do(e.newClient(), "POST", "/api/enrollments/"+ens[0].ID+"/revoke", nil, nil); r.code != 401 {
		t.Errorf("revoking without a session = %d", r.code)
	}
	if r := e.api("POST", "/api/enrollments/"+ens[0].ID+"/revoke", nil); r.code != 200 {
		t.Fatalf("revoke: %d %s", r.code, r.body)
	}
	if _, r := e.enroll(jc.Token, "late"); r.code != 403 {
		t.Errorf("a cancelled join code still works: %d", r.code)
	}
	if got := len(e.state().Enrollments); got != 0 {
		t.Errorf("%d codes still listed", got)
	}
	if r := e.api("POST", "/api/enrollments/"+ens[0].ID+"/revoke", nil); r.code != 404 {
		t.Errorf("cancelling twice = %d, want 404", r.code)
	}
}

func TestPairingCodeLetsTheOwnerMatchARigToItsComputer(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	a, b := e.joinedRig("a"), e.joinedRig("b")
	re := regexp.MustCompile(`^[0-9A-Z]{3}-[0-9A-Z]{3}$`)
	va, vb := e.rigView(a.id), e.rigView(b.id)
	if !re.MatchString(va.PairingCode) || va.PairingCode != proto.PairingCode(a.key) {
		t.Errorf("the dashboard shows %q, the rig shows %q", va.PairingCode, proto.PairingCode(a.key))
	}
	if va.PairingCode == vb.PairingCode {
		t.Errorf("two rigs show the same pairing code %q (chance of 1 in 16 million)", va.PairingCode)
	}
	// it stays the same after the rig is accepted
	e.accept(a)
	if got := e.rigView(a.id).PairingCode; got != va.PairingCode {
		t.Errorf("pairing code changed: %q -> %q", va.PairingCode, got)
	}
}

func TestOneRigCannotBreakTheDashboardWithHugeNumbers(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	e.sync(rg, proto.SyncRequest{Status: proto.Status{GPUs: []proto.GPU{
		{Index: 1 << 40, TempC: 1e308, PowerW: 1e308, PowerLimitW: -1e308, ClockMHz: 1 << 60, UtilPct: -5},
		{Index: 1, TempC: 1e308, PowerW: 1e308},
	}}})
	r := e.api("GET", "/api/state", nil)
	if r.code != 200 {
		t.Fatalf("one rig's numbers broke the dashboard: %d %s", r.code, r.body)
	}
	v := e.rigView(rg.id)
	if v.PowerW > 10000 || v.MaxTempC > 200 || v.GPUs[0].Index > 63 || v.GPUs[0].UtilPct < 0 || v.GPUs[0].PowerLimitW < 0 {
		t.Errorf("numbers were not clamped: %+v", v)
	}
}

func TestInvisibleControlCharactersAreStripped(t *testing.T) {
	for in, want := range map[string]string{
		"a\u202Eb\u200Bc":  "abc", // bidi override, zero-width space
		"x\u2028y\u2029z":  "xyz", // line and paragraph separators
		"tab\there\r\nnew": "tabherenew",
		"bad\xffutf8":      "bad?utf8",
		"  padded  ":       "padded",
		"café — ready":     "café — ready",
	} {
		if got := cleanText(in, 64); got != want {
			t.Errorf("cleanText(%q) = %q, want %q", in, got, want)
		}
	}
	if got := cleanText(strings.Repeat("é", 100), 63); len(got) > 63 || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("truncation split a character: %q", got)
	}
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.api("POST", "/api/rigs/"+rg.id+"/rename", map[string]string{"name": "Attic\u202E rig"})
	if got := e.rigView(rg.id).Name; got != "Attic rig" {
		t.Errorf("name = %q", got)
	}
}

func TestPendingRigCannotEditWhatTheDashboardShows(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	before, _ := os.Stat(e.st.path)
	for i := 0; i < 3; i++ {
		e.sync(rg, proto.SyncRequest{Host: proto.Host{Hostname: "definitely-the-owners-laptop", OS: "linux"}})
	}
	if got := e.rigView(rg.id).Host.Hostname; got != "garage" {
		t.Errorf("a rig that has not been accepted changed its own name on the dashboard: %q", got)
	}
	after, _ := os.Stat(e.st.path)
	if !os.SameFile(before, after) {
		t.Error("check-ins from a pending rig rewrote hub.json")
	}

	e.accept(rg)
	e.sync(rg, proto.SyncRequest{Host: proto.Host{Hostname: "garage-2", OS: "linux"}})
	if got := e.rigView(rg.id).Host.Hostname; got != "garage-2" {
		t.Errorf("an accepted rig could not update its host details: %q", got)
	}
	mid, _ := os.Stat(e.st.path)
	for i := 0; i < 5; i++ { // the same details again and again are not worth a disk write
		e.sync(rg, proto.SyncRequest{Host: proto.Host{Hostname: "garage-2", OS: "linux"}})
	}
	end, _ := os.Stat(e.st.path)
	if !os.SameFile(mid, end) {
		t.Error("identical check-ins rewrote hub.json every time")
	}
}

func TestARigThatCallsTooOftenIsSlowedDown(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	a, b := e.joinedRig("a"), e.joinedRig("b")
	e.h.minSyncGap = time.Hour
	if _, r := e.sync(a, proto.SyncRequest{}); r.code != 200 {
		t.Fatalf("first check-in = %d", r.code)
	}
	if _, r := e.sync(a, proto.SyncRequest{}); r.code != 429 || r.hdr.Get("Retry-After") == "" {
		t.Errorf("second check-in straight after = %d (Retry-After %q)", r.code, r.hdr.Get("Retry-After"))
	}
	if _, r := e.sync(b, proto.SyncRequest{}); r.code != 200 {
		t.Errorf("one rig's calls slowed another: %d", r.code)
	}
}

func TestOldCommandsAreDroppedNotRunLater(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	e.clock.Advance(commandTTL + time.Minute) // the rig was off for a while
	resp, _ := e.sync(rg, proto.SyncRequest{})
	if len(resp.Commands) != 0 {
		t.Errorf("a stop queued %v ago was handed to a rig that came back: %+v", commandTTL+time.Minute, resp.Commands)
	}
	if v := e.rigView(rg.id); v.Commands[0].State != "failed" || !strings.Contains(v.Commands[0].Detail, "send it again") {
		t.Errorf("the dashboard should say it was dropped: %+v", v.Commands[0])
	}
}

// A command nobody answered is offered again, but never on top of something
// the rig has done since: an old "start" must not undo a newer "stop".
func TestUnansweredCommandIsNotReplayedOverNewerWork(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	start := e.api("POST", "/api/rigs/"+rg.id+"/plan", map[string]any{"plan": testPlan}).json(t)["command_id"].(string)
	if resp, _ := e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 1 || resp.Commands[0].ID != start {
		t.Fatalf("first delivery: %+v", resp.Commands)
	} // ...and the rig never answers
	stop := e.api("POST", "/api/rigs/"+rg.id+"/stop", nil).json(t)["command_id"].(string)
	resp, _ := e.sync(rg, proto.SyncRequest{})
	if len(resp.Commands) != 1 || resp.Commands[0].ID != stop {
		t.Fatalf("the stop should be delivered alone: %+v", resp.Commands)
	}
	e.sync(rg, proto.SyncRequest{Results: []proto.CommandResult{{ID: stop, OK: true}}})
	e.clock.Advance(redeliverAfter + time.Second)
	resp, _ = e.sync(rg, proto.SyncRequest{})
	if len(resp.Commands) != 0 {
		t.Errorf("an old start was redelivered after a newer stop finished: %+v", resp.Commands)
	}
	for _, c := range e.rigView(rg.id).Commands {
		if c.ID == start && (c.State != "failed" || !strings.Contains(c.Detail, "newer command")) {
			t.Errorf("the skipped start should say why: %+v", c)
		}
	}
}

func TestInternalErrorsDoNotLeakDetails(t *testing.T) {
	rec := httptest.NewRecorder()
	writeHubError(rec, errors.New("open /var/lib/fleet-hub/hub.json: permission denied"))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "/var/lib") || strings.Contains(rec.Body.String(), "permission") {
		t.Errorf("an internal error showed its detail: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	writeHubError(rec, httpx.Conflict("this rig has too many commands waiting"))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "too many commands") {
		t.Errorf("a deliberate error lost its message: %d %s", rec.Code, rec.Body)
	}
}

func TestSessionCookieDiesWithTheBrowser(t *testing.T) {
	e := newHubEnv(t)
	r := e.do(e.admin, "POST", "/api/setup", map[string]string{"code": e.setupCode, "password": testPassword}, nil)
	for _, c := range r.hdr["Set-Cookie"] {
		if strings.HasPrefix(c, sessionCookie+"=") && (strings.Contains(strings.ToLower(c), "max-age") || strings.Contains(strings.ToLower(c), "expires")) {
			t.Errorf("the session cookie outlives the browser: %s", c)
		}
	}
}

// Whatever a wrong setup code looks like (empty, wrong, enormous, a hash of
// the right one), the hub stays in setup state and refuses it.
func TestWrongSetupCodesAreRefused(t *testing.T) {
	e := newHubEnv(t)
	for _, code := range []string{"", "AAAA-AAAA-AAAA", strings.Repeat("A", 500), fmt.Sprintf("%x", sha256.Sum256([]byte(e.setupCode)))} {
		if r := e.do(e.newClient(), "POST", "/api/setup", map[string]string{"code": code, "password": testPassword}, nil); r.code != 403 && r.code != 429 {
			t.Errorf("setup with code %.20q = %d", code, r.code)
		}
		e.clock.Advance(20 * time.Minute)
	}
	if got := e.do(e.admin, "GET", "/api/session", nil, nil).json(t)["state"]; got != "setup" {
		t.Errorf("a wrong setup code changed the hub: %v", got)
	}
}

// slowIterations is how many PBKDF2 rounds take about d on this machine, for
// tests that need to change something while a password is being checked.
func slowIterations(d time.Duration) int {
	start := time.Now()
	derive("x", []byte("0123456789abcdef"), 20000)
	per := time.Since(start) / 20000
	if per <= 0 {
		per = time.Nanosecond
	}
	return int(d / per)
}

func withIterations(n int, fn func()) {
	old := pbkdf2Iterations
	pbkdf2Iterations = n
	defer func() { pbkdf2Iterations = old }()
	fn()
}

func waitForPasswordCheck(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(kdfSlots) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the request never started checking the password")
		}
		time.Sleep(time.Millisecond)
	}
}

// If `fleet-hub setup-code` replaces the code while someone is entering the old
// one, the old one must not finish setting the hub up.
func TestSetupWithACodeThatIsReplacedMidwayIsRefused(t *testing.T) {
	e := newHubEnv(t)
	var slow *adminCred
	withIterations(slowIterations(400*time.Millisecond), func() { slow, _ = newSetupSecret(e.setupCode) })
	e.st.update(func(s *state) error { s.SetupCode = slow; return nil })

	done := make(chan result, 1)
	go func() {
		r, err := e.try(e.newClient(), "POST", "/api/setup", map[string]string{"code": e.setupCode, "password": testPassword}, nil)
		if err != nil {
			t.Error(err)
		}
		done <- r
	}()
	waitForPasswordCheck(t)
	replacement, _ := newSetupSecret("ZZZZ-ZZZZ-ZZZZ")
	e.st.update(func(s *state) error { s.SetupCode = replacement; return nil })
	if r := <-done; r.code != 403 {
		t.Errorf("a setup code that was replaced during the check still worked: %d %s", r.code, r.body)
	}
	if got := e.do(e.newClient(), "GET", "/api/session", nil, nil).json(t)["state"]; got != "setup" {
		t.Errorf("the hub left setup state: %v", got)
	}
}

// A dashboard request that was accepted before a password reset, but whose body
// is still on its way, must not take effect after the reset.
func TestRequestStartedBeforeAResetCannotFinishAfterIt(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	cookie := e.sessionCookie(e.admin)
	addr := e.ts.Listener.Addr().String()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	body := `{"uses":20,"minutes":120}`
	fmt.Fprintf(conn, "POST /api/enrollments HTTP/1.1\r\nHost: %s\r\nCookie: %s=%s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		addr, sessionCookie, cookie, len(body))
	time.Sleep(300 * time.Millisecond) // the hub has read the headers and is waiting for the body

	secret, _ := newSetupSecret("ABCD-EFGH-JKMN")
	e.st.update(func(s *state) error { s.Admin, s.SetupCode, s.Enrollments = nil, secret, nil; return nil })
	io.WriteString(conn, body)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("a request that began before the reset finished after it: %d", resp.StatusCode)
	}
	e.st.view(func(s *state) {
		if len(s.Enrollments) != 0 {
			t.Errorf("a join code was made after the password was reset: %+v", s.Enrollments)
		}
	})
}

func TestUnansweredCommandsExpireWhateverTheirState(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)

	// handed over, never answered, and the rig goes dark for three days
	e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	if resp, _ := e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 1 {
		t.Fatalf("first delivery: %+v", resp.Commands)
	}
	e.clock.Advance(72 * time.Hour)
	e.do(e.admin, "POST", "/api/login", map[string]string{"password": testPassword}, nil) // the owner's session ended meanwhile
	if resp, _ := e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 0 {
		t.Errorf("a three-day-old command was handed to a rig that came back: %+v", resp.Commands)
	}
	if v := e.rigView(rg.id); v.Commands[0].State != "failed" || !strings.Contains(v.Commands[0].Detail, "send it again") {
		t.Errorf("the owner should be told it was dropped: %+v", v.Commands[0])
	}

	// an old plan that was sent, then a newer stop that was not: neither runs
	e.api("POST", "/api/rigs/"+rg.id+"/plan", map[string]any{"plan": testPlan})
	e.sync(rg, proto.SyncRequest{})
	e.clock.Advance(5 * time.Minute)
	e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	e.clock.Advance(40 * time.Minute)
	if resp, _ := e.sync(rg, proto.SyncRequest{}); len(resp.Commands) != 0 {
		t.Errorf("the rig came back to old orders: %+v", resp.Commands)
	}
}

func TestACallThatIsTooEarlyIsRefusedBeforeItsBodyIsRead(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.h.minSyncGap = time.Hour
	if _, r := e.sync(rg, proto.SyncRequest{}); r.code != 200 {
		t.Fatal(r.code)
	}
	r := e.do(&http.Client{Transport: e.ts.Client().Transport}, "POST", proto.SyncPath, []byte("this is not JSON"),
		map[string]string{proto.RigIDHeader: rg.id, "Authorization": "Bearer " + rg.key})
	if r.code != 429 {
		t.Errorf("a too-early call with an unreadable body = %d, want 429 (the body should not even be looked at)", r.code)
	}
}

func TestAtMostFiveCommandsAreHandedOverPerCheckIn(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	for i := 0; i < 8; i++ {
		e.api("POST", "/api/rigs/"+rg.id+"/stop", nil)
	}
	first, _ := e.sync(rg, proto.SyncRequest{})
	second, _ := e.sync(rg, proto.SyncRequest{})
	if len(first.Commands) != maxPerSync || len(second.Commands) != 3 {
		t.Errorf("handed over %d then %d commands, want %d then 3", len(first.Commands), len(second.Commands), maxPerSync)
	}
	seen := map[string]bool{}
	for _, c := range append(first.Commands, second.Commands...) {
		if seen[c.ID] {
			t.Errorf("command %s was handed over twice", c.ID)
		}
		seen[c.ID] = true
	}
}

func TestRigsAreListedWaitingFirstInTheOrderTheyArrived(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	zeta := e.joinedRig("zeta")
	alpha := e.joinedRig("alpha")
	e.accept(zeta)
	e.accept(alpha)
	e.clock.Advance(time.Minute)
	first := e.joinedRig("zz-arrived-first")
	e.clock.Advance(time.Minute)
	second := e.joinedRig("aa-arrived-second")
	var got []string
	for _, r := range e.state().Rigs {
		got = append(got, r.ID)
	}
	want := []string{first.id, second.id, alpha.id, zeta.id}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want waiting rigs in arrival order, then accepted rigs by name: %v", got, want)
	}
}

// A miner the agent only configures (it never starts it) is not "down" just
// because no process of it is running.
func TestRigWithAConfigOnlyMinerIsNotAProblem(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	rg := e.joinedRig("garage")
	e.accept(rg)
	e.sync(rg, proto.SyncRequest{Status: proto.Status{GPUs: []proto.GPU{{TempC: 50}}}})
	setPlan := func(miner string) {
		e.st.update(func(s *state) error {
			s.rig(rg.id).Plan = &planSummary{Miner: miner, Algo: "a", PoolURL: "p", Worker: "w", WalletPrimary: "x"}
			return nil
		})
	}
	setPlan("qli") // runs from its own config file
	v := e.rigView(rg.id)
	if !v.PlanManaged || e.state().Attention != 0 {
		t.Errorf("config-only plan: managed=%v attention=%d, want true/0", v.PlanManaged, e.state().Attention)
	}
	if h := e.state().Headline; !strings.Contains(h, "start yourself") || strings.Contains(h, "no mining plan yet") {
		t.Errorf("headline for a rig with a plan it runs itself: %q", h)
	}
	setPlan("onezero") // started by the agent: idle means something is wrong
	if v := e.rigView(rg.id); v.PlanManaged || e.state().Attention != 1 {
		t.Errorf("a started-by-the-agent plan with no miner running: managed=%v attention=%d, want false/1", v.PlanManaged, e.state().Attention)
	}
}

func TestCommandLineSaysWhenItCannotReadTheHubData(t *testing.T) {
	file := filepath.Join(t.TempDir(), "afile")
	os.WriteFile(file, []byte("x"), 0o600)
	t.Setenv("FLEET_HUB_DATA", file) // hub.json "inside" a file: not "missing", just unreadable
	err := run([]string{"reset-password"}, io.Discard)
	if err == nil || strings.Contains(err.Error(), "no hub data") || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("an unreadable folder was reported as a missing hub: %v", err)
	}
}
