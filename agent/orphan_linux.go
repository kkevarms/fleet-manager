//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// foreignProcess looks for another process running this program file: a miner
// that outlived an earlier agent (it was killed rather than stopped), or one
// started by hand. The agent cannot manage such a process, and starting a
// second copy on the same GPUs under the same worker name does harm, so a
// resume leaves it alone. It sees every process when run as root, and the
// agent's own user's otherwise.
func foreignProcess(binary string) (pid int, found bool) {
	want, err := filepath.EvalSymlinks(binary)
	if err != nil {
		want = binary
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, false
	}
	self := os.Getpid()
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n == self {
			continue
		}
		exe, err := os.Readlink("/proc/" + e.Name() + "/exe")
		if err != nil {
			continue
		}
		if strings.TrimSuffix(exe, " (deleted)") == want {
			return n, true
		}
	}
	return 0, false
}
