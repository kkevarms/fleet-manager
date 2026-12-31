//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// startInOwnMountNamespace runs a shell in a mount namespace of its own, in its
// own process group, and kills the whole group when the test ends.
func startInOwnMountNamespace(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skip("no unshare")
	}
	cmd := exec.Command("unshare", "-m", "sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot make a mount namespace here: %v", err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	time.Sleep(500 * time.Millisecond)
	if cmd.ProcessState != nil {
		t.Skip("the helper could not set up its mount (not allowed here)")
	}
	return cmd
}

func minerStandIn(t *testing.T) (dir, binary, sleepPath string) {
	t.Helper()
	var err error
	if sleepPath, err = exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep")
	}
	dir = t.TempDir()
	os.Chmod(dir, 0o755)
	binary = filepath.Join(dir, "onezerominer")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, binary, sleepPath
}

// A process in another mount namespace can show any path as its program; only
// the real file counts.
func TestAProcessThatOnlyLooksLikeTheMinerIsNotAMiner(t *testing.T) {
	_, binary, sleepPath := minerStandIn(t)
	startInOwnMountNamespace(t, "mount --bind "+sleepPath+" "+binary+" && exec "+binary+" 30")
	if pid, found := foreignProcess(binary); found {
		t.Errorf("a process that shows this path but runs another file counted as the miner: pid %d", pid)
	}
}

// The same when the file it runs has been deleted: only the path is left to go
// by, so the process has to be in the agent's own view of the file system.
func TestADeletedProgramInAnotherNamespaceIsNotAMiner(t *testing.T) {
	dir, binary, sleepPath := minerStandIn(t)
	startInOwnMountNamespace(t, "mount -t tmpfs t "+dir+" && cp "+sleepPath+" "+binary+" && { "+binary+" 30 & } && sleep 0.2 && rm "+binary+" && sleep 30")
	if pid, found := foreignProcess(binary); found {
		t.Errorf("a process in another mount namespace counted as the miner: pid %d", pid)
	}
}

// A miner replaced while it runs (an update) is still a miner.
func TestAMinerReplacedWhileItRunsIsStillFound(t *testing.T) {
	_, binary, sleepPath := minerStandIn(t)
	data, err := os.ReadFile(sleepPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "30")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot run a copy of sleep here: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if pid, found := foreignProcess(binary); !found || pid != cmd.Process.Pid {
		t.Fatalf("running copy: %d %v", pid, found)
	}
	// the file is updated: a new file at the same path, the old one gone
	os.Remove(binary)
	os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if pid, found := foreignProcess(binary); !found || pid != cmd.Process.Pid {
		t.Errorf("a miner whose file was replaced while it runs was not found: %d %v", pid, found)
	}
}
