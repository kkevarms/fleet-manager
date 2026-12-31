package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/kkevarms/fleet-manager/internal/buildinfo"
)

// The "Add a rig" dialog hands the owner one line to paste on the rig. The line
// downloads the installer from the same release as this hub, so a rig set up
// from a hub speaks the hub's protocol.
const releasesURL = "https://github.com/kkevarms/fleet-manager/releases"

// safeBase is what a download address may be made of. The address ends up in a
// command somebody pastes into a root shell, so quotes, spaces, semicolons and
// the like are never allowed, whoever configured it.
var safeBase = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~%+@-]+)*$`)

// defaultInstallBase is where this hub's own release lives. A hand-made build
// has no release, so it points at the newest one.
func defaultInstallBase() string {
	if buildinfo.IsRelease(buildinfo.Version) {
		return releasesURL + "/download/" + buildinfo.Version
	}
	return releasesURL + "/latest/download"
}

// installBase picks the address the rig installers are downloaded from:
// FLEET_INSTALL_BASE when set, else this version's release. Only the installer
// script itself comes from there. The programs the script then downloads come
// from the project's GitHub release, unless FLEET_BASE_URL is set on the rig.
func installBase(override string) (string, error) {
	if override == "" {
		return defaultInstallBase(), nil
	}
	base := strings.TrimRight(override, "/")
	if len(base) > 300 || !safeBase.MatchString(base) {
		return "", fmt.Errorf("FLEET_INSTALL_BASE must be an https:// address made of letters, digits and - . _ ~ / : only, got %q", override)
	}
	return base, nil
}

// joinCommands are the lines to paste on a rig for a join code: the installer
// for Linux and for Windows, and for a rig that already has the agent, the
// command that only pairs it. Those use full paths, because the installers
// change no PATH and sudo on some systems does not search /usr/local/bin.
func joinCommands(base, code string) (linux, windows, pairLinux, pairWindows string) {
	linux = fmt.Sprintf("curl --proto '=https' --tlsv1.2 -fsSL %s/install.sh | sudo sh -s -- agent --join %s", base, code)
	windows = fmt.Sprintf("[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; & ([scriptblock]::Create((New-Object Net.WebClient).DownloadString('%s/install.ps1'))) agent -Join %s", base, code)
	pairLinux = "sudo /usr/local/bin/fleet-agent join " + code
	pairWindows = `& "C:\Program Files\FleetManager\fleet-agent.exe" join ` + code
	return
}
