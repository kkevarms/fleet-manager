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
// own process group, and kills the whole group when the test ends. It waits for
// a process whose program reads as shows, and skips the test if none appears:
// making a namespace needs root, and without that process there is nothing to
// be fooled by, so passing would mean nothing.
func startInOwnMountNamespace(t *testing.T, script, shows string) {
	t.Helper()
	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skip("no unshare")
	}
	cmd := exec.Command("unshare", "-m", "sh", "-c", script)
	cmd.Env = standInEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot make a mount namespace here: %v", err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		links, _ := filepath.Glob("/proc/[0-9]*/exe")
		for _, l := range links {
			if exe, err := os.Readlink(l); err == nil && exe == shows {
				return
			}
		}
		select {
		case <-done: // it gave up (no permission to mount, most likely)
			deadline = time.Now()
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Skip("the helper could not set up its mount (not allowed here)")
}

func minerStandIn(t *testing.T) (dir, binary string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o755)
	binary = filepath.Join(dir, "onezerominer")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, binary
}

// A process in another mount namespace can show any path as its program; only
// the real file counts.
func TestAProcessThatOnlyLooksLikeTheMinerIsNotAMiner(t *testing.T) {
	_, binary := minerStandIn(t)
	program, _ := standInProgram(t)
	startInOwnMountNamespace(t, "mount --bind '"+program+"' '"+binary+"' && exec '"+binary+"'", binary)
	if pid, found := foreignProcess(binary); found {
		t.Errorf("a process that shows this path but runs another file counted as the miner: pid %d", pid)
	}
}

// The same when the file it runs has been deleted: only the path is left to go
// by, so the process has to be in the agent's own view of the file system.
func TestADeletedProgramInAnotherNamespaceIsNotAMiner(t *testing.T) {
	dir, binary := minerStandIn(t)
	program, _ := standInProgram(t)
	startInOwnMountNamespace(t, "mount -t tmpfs t '"+dir+"' && cp '"+program+"' '"+binary+"' && { '"+binary+"' & } && sleep 0.5 && rm '"+binary+"' && sleep 30", binary+" (deleted)")
	if pid, found := foreignProcess(binary); found {
		t.Errorf("a process in another mount namespace counted as the miner: pid %d", pid)
	}
}

// A miner replaced while it runs (an update) is still a miner.
func TestAMinerReplacedWhileItRunsIsStillFound(t *testing.T) {
	_, binary := minerStandIn(t)
	_, data := standInProgram(t)
	if err := os.WriteFile(binary, data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary)
	cmd.Env = standInEnv()
	if err := cmd.Start(); err != nil {
		t.Fatalf("cannot run the stand-in miner: %v", err)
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
