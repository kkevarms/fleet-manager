// Package buildinfo holds the version a build reports. Release builds set it
// with the linker, so one number is shared by the agent, the hub and the
// installer that fetches them:
//
//	go build -ldflags "-X github.com/kkevarms/fleet-manager/internal/buildinfo.Version=v0.2.0"
package buildinfo

import "regexp"

// Version is "dev" for a build made by hand, or a release tag such as v0.2.0.
var Version = "dev"

// releaseTag is the only shape a version may have to be put in a download
// address: letters, digits, dots and dashes after a leading "v" and three
// numbers. Anything else (including "dev") is not a published release.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// IsRelease reports whether v names a published release, so that a download
// address built from it points at files that exist.
func IsRelease(v string) bool {
	return len(v) <= 40 && releaseTag.MatchString(v)
}
