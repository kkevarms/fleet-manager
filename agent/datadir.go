package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// The agent keeps everything it trusts under one private directory:
//
//	<data>/agent.token           bearer token for the API (0600)
//	<data>/miners/<profile-id>/  where a miner's binary and config live
//	<data>/logs/<profile-id>.log miner output
//
// Requests never carry a path. A miner is whatever file its profile names
// inside its own directory, so "run this executable" cannot be smuggled in.

// defaultDataDir picks a per-OS location. FLEET_AGENT_DATA overrides it.
func defaultDataDir() (string, error) {
	if v := os.Getenv("FLEET_AGENT_DATA"); v != "" {
		return filepath.Abs(v)
	}
	switch runtime.GOOS {
	case "windows":
		// %LOCALAPPDATA% is private to the user by default, and for a service
		// running as LocalSystem it is the system profile's own folder.
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			return "", fmt.Errorf("LOCALAPPDATA is not set; set FLEET_AGENT_DATA to a private folder")
		}
		return filepath.Join(base, "FleetAgent"), nil
	default:
		if os.Geteuid() == 0 {
			return "/var/lib/fleet-agent", nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no home directory; set FLEET_AGENT_DATA: %w", err)
		}
		return filepath.Join(home, ".local", "share", "fleet-agent"), nil
	}
}

// dataLayout is the resolved directory tree.
type dataLayout struct {
	Root      string
	TokenFile string
	MinersDir string
	LogsDir   string
}

func newLayout(root string) dataLayout {
	return dataLayout{
		Root:      root,
		TokenFile: filepath.Join(root, "agent.token"),
		MinersDir: filepath.Join(root, "miners"),
		LogsDir:   filepath.Join(root, "logs"),
	}
}

// prepare creates the tree with private permissions and refuses to carry on if
// any of its folders belongs to another user or can be written by one:
// anything in them ends up being executed with the agent's privileges.
func (l dataLayout) prepare() error {
	for _, d := range []string{l.Root, l.MinersDir, l.LogsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", d, err)
		}
		if err := checkPrivateDir(d); err != nil {
			return err
		}
	}
	return nil
}

// minerPaths are the only filesystem locations a miner profile can reach.
type minerPaths struct {
	Dir    string // <data>/miners/<id>
	Binary string // cli_args miners only
	Config string // config_file miners only
	Log    string // <data>/logs/<id>.log
}
