package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/proto"
)

// Tests do not wait seconds for a rig to "boot".
func init() {
	resumeDelays = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
	resumeWatch = 250 * time.Millisecond
}

func onezeroSheet() map[string]any {
	return map[string]any{
		"miner": "onezero", "algo": "pearl", "pool_url": "stratum+tcp://pool.example.com:3333",
		"worker": "rig1", "wallet": map[string]string{"primary": "abc123", "access_token": "pool-secret-token"},
	}
}

// restarted is the same rig after the agent went away and came back: the
// miner it started is gone (a service takes its miners down with it), and the
// new agent has only what is on disk.
func (e *testEnv) restarted() *testEnv {
	e.t.Helper()
	if _, err := stopAllMiners(3 * time.Second); err != nil {
		e.t.Fatal(err)
	}
	srv, err := newServer(e.layout)
	if err != nil {
		e.t.Fatal(err)
	}
	ts := httptest.NewServer(srv.handler())
	e.t.Cleanup(ts.Close)
	return &testEnv{t: e.t, srv: srv, ts: ts, layout: e.layout, token: e.token}
}

func waitUntil(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func planNames(t *testing.T, e *testEnv) string {
	t.Helper()
	names, err := e.srv.plan.Planned()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(names, ",")
}

func TestAMinerStartedFromTheDashboardComesBackAfterARestart(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	if code, body := e.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	first := aliveMiners()
	if len(first) != 1 {
		t.Fatalf("not started: %+v", first)
	}
	if planNames(t, e) != "onezero" {
		t.Fatalf("the plan was not saved: %q", planNames(t, e))
	}

	e2 := e.restarted()
	if len(aliveMiners()) != 0 {
		t.Fatal("the miner should have gone down with the agent")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e2.srv.resumePlanned(ctx)
	waitUntil(t, "the miner to come back", 5*time.Second, func() bool { return len(aliveMiners()) == 1 })
	again := aliveMiners()[0]
	if again.Pid == first[0].Pid {
		t.Error("the same process cannot have survived")
	}
	// it was started with the same settings, not something re-invented
	if strings.Join(again.Args, " ") != strings.Join(first[0].Args, " ") {
		t.Errorf("arguments changed across the restart:\n before %v\n after  %v", first[0].Args, again.Args)
	}
	if planNames(t, e2) != "onezero" {
		t.Error("a resumed miner must stay in the plan for the next restart")
	}
}

func TestStopMeansItDoesNotComeBack(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	if code, body := e.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	if code, body := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	if planNames(t, e) != "" {
		t.Errorf("a stopped miner is still in the plan: %q", planNames(t, e))
	}
	if _, err := os.Stat(e.layout.PlanFile); !os.IsNotExist(err) {
		t.Errorf("an empty plan left its file behind: %v", err)
	}
	e2 := e.restarted()
	e2.srv.resumePlanned(context.Background())
	time.Sleep(300 * time.Millisecond)
	if left := aliveMiners(); len(left) != 0 {
		t.Errorf("a stopped miner came back: %+v", left)
	}
}

// A miner that died on its own is still in the plan; pressing Stop on it must
// still cancel it, even though there is nothing to kill.
func TestStopCancelsAMinerThatAlreadyDied(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.authed("POST", "/flightsheet/apply", onezeroSheet())
	stopAllMiners(3 * time.Second) // it dies without anyone pressing Stop
	if planNames(t, e) != "onezero" {
		t.Fatal("a miner that merely died should still be planned")
	}
	code, body := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"})
	if code != http.StatusOK || !strings.Contains(string(body), "will not be started again after a restart") {
		t.Errorf("stopping a dead miner that is planned: %d %s, want 200 saying it will not start again", code, body)
	}
	if planNames(t, e) != "" {
		t.Error("Stop did not cancel the plan of a miner that was not running")
	}
	// with nothing planned and nothing running there is still nothing to stop
	if code, _ := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}); code != http.StatusConflict {
		t.Errorf("stopping a miner that is neither running nor planned: %d, want 409", code)
	}
}

