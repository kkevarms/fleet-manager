package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/proto"
)

// fakeHub is a hub's agent-facing side: it records what rigs send and answers
// with whatever the test queued. It serves TLS with a throwaway certificate, so
// the agent's certificate pinning is exercised for real.
type fakeHub struct {
	t  *testing.T
	ts *httptest.Server
	fp string

	mu        sync.Mutex
	enrolled  []proto.EnrollRequest
	syncs     []proto.SyncRequest
	syncCalls int
	auth      []string
	commands  []proto.Command // handed out on the next sync
	state     string
	status    int    // when not 0, every sync answers this
	errBody   string // the body of that answer (default {"error":"nope"})
	enrollOK  bool
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	f := &fakeHub{t: t, state: proto.StateAccepted, enrollOK: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+proto.EnrollPath, func(w http.ResponseWriter, r *http.Request) {
		var req proto.EnrollRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.enrollOK || req.Token != "join-token-join-token" {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"that join code is not valid"}`))
			return
		}
		f.enrolled = append(f.enrolled, req)
		json.NewEncoder(w).Encode(proto.EnrollResponse{RigID: "r_test", RigKey: strings.Repeat("k", 43), PollSeconds: 5})
	})
	mux.HandleFunc("POST "+proto.SyncPath, func(w http.ResponseWriter, r *http.Request) {
		var req proto.SyncRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.syncCalls++
		f.auth = append(f.auth, r.Header.Get(proto.RigIDHeader)+"|"+r.Header.Get("Authorization"))
		if f.status != 0 {
			w.WriteHeader(f.status)
			body := f.errBody
			if body == "" {
				body = `{"error":"nope"}`
			}
			w.Write([]byte(body))
			return
		}
		f.syncs = append(f.syncs, req)
		out := proto.SyncResponse{State: f.state, Commands: f.commands, PollSeconds: 5}
		f.commands = nil
		json.NewEncoder(w).Encode(out)
	})
	// every fake hub gets a certificate of its own (httptest's built-in one is
	// shared by all servers, which would make an impostor look genuine)
	f.ts = httptest.NewUnstartedServer(mux)
	f.ts.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
	f.ts.StartTLS()
	t.Cleanup(f.ts.Close)
	f.fp = proto.Fingerprint(f.ts.Certificate().Raw)
	return f
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "fake hub"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// aliveMiners are the miners this test's agent is running. (The miner table is
// process-wide, so other tests' finished miners are still listed.)
func aliveMiners() []runningMiner {
	var out []runningMiner
	for _, m := range listRunningMiners() {
		if m.Alive {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeHub) joinCode() string {
	return proto.JoinCode{V: 1, Hub: f.ts.URL, FP: f.fp, Token: "join-token-join-token"}.Encode()
}

func (f *fakeHub) queue(cmds ...proto.Command) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmds...)
}

func (f *fakeHub) lastSync() proto.SyncRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.syncs) == 0 {
		f.t.Fatal("the hub has not been called yet")
	}
	return f.syncs[len(f.syncs)-1]
}

// pairedLink returns a link for an agent that has joined fh.
func pairedLink(t *testing.T, fh *fakeHub) (*hubLink, *testEnv) {
	t.Helper()
	fakeSMI(t)
	e := newTestEnv(t)
	t.Setenv("FLEET_AGENT_DATA", e.layout.Root)
	if err := joinCmd([]string{fh.joinCode()}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	return newHubLink(e.srv), e
}

func TestPinnedClientTrustsOnlyTheOneCertificate(t *testing.T) {
	fh := newFakeHub(t)
	good := pinnedClient(fh.fp, 5*time.Second)
	resp, err := good.Post(fh.ts.URL+proto.EnrollPath, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("the right certificate was refused: %v", err)
	}
	resp.Body.Close()

	wrong := pinnedClient(strings.Repeat("0", 64), 5*time.Second)
	if _, err := wrong.Post(fh.ts.URL+proto.EnrollPath, "application/json", strings.NewReader(`{}`)); err == nil || !strings.Contains(err.Error(), errPinMismatch.Error()) {
		t.Errorf("a different certificate was trusted: %v", err)
	}
}

func TestPinnedClientNeverFollowsRedirects(t *testing.T) {
	var elsewhereHits int
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhereHits++ }))
	defer elsewhere.Close()
	redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	c := pinnedClient(proto.Fingerprint(redirector.Certificate().Raw), 5*time.Second)
	err := call(context.Background(), c, redirector.URL, "/x", map[string]string{"Authorization": "Bearer secret"}, map[string]int{}, nil)
	if err == nil || elsewhereHits != 0 {
		t.Errorf("redirect followed: err=%v hits=%d", err, elsewhereHits)
	}
}

func TestJoinSavesAPrivatePairing(t *testing.T) {
	fh := newFakeHub(t)
	root := privateTempDir(t)
	t.Setenv("FLEET_AGENT_DATA", root)
	var out bytes.Buffer
	if err := joinCmd([]string{fh.joinCode()}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Accept") {
		t.Errorf("the next step is not explained: %q", out.String())
	}
	path := filepath.Join(root, "hub.json")
	if fi, err := os.Stat(path); err != nil || (runtimeHasUnixModes() && fi.Mode().Perm() != 0o600) {
		t.Errorf("hub.json: %v %v", fi, err)
	}
	cfg, err := loadHubConfig(path)
	if err != nil || cfg.RigID != "r_test" || cfg.Hub != fh.ts.URL || cfg.Fingerprint != fh.fp {
		t.Errorf("saved pairing = %+v, %v", cfg, err)
	}
	if strings.Contains(readAll(t, path), "join-token") {
		t.Error("the join token was saved; it is single-purpose and must not outlive the join")
	}
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if len(fh.enrolled) != 1 || fh.enrolled[0].Host.AgentVersion != Version || fh.enrolled[0].Host.OS == "" {
		t.Errorf("hub saw %+v", fh.enrolled)
	}
}

func TestJoinFailuresSaveNothingAndExplain(t *testing.T) {
	fh := newFakeHub(t)
	root := privateTempDir(t)
	t.Setenv("FLEET_AGENT_DATA", root)
	hubJSON := filepath.Join(root, "hub.json")

	wrongPin := proto.JoinCode{V: 1, Hub: fh.ts.URL, FP: strings.Repeat("1", 64), Token: "join-token-join-token"}.Encode()
	if err := joinCmd([]string{wrongPin}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not the one in your join code") {
		t.Errorf("wrong fingerprint: %v", err)
	}
	badToken := proto.JoinCode{V: 1, Hub: fh.ts.URL, FP: fh.fp, Token: "some-other-token-xx"}.Encode()
	if err := joinCmd([]string{badToken}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Errorf("bad token: %v", err)
	}
	down := proto.JoinCode{V: 1, Hub: "https://127.0.0.1:1", FP: fh.fp, Token: "join-token-join-token"}.Encode()
	if err := joinCmd([]string{down}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "cannot reach the hub") {
		t.Errorf("hub down: %v", err)
	}
	for _, args := range [][]string{nil, {"a", "b"}, {"garbage"}, {"FM1.!!!"}} {
		if err := joinCmd(args, &bytes.Buffer{}); err == nil {
			t.Errorf("joinCmd(%v) accepted", args)
		}
	}
	if _, err := os.Stat(hubJSON); !os.IsNotExist(err) {
		t.Error("a failed join left a pairing behind")
	}
	fh.mu.Lock()
	if len(fh.enrolled) != 0 {
		t.Error("the hub registered a rig for a failed join")
	}
	fh.mu.Unlock()
}

func TestLeaveForgetsTheHub(t *testing.T) {
	fh := newFakeHub(t)
	_, e := pairedLink(t, fh)
	if err := leaveCmd(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.layout.HubFile); !os.IsNotExist(err) {
		t.Error("hub.json still there")
	}
	if err := leaveCmd(&bytes.Buffer{}); err == nil {
		t.Error("leaving twice should say it is not paired")
	}
}

func TestSavedPairingIsChecked(t *testing.T) {
	root := privateTempDir(t)
	path := filepath.Join(root, "hub.json")
	good := hubConfig{Hub: "https://192.168.1.2:9500", Fingerprint: strings.Repeat("a", 64), RigID: "r_1", RigKey: strings.Repeat("k", 43)}
	for name, c := range map[string]hubConfig{
		"plain http":     {Hub: "http://192.168.1.2:9500", Fingerprint: good.Fingerprint, RigID: "r", RigKey: good.RigKey},
		"credentials":    {Hub: "https://u:p@192.168.1.2", Fingerprint: good.Fingerprint, RigID: "r", RigKey: good.RigKey},
		"short key":      {Hub: good.Hub, Fingerprint: good.Fingerprint, RigID: "r", RigKey: "k"},
		"no fingerprint": {Hub: good.Hub, RigID: "r", RigKey: good.RigKey},
	} {
		saveHubConfig(path, c)
		if _, err := loadHubConfig(path); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	saveHubConfig(path, good)
	if _, err := loadHubConfig(path); err != nil {
		t.Errorf("good pairing refused: %v", err)
	}
	if runtimeHasUnixModes() {
		os.Chmod(path, 0o644)
		if _, err := loadHubConfig(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("a world-readable pairing file was used: %v", err)
		}
	}
}

func TestSyncReportsStatusAndRunsACommand(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	runSMI = func(args ...string) ([]byte, error) {
		return []byte("0, RTX 4090, 61, 281.5, 300.00, 2610, 10501, 99\n"), nil
	}
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })

	if wait := l.step(context.Background()); wait != 5*time.Second {
		t.Errorf("poll interval = %v", wait)
	}
	first := fh.lastSync()
	if len(first.Status.GPUs) != 1 || first.Status.GPUs[0].Name != "RTX 4090" || first.Host.Hostname == "" {
		t.Errorf("status = %+v", first)
	}
	fh.mu.Lock()
	if fh.auth[0] != "r_test|Bearer "+strings.Repeat("k", 43) {
		t.Errorf("credentials sent: %q", fh.auth[0])
	}
	fh.mu.Unlock()

	fh.queue(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &proto.Plan{
		Miner: "onezero", Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: "rig1", Wallet: proto.Wallet{Primary: "abc123"}}})
	if wait := l.step(context.Background()); wait > 2*time.Second {
		t.Errorf("after running a command the rig should report quickly, waited %v", wait)
	}
	if miners := aliveMiners(); len(miners) != 1 {
		t.Fatalf("the plan did not start the miner: %+v", miners)
	}
	l.step(context.Background())
	got := fh.lastSync()
	if len(got.Results) != 1 || got.Results[0].ID != "c1" || !got.Results[0].OK {
		t.Fatalf("results = %+v", got.Results)
	}
	var reported bool
	for _, m := range got.Status.Miners {
		reported = reported || (m.Miner == "onezero" && m.Alive)
	}
	if !reported {
		t.Errorf("status miners = %+v", got.Status.Miners)
	}
	// once the hub has the result the rig stops repeating it
	l.step(context.Background())
	if r := fh.lastSync().Results; len(r) != 0 {
		t.Errorf("a result was sent twice: %+v", r)
	}
}

func TestACommandDeliveredTwiceRunsOnce(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	cmd := proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &proto.Plan{
		Miner: "onezero", Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: "rig1", Wallet: proto.Wallet{Primary: "abc123"}}}
	fh.queue(cmd)
	l.step(context.Background())
	started := aliveMiners()
	if len(started) != 1 {
		t.Fatalf("miner not started: %+v", started)
	}
	fh.queue(cmd) // the hub did not hear back and sends it again
	l.step(context.Background())
	if now := aliveMiners(); len(now) != 1 || now[0].Pid != started[0].Pid {
		t.Errorf("the plan ran again (the miner was restarted): %+v -> %+v", started, now)
	}
	l.step(context.Background())
	if res := fh.lastSync().Results; len(res) != 1 || res[0].ID != "c1" || !res[0].OK {
		t.Errorf("the repeated command should be answered again from memory, got %+v", res)
	}
}

func TestAPlanThatCannotStartLeavesTheRunningMinerAlone(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	good := proto.Plan{Miner: "onezero", Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: "rig1", Wallet: proto.Wallet{Primary: "abc123"}}
	if _, err := l.applyPlan(&good); err != nil {
		t.Fatal(err)
	}
	pid := aliveMiners()[0].Pid

	notInstalled := proto.Plan{Miner: "wildrig-multi", Algo: "a", PoolURL: "stratum+tcp://p:1", Worker: "w", Wallet: proto.Wallet{Primary: "x", Secondary: "y"}}
	invalid := good
	invalid.PoolURL = "stratum+tcp://x\n--evil"
	for name, p := range map[string]*proto.Plan{"binary not installed": &notInstalled, "invalid input": &invalid, "unknown miner": {Miner: "nope"}, "no plan": nil} {
		if _, err := l.applyPlan(p); err == nil {
			t.Errorf("%s: no error", name)
		}
		if miners := aliveMiners(); len(miners) != 1 || miners[0].Pid != pid {
			t.Errorf("%s: the running miner was disturbed: %+v", name, miners)
		}
	}

	// a good new plan replaces the old miner
	changed := good
	changed.Worker = "rig2"
	if _, err := l.applyPlan(&changed); err != nil {
		t.Fatal(err)
	}
	miners := aliveMiners()
	if len(miners) != 1 || miners[0].Pid == pid {
		t.Errorf("the miner was not restarted: %+v", miners)
	}
	if !strings.Contains(strings.Join(miners[0].Args, " "), "rig2") {
		t.Errorf("new plan not in effect: %v", miners[0].Args)
	}
}

func TestStopAndPowerLimitCommands(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })

	if res := l.execute(proto.Command{ID: "s0", Type: proto.CmdStopMiners}); !res.OK || !strings.Contains(res.Detail, "no miner of its own") {
		t.Errorf("stop with nothing running: %+v", res)
	}
	l.applyPlan(&proto.Plan{Miner: "onezero", Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: "w", Wallet: proto.Wallet{Primary: "abc123"}})
	if res := l.execute(proto.Command{ID: "s1", Type: proto.CmdStopMiners}); !res.OK || !strings.Contains(res.Detail, "stopped 1") {
		t.Errorf("stop: %+v", res)
	}
	if left := aliveMiners(); len(left) != 0 {
		t.Errorf("still running: %+v", left)
	}
	if res := l.execute(proto.Command{ID: "p1", Type: proto.CmdSetPowerLimit, GPUIndex: 0, Watts: 250}); !res.OK {
		t.Errorf("power limit: %+v", res)
	}
	if res := l.execute(proto.Command{ID: "p2", Type: proto.CmdSetPowerLimit, GPUIndex: 0, Watts: 9000}); res.OK || !strings.Contains(res.Detail, "outside") {
		t.Errorf("an out-of-range power limit was applied: %+v", res)
	}
	if res := l.execute(proto.Command{ID: "x1", Type: "format_disk"}); res.OK || !strings.Contains(res.Detail, "does not know") {
		t.Errorf("an unknown command was accepted: %+v", res)
	}
}

func TestFailedCommandsNeverEchoSecrets(t *testing.T) {
	fh := newFakeHub(t)
	l, _ := pairedLink(t, fh)
	// qli has no appsettings.json yet, so the plan fails; the pool token must not come back in the message
	res := l.execute(proto.Command{ID: "q1", Type: proto.CmdApplyPlan, Plan: &proto.Plan{
		Miner: "qli", Algo: "qubic", PoolURL: "stratum+tcp://p:1", Worker: "w",
		Wallet: proto.Wallet{Primary: "ABC", AccessToken: "SECRET-TOKEN-VALUE-1234567890"}}})
	if res.OK || strings.Contains(res.Detail, "SECRET-TOKEN") {
		t.Errorf("result = %+v", res)
	}
}

func TestPairingRejectedByTheHubStopsTheLinkUntilARejoin(t *testing.T) {
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	if wait := l.step(context.Background()); wait != 5*time.Second {
		t.Fatalf("first step waited %v", wait)
	}
	fh.mu.Lock()
	fh.status = http.StatusUnauthorized
	before := fh.syncCalls
	fh.mu.Unlock()
	l.step(context.Background())
	for i := 0; i < 3; i++ {
		l.step(context.Background()) // must not keep hammering the hub
	}
	fh.mu.Lock()
	if fh.syncCalls != before+1 {
		t.Errorf("the rig kept calling after a 401: %d calls", fh.syncCalls-before)
	}
	fh.status = 0
	fh.mu.Unlock()

	// a new join (new key) wakes it up again
	cfg, _ := loadHubConfig(e.layout.HubFile)
	cfg.RigKey = strings.Repeat("n", 43)
	saveHubConfig(e.layout.HubFile, cfg)
	l.step(context.Background())
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.syncCalls != before+2 || !strings.Contains(fh.auth[len(fh.auth)-1], strings.Repeat("n", 43)) {
		t.Errorf("link did not resume with the new pairing: %d %v", fh.syncCalls-before, fh.auth)
	}
}

func TestHubTroubleMeansBackoffNotAHammer(t *testing.T) {
	fh := newFakeHub(t)
	l, _ := pairedLink(t, fh)
	fh.mu.Lock()
	fh.status = http.StatusInternalServerError
	fh.mu.Unlock()
	var waits []time.Duration
	for i := 0; i < 6; i++ {
		waits = append(waits, l.step(context.Background()))
	}
	for i := 1; i < len(waits); i++ {
		if waits[i] < waits[i-1] {
			t.Errorf("backoff went down: %v", waits)
		}
	}
	if waits[len(waits)-1] != maxBackoff || waits[0] < defaultPoll {
		t.Errorf("backoff = %v", waits)
	}
	fh.mu.Lock()
	fh.status = 0
	fh.mu.Unlock()
	if w := l.step(context.Background()); w != 5*time.Second {
		t.Errorf("after recovery waited %v", w)
	}
}

func TestPairingWithAnImpostorHubSendsNothing(t *testing.T) {
	real := newFakeHub(t)
	l, e := pairedLink(t, real)
	impostor := newFakeHub(t)
	cfg, _ := loadHubConfig(e.layout.HubFile)
	cfg.Hub = impostor.ts.URL // same pinned fingerprint, different machine (e.g. DNS or ARP trickery)
	saveHubConfig(e.layout.HubFile, cfg)
	l.step(context.Background())
	impostor.mu.Lock()
	defer impostor.mu.Unlock()
	if impostor.syncCalls != 0 || len(impostor.auth) != 0 {
		t.Errorf("the rig key was sent to a hub with the wrong certificate: %v", impostor.auth)
	}
}

func TestNotPairedMeansNoTraffic(t *testing.T) {
	fakeSMI(t)
	e := newTestEnv(t)
	l := newHubLink(e.srv)
	if wait := l.step(context.Background()); wait != defaultPoll {
		t.Errorf("wait = %v", wait)
	}
}

func TestPollIntervalFromTheHubIsClamped(t *testing.T) {
	for in, want := range map[int]time.Duration{0: defaultPoll, 1: minPoll, 5: 5 * time.Second, 600: maxPoll, -5: minPoll} {
		if got := clampPoll(in); got != want {
			t.Errorf("clampPoll(%d) = %v, want %v", in, got, want)
		}
	}
}

func readAll(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
