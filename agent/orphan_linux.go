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
// resume leaves it alone and tries again later.
//
// A process counts only if it is really this file: the same inode (a process
// in its own mount namespace can show any path it likes as its program), or,
// when the file has since been replaced or removed, as happens when a miner is
// updated while it runs, the same path in the same mount namespace. It sees
// every process when run as root, and only the agent's own user's otherwise.
func foreignProcess(binary string) (pid int, found bool) {
	want, err := filepath.EvalSymlinks(binary)
	if err != nil {
		want = binary
	}
	wantInfo, _ := os.Stat(want)
	myNS, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		return 0, false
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
		dir := "/proc/" + e.Name()
		exe, err := os.Readlink(dir + "/exe")
		if err != nil {
			continue
		}
		deleted := strings.HasSuffix(exe, " (deleted)")
		if strings.TrimSuffix(exe, " (deleted)") != want {
			continue
		}
		if deleted {
			// The file is gone, so the path is all there is to go by: it must
			// at least be the path as this agent sees it.
			if ns, err := os.Readlink(dir + "/ns/mnt"); err != nil || ns != myNS {
				continue
			}
		} else {
			st, err := os.Stat(dir + "/exe")
			if err != nil || wantInfo == nil || !os.SameFile(st, wantInfo) {
				continue
			}
		}
		return n, true
	}
	return 0, false
}