func TestHubPlansReplaceAndStopsClearTheSavedPlan(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.fakeMiner("wildrig-multi", "wildrig-multi", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })

	if res := l.execute(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan}); !res.OK {
		t.Fatalf("apply: %+v", res)
	}
	if planNames(t, e) != "onezero" {
		t.Fatalf("plan = %q", planNames(t, e))
	}
	// the hub's plan is the rig's one job: it replaces the old one
	wild := proto.Plan{Miner: "wildrig-multi", Algo: "pearlhash", PoolURL: "pool.pearlhash.xyz:9000", Worker: "rig1", Wallet: proto.Wallet{Primary: pearlAddr}}
	if res := l.execute(proto.Command{ID: "c2", Type: proto.CmdApplyPlan, Plan: &wild}); !res.OK {
		t.Fatalf("apply wildrig: %+v", res)
	}
	if planNames(t, e) != "wildrig-multi" {
		t.Errorf("after a new plan the saved plan is %q, want only wildrig-multi", planNames(t, e))
	}
	// what was saved is what the hub sent, secrets included (they are needed to start again)
	if got, _, _ := e.srv.plan.Get("wildrig-multi"); got.Wallet.Primary != pearlAddr || got.Worker != "rig1" {
		t.Errorf("saved request = %+v", got)
	}
	if res := l.execute(proto.Command{ID: "c3", Type: proto.CmdStopMiners}); !res.OK {
		t.Fatalf("stop: %+v", res)
	}
	if planNames(t, e) != "" {
		t.Errorf("after Stop the saved plan is %q, want nothing", planNames(t, e))
	}
}

func TestStopFromTheHubCancelsEvenWhenNothingIsRunning(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	l.execute(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan})
	stopAllMiners(3 * time.Second) // died, e.g. a GPU error
	res := l.execute(proto.Command{ID: "c2", Type: proto.CmdStopMiners})
	if !res.OK {
		t.Fatalf("stop: %+v", res)
	}
	if planNames(t, e) != "" {
		t.Error("the Stop did not cancel the plan of a miner that had died")
	}
}

func TestAPlanThatDoesNotWorkIsNotSavedAndDoesNotEraseTheOldOne(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	if res := l.execute(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan}); !res.OK {
		t.Fatal(res)
	}
	// cannot be prepared (not installed): the rig keeps mining and keeps its plan
	notInstalled := proto.Plan{Miner: "wildrig-multi", Algo: "pearlhash", PoolURL: "pool.pearlhash.xyz:9000", Worker: "w", Wallet: proto.Wallet{Primary: pearlAddr}}
	if res := l.execute(proto.Command{ID: "c2", Type: proto.CmdApplyPlan, Plan: &notInstalled}); res.OK {
		t.Fatal("an uninstalled miner was started")
	}
	if planNames(t, e) != "onezero" || len(aliveMiners()) != 1 {
		t.Errorf("a refused plan changed things: plan %q, running %d", planNames(t, e), len(aliveMiners()))
	}
	// starts and dies at once: not saved (it would be tried again at every start)
	e.fakeMiner("wildrig-multi", "wildrig-multi", "echo bad pool >&2; exit 3")
	if res := l.execute(proto.Command{ID: "c3", Type: proto.CmdApplyPlan, Plan: &notInstalled}); res.OK {
		t.Fatal("a miner that died at once counted as started")
	}
	if strings.Contains(planNames(t, e), "wildrig-multi") {
		t.Errorf("a plan that never ran was saved: %q", planNames(t, e))
	}
}

