//go:build !linux

package main

// foreignProcess cannot look for other copies of a miner on this system, so a
// resume trusts that the agent's own miners are the only ones.
func foreignProcess(binary string) (pid int, found bool) { return 0, false }
