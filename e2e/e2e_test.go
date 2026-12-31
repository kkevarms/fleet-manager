// Package e2e runs the real hub and agent programs against each other: a rig
// joins with a join code, the owner accepts it, sends a mining plan, adjusts it
// and removes it. Only the miner and nvidia-smi are stand-ins (shell scripts).
package e2e

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func build(t *testing.T, pkg, out string) {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Dir(filepath.Dir(file))
	cmd := exec.Command("go", "build", "-o", out, "./"+pkg)
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", pkg, err, b)
	}
}

func privateDir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(append([]string{t.TempDir()}, parts...)...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func start(t *testing.T, name string, bin string, env []string, args ...string) *output {
	t.Helper()
	out := &output{}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("--- %s output ---\n%s", name, out.String())
		}
	})
	return out
}

type admin struct {
	t    *testing.T
	base string
	c    *http.Client
}

func (a *admin) do(method, path string, body any) (int, map[string]any) {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else if method != "GET" {
		rd = strings.NewReader("{}") // the hub wants JSON on every change, even an empty one
	}
	req, _ := http.NewRequest(method, a.base+path, rd)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(data, &m)
	return resp.StatusCode, m
}

func (a *admin) rigs() []map[string]any {
	_, st := a.do("GET", "/api/state", nil)
	var out []map[string]any
	for _, r := range st["rigs"].([]any) {
		out = append(out, r.(map[string]any))
	}
	return out
}

func (a *admin) firstRig() map[string]any {
	if r := a.rigs(); len(r) > 0 {
		return r[0]
	}
	return nil
}

