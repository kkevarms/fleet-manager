#!/bin/sh
# Builds everything a release needs into one folder:
#
#   fleet-agent-<os>-<arch>[.exe]   fleet-hub-<os>-<arch>[.exe]
#   install.sh  install.ps1         (stamped with the version, so a script and
#                                    the programs it downloads always match)
#   SHA256SUMS                      (what the installers check downloads against)
#
# Usage: install/build-release.sh v0.2.0 dist
#
# The release workflow runs this on a version tag. TARGETS (default
# "linux/amd64 linux/arm64 windows/amd64") picks what to build.

set -eu

die() {
  printf 'build-release.sh: %s\n' "$*" >&2
  exit 1
}

version=${1:-}
out=${2:-}
[ -n "$version" ] && [ -n "$out" ] || die "usage: build-release.sh vX.Y.Z OUTDIR"
# The same rule as both installers and the programs' own check: vN.N.N, with an
# optional -suffix (v0.2.0, v1.0.0-rc.1). Anything else would build a release
# whose installer then refuses to install it.
case $version in
  *[!A-Za-z0-9.-]*) die "the version may only use letters, digits, dots and dashes, got '$version'" ;;
esac
[ ${#version} -le 40 ] || die "the version must look like v0.2.0, got '$version'"
printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' ||
  die "the version must look like v0.2.0, got '$version'"
targets=${TARGETS:-"linux/amd64 linux/arm64 windows/amd64"}

here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
mkdir -p "$out"
out=$(cd "$out" && pwd)
if [ -n "$(ls -A "$out")" ]; then
  die "$out is not empty; use a new folder so old files cannot end up in the release"
fi

pkg=github.com/kkevarms/fleet-manager/internal/buildinfo
cd "$root"
for target in $targets; do
  os=${target%/*}
  arch=${target#*/}
  ext=''
  [ "$os" = windows ] && ext=.exe
  for prog in agent hub; do
    name="fleet-$prog-$os-$arch$ext"
    printf 'building %s\n' "$name"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X $pkg.Version=$version" -o "$out/$name" "./$prog"
  done
done

# Stamp the installers with the version. Each has exactly one place for it.
for script in install.sh install.ps1; do
  sed "s/@@VERSION@@/$version/" "$here/$script" >"$out/$script"
  if [ "$(grep -c "$version" "$out/$script")" -lt 1 ] || grep -q '@@VERSION@@' "$out/$script"; then
    die "could not stamp $script with $version"
  fi
done
chmod 0755 "$out/install.sh"

cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum fleet-* install.sh install.ps1 >SHA256SUMS
else
  shasum -a 256 fleet-* install.sh install.ps1 >SHA256SUMS
fi
printf 'done: %s\n' "$out"
