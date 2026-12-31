package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Uses /bin/sleep as a harmless stand-in process — never a real miner — so
// this never touches GPU hardware or Kevin's own mining setup.
func TestStartStopMinerProcess(t *testing.T) {
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no 'sleep' binary on PATH")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log")

	proc, err := startMinerProcess("test-miner", sleepPath, []string{"5"}, logPath)
	if err != nil {
		t.Fatal(err)
	}
	if proc.Pid == 0 {
		t.Fatal("expected a real pid")
	}

	if _, err := startMinerProcess("test-miner", sleepPath, []string{"5"}, logPath); err == nil {
		t.Error("starting the same miner twice while running should be rejected")
	}

	running := listRunningMiners()
	found := false
	for _, rm := range running {
		if rm.Miner == "test-miner" && rm.Alive {
			found = true
		}
	}
	if !found {
		t.Error("test-miner should show up as running")
	}

	if err := stopMinerProcess("test-miner"); err != nil {
		t.Fatal(err)
	}

	// Give the reaper goroutine a moment to mark it not alive.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stillAlive := false
		for _, rm := range listRunningMiners() {
			if rm.Miner == "test-miner" && rm.Alive {
				stillAlive = true
			}
		}
		if !stillAlive {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, rm := range listRunningMiners() {
		if rm.Miner == "test-miner" && rm.Alive {
			t.Error("test-miner should be marked not alive after stop")
		}
	}

	if err := stopMinerProcess("test-miner"); err == nil {
		t.Error("stopping an already-stopped miner should fail, not silently succeed")
	}

	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("expected a log file at %s: %v", logPath, err)
	}
}

func TestMinerEnvDropsAgentSettings(t *testing.T) {
	got := minerEnv([]string{"PATH=/usr/bin", "FLEET_AGENT_ADDR=0.0.0.0:9400", "fleet_agent_data=/x", "HOME=/root", "FLEET_AGENTX=keep"})
	want := []string{"PATH=/usr/bin", "HOME=/root", "FLEET_AGENTX=keep"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

// The miner starts in its own directory, with owner-only logs, and without the
// agent's settings in its environment.
func TestMinerStartsInItsOwnDirectoryWithACleanEnvironment(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("FLEET_AGENT_ADDR", "0.0.0.0:9400")
	dir := t.TempDir()
	script := filepath.Join(dir, "probe.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\npwd > cwd.txt\nenv > env.txt\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "probe.log")
	if _, err := startMinerProcess("probe-miner", script, nil, logPath); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "env.txt")); err == nil {
			time.Sleep(100 * time.Millisecond)
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cwd, err := os.ReadFile(filepath.Join(dir, "cwd.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := filepath.EvalSymlinks(strings.TrimSpace(string(cwd))); got != mustEval(t, dir) {
		t.Errorf("miner cwd = %q, want %q", got, dir)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env.txt"))
	if !strings.Contains(string(env), "PATH=") {
		t.Fatalf("the probe did not record its environment (so the check below would prove nothing):\n%s", env)
	}
	if strings.Contains(string(env), "FLEET_AGENT_") {
		t.Errorf("agent settings leaked into the miner's environment:\n%s", env)
	}
	if fi, err := os.Stat(logPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("log file: %v %v, want mode 600", fi, err)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
