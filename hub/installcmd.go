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

// installBase picks the address the installers are downloaded from:
// FLEET_INSTALL_BASE (a mirror or fork) when set, else this version's release.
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

// joinCommands are the lines to paste on a rig for a join code: Linux,
// Windows, and the one for a rig that already has the agent.
func joinCommands(base, code string) (linux, windows, manual string) {
	linux = fmt.Sprintf("curl --proto '=https' --tlsv1.2 -fsSL %s/install.sh | sudo sh -s -- agent --join %s", base, code)
	windows = fmt.Sprintf("[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; & ([scriptblock]::Create((New-Object Net.WebClient).DownloadString('%s/install.ps1'))) agent -Join %s", base, code)
	manual = "fleet-agent join " + code
	return
}
