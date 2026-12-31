//go:build !windows

package main

import (
	"fmt"
	"os"
)

// checkPrivateDir fails if dir is writable by group or others, or is not a
// directory. (Windows has no mode bits to check; see perm_windows.go.)
func checkPrivateDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by other users (mode %o); run: chmod 700 %s", dir, info.Mode().Perm(), dir)
	}
	return nil
}

// checkSecretFile fails if a secret is readable by group or others.
func checkSecretFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is accessible to other users (mode %o); run `fleet-agent token rotate` to replace it", path, info.Mode().Perm())
	}
	return nil
}

// checkRunnable fails if a miner binary is not an executable regular file, or
// if anyone can overwrite it.
func checkRunnable(path string) error {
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
	if info.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("%s is writable by every user (mode %o); run: chmod o-w %s", path, info.Mode().Perm(), path)
	}
	return nil
}
