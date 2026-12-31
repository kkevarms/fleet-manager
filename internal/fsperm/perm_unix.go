//go:build !windows

package fsperm

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// The agent runs whatever it finds in its data folder with its own privileges
// (often root), so "who owns it and who can change it" matters as much as the
// mode bits: a folder another user owns is theirs to rearrange even at 0755.

func ownerUID(info os.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// ownedBy reports whether info is owned by the agent's own user, or (if
// allowRoot) by root, who could change it anyway.
func ownedBy(info os.FileInfo, allowRoot bool) error {
	uid, ok := ownerUID(info)
	if !ok {
		return nil
	}
	me := uint32(os.Geteuid())
	if uid == me || (allowRoot && uid == 0) {
		return nil
	}
	return fmt.Errorf("owned by uid %d, not by the user running the agent (uid %d)", uid, me)
}

// writeMask is the permission bits that let someone other than the owner
// change a file or folder. Group write is only a risk when the agent runs as
// root (a normal user's private group is just that user); world write always is.
func writeMask() os.FileMode {
	if os.Geteuid() == 0 {
		return 0o022
	}
	return 0o002
}

// CheckPrivateDir fails unless dir is a directory owned by the agent's user
// that nobody else can write to.
func CheckPrivateDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if err := ownedBy(info, false); err != nil {
		return fmt.Errorf("%s is %v; run: chown %d %s", dir, err, os.Geteuid(), dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by other users (mode %o); run: chmod 700 %s", dir, info.Mode().Perm(), dir)
	}
	return nil
}

// CheckSecretFile fails unless a secret is owned by the running user and
// unreadable to everyone else. fix is appended to the error, e.g. how to
// replace the secret.
func CheckSecretFile(path, fix string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := ownedBy(info, false); err != nil {
		// a different problem from the mode, so the caller's mode fix would mislead
		return fmt.Errorf("%s is %v; run: chown %d %s", path, err, os.Geteuid(), path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is accessible to other users (mode %o); %s", path, info.Mode().Perm(), fix)
	}
	return nil
}

// CheckRunnable fails unless path is an executable regular file that only the
// agent's user (or root) can change, inside a folder with the same property.
func CheckRunnable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable; run: chmod +x %s", path, path)
	}
	if err := checkNotChangeableByOthers(path, info); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	dinfo, err := os.Stat(dir)
	if err != nil {
		return err
	}
	return checkNotChangeableByOthers(dir, dinfo)
}

func checkNotChangeableByOthers(path string, info os.FileInfo) error {
	if err := ownedBy(info, true); err != nil {
		return fmt.Errorf("%s is %v; run: chown %d %s", path, err, os.Geteuid(), path)
	}
	if info.Mode().Perm()&writeMask() != 0 {
		return fmt.Errorf("%s is writable by other users (mode %o); run: chmod go-w %s", path, info.Mode().Perm(), path)
	}
	return nil
}