func TestRigJoinsAndMinesThroughTheHub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in miner and nvidia-smi are shell scripts")
	}
	if testing.Short() {
		t.Skip("builds and runs both programs")
	}
	bins := t.TempDir()
	build(t, "hub", filepath.Join(bins, "fleet-hub"))
	build(t, "agent", filepath.Join(bins, "fleet-agent"))

	// stand-ins: one GPU, and a "miner" that records how it was started
	fakeBin := privateDir(t, "fakebin")
	os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte(`#!/bin/sh
case "$*" in
  *power.min_limit*) echo '100.00, 450.00';;
  *--query-gpu=index,name*) echo '0, RTX 4090, 61, 281.5, 300.00, 2610, 10501, 99';;
  *-pl*) echo "$*" >> "$FAKE_SMI_LOG";;
esac
`), 0o755)
	work := t.TempDir()
	smiLog := filepath.Join(work, "smi.log")
	hubDir := privateDir(t, "hub")
	agentDir := privateDir(t, "agent")
	minerDir := filepath.Join(agentDir, "miners", "onezero")
	if err := os.MkdirAll(minerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(agentDir, "miners"), 0o700)
	os.Chmod(minerDir, 0o700)
	startLog := filepath.Join(work, "miner-starts.log")
	os.WriteFile(filepath.Join(minerDir, "onezerominer"), []byte("#!/bin/sh\necho \"$@\" >> "+startLog+"\nexec sleep 300\n"), 0o700)

	hubPort, agentPort := freePort(t), freePort(t)
	hubURL := fmt.Sprintf("https://127.0.0.1:%d", hubPort)
	hubOut := start(t, "hub", filepath.Join(bins, "fleet-hub"), []string{
		"FLEET_HUB_DATA=" + hubDir, fmt.Sprintf("FLEET_HUB_ADDR=127.0.0.1:%d", hubPort), "FLEET_HUB_ADVERTISE=127.0.0.1",
	})
	var setupCode string
	waitFor(t, "the hub to print a setup code", 20*time.Second, func() bool {
		m := regexp.MustCompile(`Setup code:\s+([A-Z0-9-]+)`).FindStringSubmatch(hubOut.String())
		if m != nil {
			setupCode = m[1]
		}
		return setupCode != ""
	})
	fingerprint := regexp.MustCompile(`Fingerprint:\s+([0-9a-f]{64})`).FindStringSubmatch(hubOut.String())[1]

	// the browser side: trusts nothing special, so skip verification (the page
	// is checked by hand in a browser; the pin matters for agents)
	jar, _ := cookiejar.New(nil)
	a := &admin{t: t, base: hubURL, c: &http.Client{Jar: jar, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}}
	if code, _ := a.do("GET", "/api/state", nil); code != 401 {
		t.Fatalf("dashboard data without signing in: %d", code)
	}
	if code, m := a.do("POST", "/api/setup", map[string]string{"code": setupCode, "password": "correct horse battery"}); code != 200 {
		t.Fatalf("setup: %d %v", code, m)
	}

	// fleet-hub fingerprint (a second program run) agrees with the running hub
	fpCmd := exec.Command(filepath.Join(bins, "fleet-hub"), "fingerprint")
	fpCmd.Env = append(os.Environ(), "FLEET_HUB_DATA="+hubDir)
	if b, err := fpCmd.Output(); err != nil || strings.TrimSpace(string(b)) != fingerprint {
		t.Errorf("fleet-hub fingerprint = %q, %v; running hub says %s", b, err, fingerprint)
	}

	_, enr := a.do("POST", "/api/enrollments", map[string]int{"uses": 1, "minutes": 30})
	joinCode := enr["code"].(string)

	agentEnv := []string{
		"FLEET_AGENT_DATA=" + agentDir, fmt.Sprintf("FLEET_AGENT_ADDR=127.0.0.1:%d", agentPort),
		"PATH=" + fakeBin + ":" + os.Getenv("PATH"), "FAKE_SMI_LOG=" + smiLog,
	}
	join := exec.Command(filepath.Join(bins, "fleet-agent"), "join", joinCode)
	join.Env = append(os.Environ(), agentEnv...)
	joinOut, err := join.CombinedOutput()
	if err != nil || !strings.Contains(string(joinOut), "Joined") {
		t.Fatalf("join: %v\n%s", err, joinOut)
	}
	pairing := regexp.MustCompile(`Pairing code:\s+([0-9A-Z]{3}-[0-9A-Z]{3})`).FindStringSubmatch(string(joinOut))
	if pairing == nil {
		t.Fatalf("join did not show a pairing code:\n%s", joinOut)
	}
	// the code is spent
	again := exec.Command(filepath.Join(bins, "fleet-agent"), "join", joinCode)
	again.Env = join.Env
	if b, err := again.CombinedOutput(); err == nil {
		t.Errorf("a single-use join code worked twice:\n%s", b)
	}

	agentOut := start(t, "agent", filepath.Join(bins, "fleet-agent"), agentEnv)

	// the rig shows up waiting for acceptance, and gets nothing until accepted
	waitFor(t, "the new rig to appear", 20*time.Second, func() bool { return a.firstRig() != nil && a.firstRig()["online"] == true })
	rig := a.firstRig()
	id := rig["id"].(string)
	if rig["state"] != "pending" || rig["health"] != "new" {
		t.Fatalf("new rig = %v/%v", rig["state"], rig["health"])
	}
	if rig["pairing_code"] != pairing[1] {
		t.Errorf("the dashboard shows pairing code %v, the rig showed %s", rig["pairing_code"], pairing[1])
	}
	if code, _ := a.do("POST", "/api/rigs/"+id+"/stop", nil); code != 409 {
		t.Errorf("command for a rig not accepted yet: %d", code)
	}
	if gpus := rig["gpus"].([]any); len(gpus) != 1 || gpus[0].(map[string]any)["name"] != "RTX 4090" {
		t.Errorf("GPU data from the rig: %v", gpus)
	}
	if code, _ := a.do("POST", "/api/rigs/"+id+"/accept", nil); code != 200 {
		t.Fatalf("accept: %d", code)
	}

	// a plan makes the rig mine
	plan := map[string]any{"plan": map[string]any{
		"miner": "onezero", "algo": "pearl", "pool_url": "stratum+tcp://pool.example.com:3333", "worker": "rig1",
		"wallet": map[string]string{"primary": "abc123"},
	}}
	if code, m := a.do("POST", "/api/rigs/"+id+"/plan", plan); code != 200 {
		t.Fatalf("plan: %d %v", code, m)
	}
	waitFor(t, "the rig to start mining", 20*time.Second, func() bool { return a.firstRig()["health"] == "mining" })
	starts, _ := os.ReadFile(startLog)
	if !strings.Contains(string(starts), "-a pearl") || !strings.Contains(string(starts), "abc123") {
		t.Errorf("miner was started with %q", starts)
	}
	if p, _ := a.firstRig()["plan"].(map[string]any); p == nil || p["miner"] != "onezero" {
		t.Errorf("the hub does not show the plan: %v", a.firstRig()["plan"])
	}

	// changing the plan restarts the miner with the new settings
	plan["plan"].(map[string]any)["worker"] = "rig2"
	a.do("POST", "/api/rigs/"+id+"/plan", plan)
	waitFor(t, "the miner to restart with the new plan", 20*time.Second, func() bool {
		b, _ := os.ReadFile(startLog)
		return strings.Contains(string(b), "rig2")
	})

	// a power limit reaches nvidia-smi
	a.do("POST", "/api/rigs/"+id+"/power", map[string]int{"gpu_index": 0, "watts": 250})
	waitFor(t, "the power limit", 20*time.Second, func() bool {
		b, _ := os.ReadFile(smiLog)
		return strings.Contains(string(b), "-pl 250")
	})

	// stop
	a.do("POST", "/api/rigs/"+id+"/stop", nil)
	waitFor(t, "mining to stop", 20*time.Second, func() bool { return a.firstRig()["health"] == "idle" })

	// the agent's own local API is still locked
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/status", agentPort))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("agent /status without a token = %d", resp.StatusCode)
	}

	// removing the rig cuts it off: it notices and says so
	a.do("POST", "/api/rigs/"+id+"/remove", nil)
	waitFor(t, "the agent to notice it was removed", 25*time.Second, func() bool {
		return strings.Contains(agentOut.String(), "no longer recognises this rig")
	})
	if len(a.rigs()) != 0 {
		t.Errorf("rigs left: %v", a.rigs())
	}

	// A forgotten password: reset-password, run as a second program next to the
	// running hub, signs this browser out and asks for setup again.
	reset := exec.Command(filepath.Join(bins, "fleet-hub"), "reset-password")
	reset.Env = append(os.Environ(), "FLEET_HUB_DATA="+hubDir)
	resetOut, err := reset.CombinedOutput()
	if err != nil || !strings.Contains(string(resetOut), "Setup code:") {
		t.Fatalf("reset-password: %v\n%s", err, resetOut)
	}
	if code, _ := a.do("GET", "/api/state", nil); code != 401 {
		t.Errorf("a browser stayed signed in through a password reset: %d", code)
	}
	if _, m := a.do("GET", "/api/session", nil); m["state"] != "setup" {
		t.Errorf("after a reset the dashboard should ask for setup: %v", m)
	}
}
