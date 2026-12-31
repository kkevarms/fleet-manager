//go:build windows

package fsperm

import (
	"fmt"
	"os"
)

// Windows reports synthetic mode bits, so they say nothing about who can
// write. The default data directory under %LOCALAPPDATA% is private to the
// user already; these checks only confirm that the targets are the right kind
// of file.

func CheckPrivateDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

func CheckSecretFile(path, fix string) error {
	_, err := os.Stat(path)
	return err
}

func CheckRunnable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}
