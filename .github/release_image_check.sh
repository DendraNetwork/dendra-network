#!/usr/bin/env bash
# What the image digest files of a release say, read before anything is signed or published: the job `publish` of
# .github/workflows/release.yml runs it on the draft it is about to publish, and publish_release.sh --sign-sums runs
# it before the owner signs. SHA256SUMS proves that a file did not change after the list was made; this proves that
# the file is one a release of this tag may carry. Each file carries exactly one built-for line, naming the tag and the
# two gates of the tagged tree's VERSION, and exactly one value line, which pins the project's image of that file by
# digest. A file that pins another registry, another repository, a tag instead of a digest, or that was built for
# another release or other gates is refused.
# It proves the form of a file, not where its digest comes from: a digest of the right form that the workflow did not
# push passes here. What is pinned is what the owner reads and signs, and the HiveOS package is compared with
# miner-image.txt by the job `draft`, the job `publish` and publish_release.sh --sign-sums.
# The table below is the one image-pin reads (chain/cmd/dendra-updater/imagepin.go::imagePinFiles); the bench
# dendra/onchain-staging/dendra_release_rehearsal_test.py compares the two, and the IMAGE_FILES of the job `sums`.
# Usage: release_image_check.sh <VERSION file> <tag> <directory holding the image files>
# Exit: 0 every file is right; 1 a file is wrong or missing; 2 the question cannot be asked (arguments, VERSION).
set -u

FILES="miner-image.txt:DENDRA_MINER_IMAGE:dendra-miner miner-go-image.txt:DENDRA_MINER_GO_IMAGE:dendra-miner-go node-image.txt:DENDRA_NODE_IMAGE:dendra-node cloud-image.txt:DENDRA_MINER_CLOUD_IMAGE:dendra-miner-cloud gateway-image.txt:DENDRA_GATEWAY_IMAGE:dendra-gateway relay-image.txt:DENDRA_RELAY_IMAGE:dendra-relay gate-image.txt:DENDRA_GATE_IMAGE:dendra-rpc-gate accounts-image.txt:DENDRA_ACCOUNTS_IMAGE:dendra-accounts"
REGISTRY="ghcr.io/dendranetwork/"

[ "$#" -eq 3 ] || { echo "usage: release_image_check.sh <VERSION file> <tag> <directory>"; exit 2; }
version_file="$1"
tag="$2"
dir="$3"
[[ "$tag" =~ ^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$ ]] || { echo "'$tag' is not of the form vMAJOR.MINOR.PATCH"; exit 2; }
[ -f "$version_file" ] && [ -r "$version_file" ] || { echo "$version_file cannot be read: the gates of the release are unknown, nothing is judged"; exit 2; }
[ -d "$dir" ] || { echo "$dir is not a directory"; exit 2; }

# The gates, read as the image jobs of release.yml read them, but a gate written twice is refused, not its first copy.
gate(){
  local v
  v="$(sed -n "s/^$1=//p" "$version_file" | tr -d '[:cntrl:]')"
  [ "$(grep -c "^$1=" "$version_file")" = 1 ] && [[ "$v" =~ ^(0|[1-9][0-9]*)$ ]] || return 1
  printf '%s' "$v"
}
kv="$(gate kit_version)" || { echo "$version_file does not carry exactly one decimal kit_version= line: nothing is judged"; exit 2; }
ce="$(gate consensus_epoch)" || { echo "$version_file does not carry exactly one decimal consensus_epoch= line: nothing is judged"; exit 2; }
want_built="# built-for: kit_version=$kv consensus_epoch=$ce release=$tag"

defects=0
fault(){ echo "  [defect] $1"; defects=$((defects + 1)); }

n=0
for spec in $FILES; do
  n=$((n + 1))
  name="${spec%%:*}"
  rest="${spec#*:}"
  var="${rest%%:*}"
  repo="${rest#*:}"
  f="$dir/$name"
  if [ ! -f "$f" ] || [ ! -s "$f" ]; then
    fault "$name is absent or empty"
    continue
  fi
  # No control character on any line: a carriage return or a tab would make two readers see two files.
  if LC_ALL=C grep -q '[[:cntrl:]]' "$f"; then
    fault "$name carries a control character (a carriage return, a tab) inside a line"
    continue
  fi
  built=0
  bline=""
  values=0
  vline=""
  while IFS= read -r line || [ -n "$line" ]; do
    t="${line#"${line%%[![:space:]]*}"}"
    [ -n "$t" ] || continue
    case "$t" in
      "#"*) case "$t" in *built-for*) built=$((built + 1)); bline="$line" ;; esac ;;
      *) values=$((values + 1)); vline="$line" ;;
    esac
  done < "$f"
  if [ "$built" != 1 ]; then
    fault "$name carries $built built-for lines where exactly one is required"
  elif [ "$bline" != "$want_built" ]; then
    fault "$name says '$bline' where '$want_built' is required (this tag, the gates of $version_file)"
  fi
  if [ "$values" != 1 ]; then
    fault "$name carries $values value lines where exactly one is required"
  elif [ "${vline%%@*}" != "$var=$REGISTRY$repo" ]; then
    fault "$name pins '${vline%%@*}' where '$var=$REGISTRY$repo' is required"
  elif ! [[ "${vline#*@}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    fault "$name pins '${vline#*@}' where a digest sha256:<64 lowercase hex> is required"
  fi
done

echo "RELEASE_IMAGE_CHECK files=$n defects=$defects tag=$tag kit_version=$kv consensus_epoch=$ce"
[ "$defects" = 0 ] || exit 1
exit 0
