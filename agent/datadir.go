package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/kkevarms/fleet-manager/internal/fsperm"
)

// The agent keeps everything it trusts under one private directory:
//
//	<data>/agent.token           bearer token for the API (0600)
//	<data>/hub.json              the pairing with a hub, once joined (0600)
//	<data>/plan.json             what to start again after a restart (0600)
//	<data>/miners/<profile-id>/  where a miner's binary and config live
//	<data>/logs/<profile-id>.log miner output
//
// Requests never carry a path. A miner is whatever file its profile names
// inside its own directory, so "run this executable" cannot be smuggled in.

// defaultDataDir picks a per-OS location. FLEET_AGENT_DATA overrides it.
func defaultDataDir() (string, error) {
	return fsperm.DefaultDir("FLEET_AGENT_DATA", "fleet-agent", "FleetAgent")
}

// dataLayout is the resolved directory tree.
type dataLayout struct {
	Root      string
	TokenFile string
	HubFile   string // where `fleet-agent join` saves the pairing
	PlanFile  string // what the agent was told to mine, for after a restart
	MinersDir string
	LogsDir   string
}

func newLayout(root string) dataLayout {
	return dataLayout{
		Root:      root,
		TokenFile: filepath.Join(root, "agent.token"),
		HubFile:   filepath.Join(root, "hub.json"),
		PlanFile:  filepath.Join(root, "plan.json"),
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
		if err := fsperm.CheckPrivateDir(d); err != nil {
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