func TestAConfigOnlyMinerIsNeverSavedForResuming(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	// the agent only edits this miner's config; it never starts it
	cfg := filepath.Join(e.layout.MinersDir, "qli", "appsettings.json")
	if err := os.WriteFile(cfg, []byte(`{"ClientSettings":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.applyPlan(&proto.Plan{Miner: "qli", Algo: "qubic", PoolURL: "wss://wps.qubic.li/ws", Worker: "rig1",
		Wallet: proto.Wallet{Primary: qubicAddr, AccessToken: "tok" + strings.Repeat("a", 20)}}); err != nil {
		t.Fatal(err)
	}
	if planNames(t, e) != "" {
		t.Errorf("a config-only miner was saved for resuming: %q", planNames(t, e))
	}
	if _, err := os.Stat(e.layout.PlanFile); !os.IsNotExist(err) {
		t.Errorf("a plan file exists although nothing was started: %v", err)
	}
}

func TestAFailedSaveDoesNotUndoTheStartButSaysSo(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.srv.plan.path = filepath.Join(e.layout.Root, "no-such-folder", "plan.json")
	code, body := e.authed("POST", "/flightsheet/apply", onezeroSheet())
	if code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	if len(aliveMiners()) != 1 {
		t.Error("the miner should be running although the plan could not be saved")
	}
	var out map[string]any
	json.Unmarshal(body, &out)
	warn, _ := out["resume_warning"].(string)
	if !strings.Contains(warn, "will not start again by itself") {
		t.Errorf("the caller was not told the plan was not saved: %s", body)
	}
	if strings.Contains(string(body), "pool-secret-token") {
		t.Error("the answer echoed the pool token")
	}
}

// A stop (or a new plan) that arrives while the agent is waiting to resume
// must win: the miner must not start afterwards.
func TestAStopDuringTheWaitIsNotOverridden(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.authed("POST", "/flightsheet/apply", onezeroSheet())
	e2 := e.restarted()

	old := resumeDelays
	resumeDelays = []time.Duration{400 * time.Millisecond}
	t.Cleanup(func() { resumeDelays = old })
	e2.srv.resumePlanned(context.Background())
	time.Sleep(50 * time.Millisecond)
	if code, body := e2.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}); code != http.StatusOK {
		t.Fatalf("stop before the resume: %d %s", code, body) // not running yet: it cancels the plan
	}
	time.Sleep(700 * time.Millisecond)
	if left := aliveMiners(); len(left) != 0 {
		t.Errorf("the miner was started after it was stopped: %+v", left)
	}
}

func TestResumeLeavesAMinerAlreadyStartedAlone(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.authed("POST", "/flightsheet/apply", onezeroSheet())
	pid := aliveMiners()[0].Pid
	out, err := e.srv.resumeOnce("onezero")
	if out != resumeFinished || err != nil {
		t.Fatalf("resume of a running miner: %v %v", out, err)
	}
	if now := aliveMiners(); len(now) != 1 || now[0].Pid != pid {
		t.Errorf("a running miner was restarted: %+v", now)
	}
}

func TestResumeKeepsTryingUntilTheMinerCanRun(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	old := resumeDelays
	resumeDelays = []time.Duration{30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond}
	t.Cleanup(func() { resumeDelays = old })
	e.srv.resumePlanned(context.Background())
	time.Sleep(100 * time.Millisecond)
	if len(aliveMiners()) != 0 {
		t.Fatal("started a miner that is not installed")
	}
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30") // the drive shows up late
	waitUntil(t, "a retry to find the miner", 5*time.Second, func() bool { return len(aliveMiners()) == 1 })
}

func TestResumeGivesUpOnAPlanThatNoLongerPasses(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	bad := requestFromSheet(t, onezeroSheet())
	bad.PoolURL = "stratum+tcp://x\n--evil"
	e.srv.plan.Remember(bad)
	// a plan for a miner this agent does not know (an agent that was downgraded)
	e.srv.plan.Remember(FlightSheetRequest{Miner: "from-the-future", Algo: "a", PoolURL: "p:1", Worker: "w", Wallet: WalletInput{Primary: "x"}})
	for _, name := range []string{"onezero", "from-the-future"} {
		out, err := e.srv.resumeOnce(name)
		if out != resumeFinal || err == nil {
			t.Errorf("%s: outcome=%v err=%v; a plan that cannot pass is final", name, out, err)
		}
	}
	if len(aliveMiners()) != 0 {
		t.Error("an invalid plan started something")
	}
	if planNames(t, e) != "from-the-future,onezero" {
		t.Errorf("an unusable plan should be left for the owner to see, not erased: %q", planNames(t, e))
	}
}

func TestAResumedMinerThatDiesWhileBeingWatchedIsTriedAgain(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	// a driver that is not ready: the miner runs for a moment and gives up
	e.fakeMiner("onezero", "onezerominer", "sleep 0.1; echo driver not ready >&2; exit 3")
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	out, err := e.srv.resumeOnce("onezero")
	if out != resumeStarted || err != nil {
		t.Fatalf("first try: %v %v", out, err)
	}
	stayed, werr := e.srv.watchResumed(context.Background(), "onezero")
	if stayed || werr == nil || !strings.Contains(werr.Error(), "stopped") {
		t.Errorf("a miner that died inside the watch counted as resumed: %v %v", stayed, werr)
	}
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30") // the driver is there on the next try
	if out, err = e.srv.resumeOnce("onezero"); out != resumeStarted || err != nil {
		t.Fatalf("second try: %v %v", out, err)
	}
	if stayed, werr = e.srv.watchResumed(context.Background(), "onezero"); !stayed || werr != nil {
		t.Errorf("a miner that stayed up: %v %v", stayed, werr)
	}
}

// The whole loop: a miner that dies a moment after it starts is started again
// by the schedule, without anyone looking.
func TestResumeRetriesAMinerThatKeepsDyingUntilItStaysUp(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	flag := filepath.Join(e.layout.Root, "second-run")
	// the first run dies after a moment; the second finds the flag file and stays up
	e.fakeMiner("onezero", "onezerominer", "if [ -e '"+flag+"' ]; then exec sleep 30; fi; touch '"+flag+"'; sleep 0.05; exit 3")
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	e.srv.resumePlanned(context.Background())
	waitUntil(t, "the second start to stay up", 8*time.Second, func() bool {
		_, err := os.Stat(flag)
		return err == nil && len(aliveMiners()) == 1 && aliveMiners()[0].Alive
	})
	time.Sleep(400 * time.Millisecond)
	if len(aliveMiners()) != 1 {
		t.Errorf("the miner did not stay up: %+v", aliveMiners())
	}
}

func TestAnUnreadablePlanFileDoesNotStopTheAgentFromStarting(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	os.WriteFile(e.layout.PlanFile, []byte("not a plan"), 0o600)
	e.srv.resumePlanned(context.Background())
	time.Sleep(150 * time.Millisecond)
	if len(aliveMiners()) != 0 {
		t.Error("something was started from a plan file that cannot be read")
	}
	// and the next apply works normally
	if code, body := e.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	if planNames(t, e) != "onezero" {
		t.Error("the new plan was not saved over the unreadable one")
	}
}

func TestCancellingTheAgentStopsTheWaitingToResume(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	old := resumeDelays
	resumeDelays = []time.Duration{300 * time.Millisecond}
	t.Cleanup(func() { resumeDelays = old })
	ctx, cancel := context.WithCancel(context.Background())
	e.srv.resumePlanned(ctx)
	cancel() // the agent is being shut down
	time.Sleep(600 * time.Millisecond)
	if len(aliveMiners()) != 0 {
		t.Error("a miner was started by an agent that was already shutting down")
	}
}

func requestFromSheet(t *testing.T, sheet map[string]any) FlightSheetRequest {
	t.Helper()
	b, _ := json.Marshal(sheet)
	var r FlightSheetRequest
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// A miner left over from an earlier agent (killed, not stopped) or started by
// hand keeps the GPUs busy; a second copy under the same worker name would do
// harm, so resuming leaves it alone.
func TestResumeDoesNotStartASecondCopyOfAMinerRunningOutsideTheAgent(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("looks at /proc")
	}
	e := newTestEnv(t)
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	data, err := os.ReadFile(sleepPath)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(e.layout.MinersDir, "onezero", "onezerominer")
	if err := os.WriteFile(binary, data, 0o755); err != nil {
		t.Fatal(err)
	}
	orphan := exec.Command(binary, "30")
	orphan.Dir = filepath.Dir(binary)
	if err := orphan.Start(); err != nil {
		t.Skipf("cannot run a copy of sleep here: %v", err)
	}
	t.Cleanup(func() { orphan.Process.Kill(); orphan.Wait() })

	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	out, rerr := e.srv.resumeOnce("onezero")
	if out != resumeLater || rerr == nil || !strings.Contains(rerr.Error(), "not under this agent") {
		t.Fatalf("resume next to a running miner: outcome=%v err=%v (tried again later, not given up)", out, rerr)
	}
	if len(aliveMiners()) != 0 {
		t.Error("a second copy was started")
	}
	if pid, found := foreignProcess(binary); !found || pid != orphan.Process.Pid {
		t.Errorf("foreignProcess = %d, %v; want pid %d", pid, found, orphan.Process.Pid)
	}
	orphan.Process.Kill()
	orphan.Wait()
	if _, found := foreignProcess(binary); found {
		t.Error("a process that ended is still found")
	}
}

// The real thing: an agent process takes a plan, is killed the hard way (a
// power cut), and a new agent on the same folder starts the miner again.
func TestARealAgentResumesAfterBeingKilled(t *testing.T) {
	skipOnWindows(t)
	dir := privateTempDir(t)
	a := startAgentIn(t, "127.0.0.1:0", dir)
	token := mustRead(t, filepath.Join(dir, "agent.token"))
	if err := os.MkdirAll(filepath.Join(dir, "miners", "onezero"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho started >> \"$0.runs\"\nexec sleep 30\n"
	bin := filepath.Join(dir, "miners", "onezero", "onezerominer")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// whatever miners the agents start are killed when the test ends, however it ends
	var seen []int
	t.Cleanup(func() {
		for _, pid := range seen {
			killPid(pid)
		}
	})
	running := func(addr string) []runningMiner {
		ms := runningOf(t, addr, token)
		for _, m := range ms {
			seen = append(seen, m.Pid)
		}
		return ms
	}

	if code, body := agentDo(t, a.addr, token, "POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	if m := running(a.addr); len(m) != 1 || !m[0].Alive {
		t.Fatalf("running: %+v", m)
	}
	waitUntil(t, "the miner to be up", 5*time.Second, func() bool {
		b, _ := os.ReadFile(bin + ".runs")
		return strings.Contains(string(b), "started")
	})
	// power cut: the agent and its miner go down, no goodbye
	for _, m := range running(a.addr) {
		killPid(m.Pid)
	}
	a.cmd.Process.Kill()
	<-a.done

	b := startAgentIn(t, "127.0.0.1:0", dir)
	b.waitForLog(t, "resumed ")
	if m := running(b.addr); len(m) != 1 || !m[0].Alive {
		t.Fatalf("the miner did not come back: %+v", m)
	}
	runs := mustRead(t, bin+".runs")
	if strings.Count(runs, "started") != 2 {
		t.Errorf("the miner should have been started twice in all, got:\n%s", runs)
	}

	// Stop from the dashboard, then another restart: it stays down.
	if code, body := agentDo(t, b.addr, token, "POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	b.cmd.Process.Kill()
	<-b.done
	c := startAgentIn(t, "127.0.0.1:0", dir)
	time.Sleep(500 * time.Millisecond)
	if m := running(c.addr); len(m) != 0 {
		t.Errorf("a stopped miner came back: %+v", m)
	}
	if strings.Contains(c.log.String(), "resuming") {
		t.Errorf("the agent tried to resume with nothing planned:\n%s", c.log.String())
	}
	c.stop(t)
}

func killPid(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		p.Kill()
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b)) + "\n"
}

func agentDo(t *testing.T, addr, token, method, path string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, "http://"+addr+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func runningOf(t *testing.T, addr, token string) []runningMiner {
	t.Helper()
	code, body := agentDo(t, addr, token, "GET", "/flightsheet/running", nil)
	if code != http.StatusOK {
		t.Fatalf("running: %d %s", code, body)
	}
	var out []runningMiner
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	var alive []runningMiner
	for _, m := range out {
		if m.Alive {
			alive = append(alive, m)
		}
	}
	return alive
}

// ---- what the review found --------------------------------------------------------

// Applying another miner from the dashboard replaces what was only waiting to
// resume or had stopped, but keeps what is running now.
func TestApplyingAnotherMinerReplacesWhatWasOnlyPlanned(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.fakeMiner("wildrig-multi", "wildrig-multi", "exec sleep 30")
	if code, body := e.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	stopAllMiners(3 * time.Second) // onezero crashes at night; it is still planned
	if planNames(t, e) != "onezero" {
		t.Fatalf("plan = %q", planNames(t, e))
	}
	if code, body := e.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusOK {
		t.Fatalf("apply wildrig: %d %s", code, body)
	}
	if planNames(t, e) != "wildrig-multi" {
		t.Errorf("after switching miners the plan is %q, want only wildrig-multi", planNames(t, e))
	}
	// and after a restart only the one the owner switched to comes back
	e2 := e.restarted()
	e2.srv.resumePlanned(context.Background())
	waitUntil(t, "wildrig to come back", 5*time.Second, func() bool { return len(aliveMiners()) == 1 })
	time.Sleep(400 * time.Millisecond)
	if m := aliveMiners(); len(m) != 1 || m[0].Miner != "wildrig-multi" {
		t.Errorf("after the restart: %+v", m)
	}

	// a miner that is running stays in the plan when another is added
	if code, body := e2.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply onezero: %d %s", code, body)
	}
	if planNames(t, e2) != "onezero,wildrig-multi" {
		t.Errorf("two miners running, plan = %q", planNames(t, e2))
	}
}

// The owner sees an idle rig during the first seconds after a restart and
// applies something else: the waiting resume must not start the old one next to it.
func TestApplyingDuringTheWaitCancelsTheResumeOfAnotherMiner(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.fakeMiner("wildrig-multi", "wildrig-multi", "exec sleep 30")
	e.authed("POST", "/flightsheet/apply", onezeroSheet())
	e2 := e.restarted()
	old := resumeDelays
	resumeDelays = []time.Duration{400 * time.Millisecond}
	t.Cleanup(func() { resumeDelays = old })
	e2.srv.resumePlanned(context.Background())
	time.Sleep(50 * time.Millisecond)
	if code, body := e2.authed("POST", "/flightsheet/apply", wildrigSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	time.Sleep(700 * time.Millisecond)
	if m := aliveMiners(); len(m) != 1 || m[0].Miner != "wildrig-multi" {
		t.Errorf("running after the wait: %+v, want only wildrig-multi", m)
	}
}

func TestAMinerWaitingToResumeIsListedAndStopCancelsIt(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	code, body := e.authed("GET", "/flightsheet/running", nil)
	var rows []runningMiner
	json.Unmarshal(body, &rows)
	if code != http.StatusOK || len(rows) != 1 || rows[0].Miner != "onezero" || !rows[0].Planned || rows[0].Alive {
		t.Fatalf("running list = %d %s", code, body)
	}
	if code, body := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	_, body = e.authed("GET", "/flightsheet/running", nil)
	if strings.TrimSpace(string(body)) != "[]" {
		t.Errorf("a cancelled miner is still listed: %s", body)
	}
}

// A plan that cannot be changed must not be reported as changed.
func TestStopSaysWhenTheSavedPlanCouldNotBeCleared(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	sub := filepath.Join(e.layout.Root, "sub")
	os.Mkdir(sub, 0o700)
	e.srv.plan.path = filepath.Join(sub, "plan.json")
	if code, body := e.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	// the place the plan lives in stops being a folder: reading it now fails
	os.RemoveAll(sub)
	os.WriteFile(sub, []byte("x"), 0o600)
	code, body := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"})
	if code != http.StatusOK || !strings.Contains(string(body), "may start again after a restart") {
		t.Errorf("stop with an unwritable plan: %d %s, want the miner stopped and a warning", code, body)
	}
	waitUntil(t, "the miner to be stopped anyway", 3*time.Second, func() bool { return len(aliveMiners()) == 0 })
}

func TestHubStopSaysWhatItDidToTheSavedPlan(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	l.execute(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan})
	res := l.execute(proto.Command{ID: "c2", Type: proto.CmdStopMiners})
	if !res.OK || !strings.Contains(res.Detail, "stopped 1") || !strings.Contains(res.Detail, "Nothing will start again after a restart") {
		t.Errorf("stop: %+v", res)
	}
	// the save fails: the hub is told, and the miner is stopped all the same
	l.execute(proto.Command{ID: "c3", Type: proto.CmdApplyPlan, Plan: &onezeroPlan})
	sub := filepath.Join(e.layout.Root, "sub")
	os.Mkdir(sub, 0o700)
	e.srv.plan.path = filepath.Join(sub, "plan.json")
	os.RemoveAll(sub)
	os.WriteFile(sub, []byte("x"), 0o600)
	res = l.execute(proto.Command{ID: "c4", Type: proto.CmdStopMiners})
	if !res.OK || !strings.Contains(res.Detail, "Note:") || !strings.Contains(res.Detail, "may start again after a restart") {
		t.Errorf("stop with an unwritable plan: %+v", res)
	}
	if len(aliveMiners()) != 0 {
		t.Error("the miner should have been stopped anyway")
	}
}

func TestHubPlanTellsTheHubWhenItCouldNotBeSaved(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	e.srv.plan.path = filepath.Join(e.layout.Root, "no-such-folder", "plan.json")
	res := l.execute(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan})
	if !res.OK || !strings.Contains(res.Detail, "started") || !strings.Contains(res.Detail, "Note:") || !strings.Contains(res.Detail, "will not start again by itself") {
		t.Errorf("hub plan with an unwritable plan file: %+v", res)
	}
	if strings.Contains(res.Detail, "pool-secret") {
		t.Error("a secret in the detail")
	}
}

// What a profile does not read is not stored.
func TestOnlyWhatTheMinerUsesIsSaved(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	sheet := onezeroSheet() // carries a pool token, which onezero's arguments never use
	sheet["wallet"] = map[string]string{"primary": "abc123", "secondary": "other-wallet", "access_token": "pool-secret-token"}
	if code, body := e.authed("POST", "/flightsheet/apply", sheet); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}
	raw := mustRead(t, e.layout.PlanFile)
	if strings.Contains(raw, "pool-secret-token") || strings.Contains(raw, "other-wallet") {
		t.Errorf("secrets the miner never reads were written to disk:\n%s", raw)
	}
	if !strings.Contains(raw, "abc123") {
		t.Errorf("the wallet is missing:\n%s", raw)
	}
}

// qli's config is edited, not started: nothing is saved, whichever way it comes,
// and a hand-edited plan that names it is not carried out.
func TestAConfigOnlyMinerIsNeverSavedOrResumed(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	cfg := filepath.Join(e.layout.MinersDir, "qli", "appsettings.json")
	if err := os.WriteFile(cfg, []byte(`{"ClientSettings":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sheet := map[string]any{"miner": "qli", "algo": "qubic", "pool_url": "wss://wps.qubic.li/ws", "worker": "rig1",
		"wallet": map[string]string{"primary": qubicAddr, "access_token": "tok" + strings.Repeat("a", 20)}}
	if code, body := e.authed("POST", "/flightsheet/apply", sheet); code != http.StatusOK {
		t.Fatalf("apply qli: %d %s", code, body)
	}
	if planNames(t, e) != "" {
		t.Errorf("a config-only miner was saved from the dashboard: %q", planNames(t, e))
	}
	// an edited plan file that names it
	before := mustRead(t, cfg)
	req := requestFromSheet(t, sheet)
	e.srv.plan.Remember(req)
	out, err := e.srv.resumeOnce("qli")
	if out != resumeFinal || err == nil {
		t.Errorf("resuming a config-only miner: %v %v", out, err)
	}
	if mustRead(t, cfg) != before {
		t.Error("a resume rewrote a miner's config file")
	}
}

func TestADashboardApplyThatIsRefusedIsNotSaved(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	if code, _ := e.authed("POST", "/flightsheet/apply", onezeroSheet()); code != http.StatusConflict {
		t.Fatalf("apply of a miner that is not installed: %d, want 409", code)
	}
	bad := onezeroSheet()
	bad["pool_url"] = "stratum+tcp://x\n--evil"
	if code, _ := e.authed("POST", "/flightsheet/apply", bad); code != http.StatusBadRequest {
		t.Fatalf("invalid apply: %d, want 400", code)
	}
	if planNames(t, e) != "" {
		t.Errorf("a refused apply was saved: %q", planNames(t, e))
	}
}

func TestStoppingOneMinerKeepsTheOthersPlanned(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	e.fakeMiner("wildrig-multi", "wildrig-multi", "exec sleep 30")
	e.authed("POST", "/flightsheet/apply", onezeroSheet())
	e.authed("POST", "/flightsheet/apply", wildrigSheet())
	if planNames(t, e) != "onezero,wildrig-multi" {
		t.Fatalf("plan = %q", planNames(t, e))
	}
	if code, body := e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	if planNames(t, e) != "wildrig-multi" {
		t.Errorf("stopping one miner changed the other's plan: %q", planNames(t, e))
	}
}

// Everything that changes what runs, or what comes back, waits for the lock
// the others hold: that is what keeps a resume from undoing a stop.
func TestEveryMinerOperationWaitsForTheMinerLock(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))

	ops := map[string]func(){
		"dashboard apply": func() { e.authed("POST", "/flightsheet/apply", onezeroSheet()) },
		"dashboard stop":  func() { e.authed("POST", "/flightsheet/stop", map[string]string{"miner": "onezero"}) },
		"hub plan":        func() { l.execute(proto.Command{ID: "lock-1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan}) },
		"hub stop":        func() { l.execute(proto.Command{ID: "lock-2", Type: proto.CmdStopMiners}) },
		"resume":          func() { e.srv.resumeOnce("onezero") },
	}
	e.srv.minerMu.Lock()
	done := map[string]chan struct{}{}
	for name, op := range ops {
		ch := make(chan struct{})
		done[name] = ch
		go func(op func()) { op(); close(ch) }(op)
	}
	time.Sleep(400 * time.Millisecond)
	for name, ch := range done {
		select {
		case <-ch:
			t.Errorf("%s ran while the miner lock was held by someone else", name)
		default:
		}
	}
	e.srv.minerMu.Unlock()
	for name, ch := range done {
		select {
		case <-ch:
		case <-time.After(20 * time.Second):
			t.Errorf("%s never finished after the lock was released", name)
		}
	}
}

// A reader must never see half a plan, whatever the writer is doing.
func TestThePlanFileIsNeverSeenHalfWritten(t *testing.T) {
	p, path := newPlanStoreInDir(t)
	big := func(c string) FlightSheetRequest {
		r := planReq("onezero", strings.Repeat(c, 200))
		r.Wallet.AccessToken = strings.Repeat(c, 60000)
		return r
	}
	if err := p.Remember(big("a")); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	bad := make(chan string, 1)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if data, err := os.ReadFile(path); err == nil && !json.Valid(data) {
				select {
				case bad <- "a reader saw " + strings.TrimSpace(string(data[:min(len(data), 60)])) + "...":
				default:
				}
				return
			}
		}
	}()
	for i := 0; i < 300; i++ {
		c := "a"
		if i%2 == 1 {
			c = "b"
		}
		if err := p.Remember(big(c)); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	select {
	case msg := <-bad:
		t.Error(msg)
	default:
	}
}

func TestTheShippedScheduleGivesTheDriverTimeAndDoesNotGiveUpEarly(t *testing.T) {
	d := defaultResumeDelays()
	if len(d) < 4 || d[0] < 10*time.Second {
		t.Errorf("schedule %v: the first try must wait for the GPU driver (>= 10 s) and there must be several tries", d)
	}
	var total time.Duration
	for i, x := range d {
		total += x
		if i > 0 && x < d[i-1] {
			t.Errorf("the waits should not shrink: %v", d)
		}
	}
	if total < 3*time.Minute || total > 15*time.Minute {
		t.Errorf("the agent tries for %v in all; want a few minutes", total)
	}
	if defaultResumeWatch < 20*time.Second {
		t.Errorf("a miner must stay up for a while to count as resumed: %v", defaultResumeWatch)
	}
}

func TestLeftoverTemporaryPlanFilesAreRemovedAtStart(t *testing.T) {
	skipOnWindows(t)
	e := newTestEnv(t)
	stale := filepath.Join(e.layout.Root, ".plan.json.123456")
	os.WriteFile(stale, []byte("secret"), 0o600)
	e.srv.resumePlanned(context.Background())
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a leftover temporary plan file (it holds the pool token) was kept: %v", err)
	}
}

func TestLeaveSaysTheRigStillMinesAfterARestart(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	_, e := pairedLink(t, fh)
	e.srv.plan.Remember(requestFromSheet(t, onezeroSheet()))
	var out strings.Builder
	if err := leaveCmd(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "starts it again by itself after a restart") || !strings.Contains(out.String(), e.layout.PlanFile) {
		t.Errorf("leave did not say that the rig keeps mining its plan:\n%s", out.String())
	}
}
