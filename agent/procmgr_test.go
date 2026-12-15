package main

import (
	"os"
	"os/exec"
	"path/filepath"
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
