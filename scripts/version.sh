#!/bin/bash
# Package version coordinates of the working tree. They come from git, so no
# file in the repository carries a version number:
#
#   scripts/version.sh version   X.Y.Z, the latest vX.Y.Z tag; 0.0.0 when no
#                                such tag is reachable
#   scripts/version.sh release   1 on a tag; N.g<hash> N commits after a tag;
#                                g<hash> without a tag; ".dirty" is appended
#                                when tracked files have uncommitted changes
#   scripts/version.sh tag       X.Y.Z on a tag, X.Y.Z-<release> otherwise
#
# rpm orders packages by version first and by release second, so a build made
# after a tag upgrades that tag's package and the next tag upgrades it again;
# the image tag repeats both values where OCI tags allow them. A pre-release
# tag (v1.2.3-rc.1) keeps its suffix in the version, joined with a tilde:
# rpm orders a tilde before everything that follows, so 1.2.3~rc.1 is older
# than 1.2.3 as SemVer intends.
set -euo pipefail

case "${1:-}" in
  version | release | tag) ;;
  *)
    echo "usage: scripts/version.sh version|release|tag" >&2
    exit 2
    ;;
esac

# "<tag>-<count>-g<hash>[-dirty]" once a tag is reachable, "<hash>[-dirty]"
# without one. Tags that are not a version (not v<digit>...) are ignored.
describe=$(git describe --tags --long --dirty --always --match 'v[0-9]*' 2>/dev/null) || {
  echo "scripts/version.sh: cannot describe the working tree (not a git checkout?)" >&2
  exit 1
}

if [[ $describe =~ ^(.+)-([0-9]+)-g([0-9a-f]+)(-dirty)?$ ]]; then
  version="${BASH_REMATCH[1]#v}"
  count="${BASH_REMATCH[2]}"
  hash="${BASH_REMATCH[3]}"
  if [ "$count" = 0 ]; then
    release=1
  else
    release="$count.g$hash"
  fi
else
  version=0.0.0
  release="g${describe%-dirty}"
fi
[[ $describe != *-dirty ]] || release="$release.dirty"

case "$1" in
  version) echo "${version/-/\~}" ;;
  release) echo "$release" ;;
  tag)
    if [ "$release" = 1 ]; then
      echo "$version"
    else
      echo "$version-$release"
    fi
    ;;
esac
