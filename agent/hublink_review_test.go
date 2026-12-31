package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/proto"
)

// Tests do not need to watch a miner for a second and a half.
func init() { startCheck = 250 * time.Millisecond }

var onezeroPlan = proto.Plan{Miner: "onezero", Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: "rig1", Wallet: proto.Wallet{Primary: "abc123"}}

// A plan for a miner that the agent only configures (it never starts it) must
// not take down the miners the agent did start for something else.
func TestConfigOnlyPlanLeavesRunningMinersAlone(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "exec sleep 30")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	if _, err := l.applyPlan(&onezeroPlan); err != nil {
		t.Fatal(err)
	}
	pid := aliveMiners()[0].Pid

	cfg := filepath.Join(e.layout.MinersDir, "qli", "appsettings.json")
	if err := os.WriteFile(cfg, []byte(`{"ClientSettings":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	detail, err := l.applyPlan(&proto.Plan{Miner: "qli", Algo: "qubic", PoolURL: "wss://wps.qubic.li/ws", Worker: "rig1",
		Wallet: proto.Wallet{Primary: qubicAddr, AccessToken: "tok" + strings.Repeat("a", 20)}})
	if err != nil {
		t.Fatal(err)
	}
	if miners := aliveMiners(); len(miners) != 1 || miners[0].Pid != pid {
		t.Errorf("a config-only plan disturbed a running miner: %+v", miners)
	}
	if !strings.Contains(detail, "restart") {
		t.Errorf("the owner must be told the miner has to be restarted: %q", detail)
	}
	if data, _ := os.ReadFile(cfg); !strings.Contains(string(data), qubicAddr) {
		t.Errorf("the config was not patched: %s", data)
	}
}

func TestAMinerThatDiesAtOnceIsAFailedPlan(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, e := pairedLink(t, fh)
	e.fakeMiner("onezero", "onezerominer", "echo bad pool >&2; exit 3")
	t.Cleanup(func() { stopAllMiners(3 * time.Second) })
	res := l.execute(proto.Command{ID: "c1", Type: proto.CmdApplyPlan, Plan: &onezeroPlan})
	if res.OK || !strings.Contains(res.Detail, "stopped straight away") || !strings.Contains(res.Detail, e.layout.LogsDir) {
		t.Errorf("a miner that exited at once was reported as started: %+v", res)
	}
}

// nvidia-smi can hang for minutes when a driver is stuck. The link must keep
// answering (a Stop button that waits on a hung driver is worse than none).
func TestHungGPUDriverDoesNotFreezeTheLink(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, _ := pairedLink(t, fh)
	release := make(chan struct{})
	var once sync.Once
	var hung atomic.Bool
	hung.Store(true)
	runSMI = func(args ...string) ([]byte, error) {
		if hung.Load() {
			<-release
			return nil, errors.New("hung")
		}
		return []byte("0, RTX 4090, 61, 281.5, 300.00, 2610, 10501, 99\n"), nil
	}
	defer func(d time.Duration) { gpuFirstWait = d }(gpuFirstWait)
	gpuFirstWait = 100 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	watcherDone := make(chan struct{})
	l.gpuAsync = true
	go func() { l.watchGPUs(ctx, 30*time.Millisecond); close(watcherDone) }()
	// the watcher reads runSMI, so it has to be gone before the stub is put back
	t.Cleanup(func() { cancel(); once.Do(func() { close(release) }); <-watcherDone })

	start := time.Now()
	l.step(ctx)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("the link waited %v on a hung GPU driver", time.Since(start))
	}
	if got := fh.lastSync().Status.GPUError; !strings.Contains(got, "first GPU reading") {
		t.Errorf("the dashboard should be told why there is no GPU data: %q", got)
	}

	// the driver wakes up: data flows again
	hung.Store(false)
	once.Do(func() { close(release) })
	deadline := time.Now().Add(3 * time.Second)
	for {
		if gpus, err := l.readGPUs(); err == nil && len(gpus) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("GPU readings never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// and a reading that has gone stale says so, instead of showing old numbers as current
	cancel() // no fresh readings while we look
	<-watcherDone
	l.gpuMu.Lock()
	l.gpu.at = time.Now().Add(-time.Hour)
	l.gpuMu.Unlock()
	if _, err := l.readGPUs(); err == nil || !strings.Contains(err.Error(), "not answering") {
		t.Errorf("an hour-old GPU reading was passed off as current: %v", err)
	}
}

func TestACommandThatNeverFinishesIsGivenUpOn(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, _ := pairedLink(t, fh)
	release := make(chan struct{})
	// the abandoned command still runs; let it finish before runSMI is put back
	t.Cleanup(func() { close(release); l.cmdWG.Wait() })
	runSMI = func(args ...string) ([]byte, error) {
		for _, a := range args {
			if strings.HasPrefix(a, "--query-gpu=power.min_limit") {
				<-release
			}
		}
		return nil, nil
	}
	defer func(d time.Duration) { commandTimeout = d }(commandTimeout)
	commandTimeout = 150 * time.Millisecond
	start := time.Now()
	res := l.execute(proto.Command{ID: "p1", Type: proto.CmdSetPowerLimit, GPUIndex: 0, Watts: 250})
	if res.OK || !strings.Contains(res.Detail, "did not finish") || time.Since(start) > 3*time.Second {
		t.Errorf("a stuck command was not abandoned: %+v after %v", res, time.Since(start))
	}
}

func TestStopSaysWhatItCannotDo(t *testing.T) {
	skipOnWindows(t)
	fh := newFakeHub(t)
	l, _ := pairedLink(t, fh)
	res := l.execute(proto.Command{ID: "s", Type: proto.CmdStopMiners})
	if !res.OK || !strings.Contains(res.Detail, "started by hand") {
		t.Errorf("the owner should hear that a hand-started miner is out of reach: %+v", res)
	}
}

func TestHubTextIsMadeSafeBeforeItIsLoggedOrShown(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                  "plain",
		"line\nbreak\r\x1b[2J":   "line break  [2J",
		"hide\u202Etext\u200B":   "hide text",
		strings.Repeat("x", 500): strings.Repeat("x", 50) + "…",
	} {
		if got := plainText(in, 50); got != want {
			t.Errorf("plainText(%q) = %q, want %q", in, got, want)
		}
	}
	if got := logID(proto.Command{ID: "c1\nforged: line", Type: "x\x1b[2J"}); strings.ContainsAny(got, "\n\x1b") {
		t.Errorf("a command id forged a log line: %q", got)
	}
}

func TestJoinShowsThePairingCodeToCompareWithTheDashboard(t *testing.T) {
	fh := newFakeHub(t)
	root := privateTempDir(t)
	t.Setenv("FLEET_AGENT_DATA", root)
	var out bytes.Buffer
	if err := joinCmd([]string{fh.joinCode()}, &out); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadHubConfig(filepath.Join(root, "hub.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := proto.PairingCode(cfg.RigKey)
	if !strings.Contains(out.String(), "Pairing code: "+want) {
		t.Errorf("join output does not show the pairing code %s:\n%s", want, out.String())
	}
}

// The pairing rests on one pinned certificate; a proxy set in the environment
// (HTTPS_PROXY) must not be able to stand in the middle.
func TestPinnedClientIgnoresProxySettings(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	c := pinnedClient(strings.Repeat("a", 64), time.Second)
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport %T", c.Transport)
	}
	if tr.Proxy != nil {
		t.Error("the pinned client would send the rig key through a proxy named in the environment")
	}
	if tr.TLSClientConfig.VerifyConnection == nil {
		t.Error("the pin check is gone")
	}
}
