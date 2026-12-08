# shellcheck shell=bash
# The installer supplies the release and staging paths.
# shellcheck disable=SC2154

git_here(){ git -C "$repo" "$@"; }

read_setting(){
  awk -v key="$2" 'index($0, key "=") == 1 { value=substr($0, length(key)+2); n++ }
    END { if (n != 1) exit 1; print value }' "$1"
}

sha256(){ sha256sum -- "$1" | cut -d' ' -f1; }
image_digest(){ [[ $1 =~ ^ghcr[.]io/dendranetwork/dendra-miner-go@sha256:[0-9a-f]{64}$ ]]; }

verify_tag(){
  local raw signature fence='-----'
  git_here fetch --no-tags --no-write-fetch-head origin "+refs/tags/$tag:$private_ref" ||
    refuse "Could not fetch $tag for verification."
  [[ "$(git_here rev-parse --verify "$private_ref")" == "$object" ]] ||
    refuse "The remote tag $tag changed during verification."
  raw="$(git_here cat-file tag "$object")" || refuse "$tag is missing its annotated tag."
  commit="$(awk 'NF == 0 {exit} $1 == "object" {print $2}' <<< "$raw")"
  [[ $commit =~ ^[0-9a-f]{40}$ &&
      "$(awk 'NF == 0 {exit} $1 == "tag" {print $2}' <<< "$raw")" == "$tag" &&
      "$(awk 'NF == 0 {exit} $1 == "type" {print $2}' <<< "$raw")" == commit ]] ||
    refuse "The signed header must name $tag and a commit."
  signature="$(awk -v prefix="${fence}BEGIN " 'index($0, prefix) == 1 {line=$0} END {print line}' <<< "$raw")"
  [[ $signature == "${fence}BEGIN SSH SIGNATURE${fence}" ]] || refuse "$tag has no SSH signature."
  git_here -c gpg.program=/bin/false -c gpg.x509.program=/bin/false \
    -c gpg.ssh.program=ssh-keygen -c gpg.ssh.allowedSignersFile="$scratch/signers" verify-tag "$object" ||
    refuse "The signature of $tag did not verify."
  git_here show "$commit:docker/RELEASE_SIGNERS" > "$scratch/tag-signers" ||
    refuse "$tag does not carry a signers file."
  cmp -s "$scratch/signers" "$scratch/tag-signers" || refuse "$tag changes the release signers."
}

select_release(){
  local listings ref release_epoch
  listings="$(git_here ls-remote --refs --tags --sort=-version:refname origin 'v1.*')" ||
    refuse "Could not list the mainnet releases."
  while IFS=$'\t' read -r object ref; do
    tag=${ref#refs/tags/}
    [[ $ref == "refs/tags/$tag" && $tag =~ $tag_form ]] || continue
    [[ -z $head_tag || $tag == "$head_tag" ]] || continue
    [[ $object =~ ^[0-9a-f]{40}$ ]] || refuse "Unreadable tag object for $tag."
    verify_tag
    [[ -z $head_commit || $commit == "$head_commit" ]] || refuse "The published tag does not match the checkout."
    release_epoch="$(git_here show "$commit:docker/CONSENSUS_EPOCH" | sed -n '1p')" ||
      refuse "Could not read the epoch of $tag."
    [[ $release_epoch =~ $gate_form ]] || refuse "$tag has an invalid consensus epoch."
    [[ $release_epoch == "$epoch" ]] || continue
    kit="$(git_here show "$commit:docker/KIT_VERSION" | sed -n '1p')" || refuse "Could not read the kit version of $tag."
    git_here show "$commit:VERSION" > "$scratch/version" || refuse "$tag has no release version file."
    [[ $kit =~ $gate_form && "$(read_setting "$scratch/version" kit_version)" == "$kit" &&
       "$(read_setting "$scratch/version" consensus_epoch)" == "$epoch" &&
       "$(read_setting "$scratch/version" source_commit)" =~ ^[0-9a-f]{40}$ ]] ||
      refuse "$tag has inconsistent release gates."
    if [[ -n $head_tag ]]; then show_signers; fi
    return
  done <<< "$listings"
  refuse "No signed mainnet release was found for epoch $epoch."
}

show_signers(){
  local key
  say "Release signers (sha256 $signers). Compare these fingerprints with the project's published keys."
  while IFS= read -r key; do
    printf '%s\n' "$key" > "$scratch/key.pub"
    ssh-keygen -lf "$scratch/key.pub" || refuse "Could not read a release signer fingerprint."
  done < <(sed '/^[[:space:]]*#/d' "$scratch/signers" | grep -oE '(ssh|sk|ecdsa)-[A-Za-z0-9@.-]+ [A-Za-z0-9+/=]+')
}

build_verifier(){
  local go_image
  mkdir "$scratch/source"
  git_here archive "$commit" chain docker/Dockerfile.miner-go | tar -xf - -C "$scratch/source" ||
    refuse "Could not extract the verifier from $tag."
  go_image="$(sed -n 's/^FROM \(golang:[^ ]*@sha256:[0-9a-f]\{64\}\) AS build$/\1/p' "$scratch/source/docker/Dockerfile.miner-go")"
  [[ $go_image =~ ^golang:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] ||
    refuse "$tag has no digest-pinned Go build image."
  docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOMODCACHE=/tmp/go-mod \
    -e GOTOOLCHAIN=local -e CGO_ENABLED=0 -e GOFLAGS=-mod=readonly \
    -v "$scratch/source/chain:/src:ro" -v "$scratch:/out" -w /src "$go_image" \
    go build -trimpath -buildvcs=false -o /out/dendra-updater ./cmd/dendra-updater >&2
  [[ -x "$scratch/dendra-updater" ]] || refuse "The signed verifier could not be built."
}

pin_image(){
  local verifier="$1" pin
  git_here fetch --no-tags origin 'refs/tags/revoke-*:refs/tags/revoke-*' ||
    refuse "Could not refresh the signed revocations."
  pin="$("$verifier" image-pin --json --tag "$tag" --file miner-go-image.txt --kit "$repo" \
    --signers "$scratch/signers" --min-epoch "$epoch")" || refuse "The image of $tag did not verify."
  image="$(python3 -IB -c '
import json, sys
pin = json.load(sys.stdin)
tag, kit, epoch = sys.argv[1:]
if (pin["tag"], pin["kit_version"], pin["consensus_epoch"]) != (tag, int(kit), int(epoch)):
    sys.exit("The signed image and release gates disagree.")
print(pin["reference"])
' "$tag" "$kit" "$epoch" <<< "$pin")" || refuse "The signed image does not match $tag."
  image_digest "$image" || refuse "The signed image is missing its digest."
}
