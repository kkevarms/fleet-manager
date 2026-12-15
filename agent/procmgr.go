package main

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
)

// runningMiner tracks one cli_args miner process this agent launched.
// alive is maintained by the reaper goroutine under runningMu, instead of
// reading cmd.ProcessState directly from another goroutine, to avoid a
// data race with cmd.Wait().
type runningMiner struct {
	Miner      string   `json:"miner"`
	BinaryPath string   `json:"binary_path"`
	Args       []string `json:"args"`
	Pid        int      `json:"pid"`
	LogPath    string   `json:"log_path,omitempty"`
	Alive      bool     `json:"alive"`
	cmd        *exec.Cmd
	logFile    *os.File
}

var (
	runningMu sync.Mutex
	running   = map[string]*runningMiner{}
)

func startMinerProcess(miner, binaryPath string, args []string, logPath string) (*os.Process, error) {
	runningMu.Lock()
	defer runningMu.Unlock()

	if existing, ok := running[miner]; ok && existing.Alive {
		return nil, fmt.Errorf("%s is already running (pid %d) — stop it first", miner, existing.Pid)
	}

	cmd := exec.Command(binaryPath, args...)
	var logFile *os.File
	if logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, fmt.Errorf("opening log %s: %w", logPath, err)
		}
		cmd.Stdout = f
		cmd.Stderr = f
		logFile = f
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		return nil, fmt.Errorf("starting %s: %w", binaryPath, err)
	}

	rm := &runningMiner{
		Miner: miner, BinaryPath: binaryPath, Args: args,
		Pid: cmd.Process.Pid, LogPath: logPath, Alive: true,
		cmd: cmd, logFile: logFile,
	}
	running[miner] = rm

	go func() {
		cmd.Wait()
		runningMu.Lock()
		rm.Alive = false
		if rm.logFile != nil {
			rm.logFile.Close()
		}
		runningMu.Unlock()
	}()

	return cmd.Process, nil
}

func stopMinerProcess(miner string) error {
	runningMu.Lock()
	defer runningMu.Unlock()
	rm, ok := running[miner]
	if !ok || !rm.Alive {
		return fmt.Errorf("%s is not tracked as running", miner)
	}
	if err := rm.cmd.Process.Kill(); err != nil {
		return fmt.Errorf("killing %s (pid %d): %w", miner, rm.Pid, err)
	}
	return nil
}

func listRunningMiners() []runningMiner {
	runningMu.Lock()
	defer runningMu.Unlock()
	out := make([]runningMiner, 0, len(running))
	for _, rm := range running {
		out = append(out, *rm)
	}
	return out
}
