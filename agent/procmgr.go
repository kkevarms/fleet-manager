package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	// Planned marks a row that is only in the saved plan: the miner is not
	// running now and will be started again (see resume.go).
	Planned bool `json:"planned,omitempty"`
	cmd     *exec.Cmd
	logFile *os.File
}

var (
	runningMu sync.Mutex
	running   = map[string]*runningMiner{}
)

func startMinerProcess(miner, binaryPath string, args []string, logPath string) (*os.Process, error) {
	runningMu.Lock()
	defer runningMu.Unlock()

	if existing, ok := running[miner]; ok && existing.Alive {
		return nil, conflict("%s is already running (pid %d) — stop it first", miner, existing.Pid)
	}

	cmd := exec.Command(binaryPath, args...)
	// Run from the miner's own directory (so relative files resolve there, as
	// they do when started by hand) and without the agent's own settings.
	cmd.Dir = filepath.Dir(binaryPath)
	cmd.Env = minerEnv(os.Environ())
	var logFile *os.File
	if logPath != "" {
		// Logs can contain wallet addresses and pool details: owner only.
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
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

// minerEnv passes the agent's environment to a miner minus FLEET_AGENT_*
// settings, which are the agent's business and not the miner's.
func minerEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), "FLEET_AGENT_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func stopMinerProcess(miner string) error {
	runningMu.Lock()
	defer runningMu.Unlock()
	rm, ok := running[miner]
	if !ok || !rm.Alive {
		return conflict("%s is not running (the agent only stops miners it started)", miner)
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
