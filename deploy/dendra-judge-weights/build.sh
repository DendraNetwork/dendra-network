#!/usr/bin/env bash
# build.sh -- builds dendra-judge-weights for the mainnet host, on the PC (from WSL), into one folder that is copied to
# the host as it is: the binary, its SHA-256, and install.sh.
#
# The build is the card attestor's: static (CGO_ENABLED=0), -trimpath, no VCS stamp, -s -w,
# plus an empty build id; under the toolchain named by the toolchain line of chain/go.mod (GOTOOLCHAIN set to it,
# whatever the caller set), for linux/amd64. Two builds of one tree give the same bytes; --twice builds a second time
# in another folder and refuses when they differ.
#
# Usage: deploy/dendra-judge-weights/build.sh [--out DIR] [--twice]
#   --out: default $HOME/dendra-build/judge-weights. The folder holds only what this script writes there.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/../.." && pwd)"
out="$HOME/dendra-build/judge-weights"
twice=0
while [ $# -gt 0 ]; do
  case "$1" in
    --out) [ $# -ge 2 ] || { echo "usage: build.sh [--out DIR] [--twice]" >&2; exit 2; }; out="$2"; shift 2 ;;
    --twice) twice=1; shift ;;
    *) echo "usage: build.sh [--out DIR] [--twice]" >&2; exit 2 ;;
  esac
done
refuse(){ printf 'refused: %s\n' "$*" >&2; exit 1; }

# The same reading of go.mod as chain/Makefile (PROTO_GOTOOLCHAIN) and .githooks/pre-commit.
tc="$(awk '{ sub(/[[:cntrl:]]+$/, "") } $1 == "toolchain" && (NF == 2 || $3 == "//") { print $2 }' "$root/chain/go.mod")"
[[ "$tc" =~ ^go[0-9][0-9A-Za-z.]*$ ]] || refuse "chain/go.mod must have exactly one toolchain line naming a go version (read: [$tc])"

# build <dir>: the binary in <dir>.
build(){
  mkdir -p "$1"
  ( cd "$root/chain" && env GOTOOLCHAIN="$tc" GOFLAGS= CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
      go build -trimpath -buildvcs=false -ldflags "-s -w -buildid=" -o "$1/dendra-judge-weights.new" ./cmd/dendra-judge-weights ) \
    || refuse "go build failed"
  mv -f "$1/dendra-judge-weights.new" "$1/dendra-judge-weights"
}
build "$out"
sha="$(sha256sum < "$out/dendra-judge-weights" | cut -d' ' -f1)"
if [ "$twice" = 1 ]; then
  t2="$(mktemp -d "$HOME/.dendra-judge-weights-build.XXXXXX")"
  trap 'rm -rf "$t2"' EXIT
  build "$t2"
  sha2="$(sha256sum < "$t2/dendra-judge-weights" | cut -d' ' -f1)"
  [ "$sha" = "$sha2" ] || refuse "two builds of this tree differ ($sha, $sha2): the build is not reproducible here"
fi
( cd "$out" && printf '%s  dendra-judge-weights\n' "$sha" > dendra-judge-weights.sha256 )
cp "$here/install.sh" "$out/install.sh.new" && chmod 755 "$out/install.sh.new" && mv -f "$out/install.sh.new" "$out/install.sh"
printf 'built %s/dendra-judge-weights under %s, sha256 %s%s\n' "$out" "$tc" "$sha" "$([ "$twice" = 1 ] && echo ", built twice: same bytes")"
