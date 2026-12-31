// Package fsperm holds the file-system trust checks and data-folder location
// shared by the agent and the hub. Both run as a privileged user and load
// secrets and programs from a data folder, so "who owns it and who can write
// it" is checked, not assumed.
package fsperm

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// DefaultDir picks the per-OS data folder for an app. envVar overrides it.
// unixName is used under /var/lib (root) or ~/.local/share (everyone else),
// winName under %LOCALAPPDATA%.
func DefaultDir(envVar, unixName, winName string) (string, error) {
	if v := os.Getenv(envVar); v != "" {
		return filepath.Abs(v)
	}
	switch runtime.GOOS {
	case "windows":
		// %LOCALAPPDATA% is private to the user by default, and for a service
		// running as LocalSystem it is the system profile's own folder.
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			return "", fmt.Errorf("LOCALAPPDATA is not set; set %s to a private folder", envVar)
		}
		return filepath.Join(base, winName), nil
	default:
		if os.Geteuid() == 0 {
			return filepath.Join("/var/lib", unixName), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no home directory; set %s: %w", envVar, err)
		}
		return filepath.Join(home, ".local", "share", unixName), nil
	}
}
