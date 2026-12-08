#!/usr/bin/env bash
# Exercise signed releases with local Git and stub the host services.
# Set DENDRA_RACINE to exercise the node kit from another checkout.
set -euo pipefail
repo="$(cd "$(dirname "$0")" && pwd)"
case "$repo" in
  */.github) repo="${repo%/.github}" ;;
  *) repo="$(cd "$repo/../.." && pwd)" ;;
esac
repo="${DENDRA_RACINE:-$repo}"
if [[ ! -f "$repo/deploy/mainnet-node/install.sh" || ! -r "$repo/deploy/mainnet-node/install.sh" ]]; then
  printf 'The node installer is unreadable: %s\n' "$repo/deploy/mainnet-node/install.sh" >&2
  exit 2
fi
repo="$(cd "$repo" && pwd)"
if [[ $# == 0 ]]; then
  for test in consent bootstrap archive_permissions install_retry remove_pending compose_version compose schedule gates tag_object refusal update upgrade rotation stop remove; do
    bash "$0" "$test"
    passed=$((${passed:-0} + 1))
  done
  echo "Mainnet node checks passed: ok=${passed:-0} ko=0"
  exit
fi
scratch="$(mktemp -d "$repo/.node-test.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT
export TMPDIR="$scratch" HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/home"
export NODE_TEST="$scratch" PATH="$scratch/bin:/usr/bin:/bin"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
mkdir -p "$HOME" "$scratch/bin" "$scratch/origin/deploy/mainnet-miner" "$scratch/origin/docker"
cp -r "$repo/deploy/networks" "$repo/deploy/mainnet-node" "$scratch/origin/deploy/"
cp "$repo/deploy/mainnet-miner/update-cron.sh" "$scratch/origin/deploy/mainnet-miner/"
for key in release other; do
  ssh-keygen -q -t ed25519 -N '' -f "$scratch/$key"
done
origin="$scratch/origin"
clone="$scratch/clone"
NODE_GIT="$(command -v git)"
export NODE_GIT
export NODE_URL=https://github.com/DendraNetwork/dendra-network.git

# Only Git's transport is redirected. A tag can move at the fetch boundary.
cat > "$scratch/bin/git" <<'STUB'
#!/usr/bin/env bash
set -eu
export GIT_ALLOW_PROTOCOL=file
if [[ $1 == -C && ( $3 == fetch || $3 == ls-remote ) ]]; then
  printf 'git %s\n' "$*" >> "$NODE_TEST/calls"
  if [[ $3 == fetch && "${!#}" == *refs/tags/v1.* && -f "$NODE_TEST/move-tag" ]]; then
    read -r ref object < "$NODE_TEST/move-tag"
    "$NODE_GIT" -C "$NODE_TEST/origin" update-ref "$ref" "$object"
    rm "$NODE_TEST/move-tag"
  fi
  exec "$NODE_GIT" -c "url.$NODE_TEST/origin.insteadOf=$NODE_URL" "$@"
fi
exec "$NODE_GIT" "$@"
STUB
cat > "$scratch/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -eu
printf 'docker %s\n' "$*" >> "$NODE_TEST/calls"
case "$1" in
  run)
    for arg; do
      case "$arg" in *:/out) cp "$NODE_TEST/updater" "${arg%:/out}/dendra-updater"; exit ;; esac
    done
    exit 97 ;;
  pull) ;;
  volume)
    [[ $2 == ls && $* == *dendra-mainnet-node-only-data* ]]
    if [[ -e "$NODE_TEST/orphan-volume" ]]; then echo dendra-mainnet-node-only-data; fi ;;
  compose)
    case " $* " in
      ' compose version ') ;;
      ' compose up --help ')
        echo '      --wait              Wait for services to be running or healthy.'
        if [[ ! -e "$NODE_TEST/old-compose" ]]; then
          echo '      --wait-timeout int  Maximum time to wait for services.'
        fi ;;
      *' up -d --no-build '*)
        if [[ -e "$NODE_TEST/port-in-use" ]]; then
          touch "$NODE_TEST/orphan-volume"
          echo 'Port 26656 is already in use.' >&2
          exit 1
        fi
        if [[ "$*" == *" --wait "* && -e "$NODE_TEST/interrupt-start" ]]; then
          kill -KILL "$PPID"
        fi
        if [[ "$*" == *" --wait "* && -e "$NODE_TEST/bad-start" ]]; then exit 1; fi
        touch "$NODE_TEST/running" ;;
      *' stop '*) rm -f "$NODE_TEST/running" ;;
      *' down '*) rm -f "$NODE_TEST/running"; touch "$NODE_TEST/removed" ;;
      *' ps '*) [[ ! -e "$NODE_TEST/running" ]] || echo node-running ;;
      *' exec '*) echo '{"SyncInfo":{"catching_up":false}}' ;;
      *' upnp --remove '*) ;;
      *) exit 98 ;;
    esac ;;
  *) exit 99 ;;
esac
STUB
cat > "$scratch/updater" <<'STUB'
#!/usr/bin/env bash
set -eu
printf 'updater %s\n' "$*" >> "$NODE_TEST/calls"
case "$1" in
  image-pin)
    tag=$4; clone=$8; signers=${10}
    if git -C "$clone" show-ref --verify --quiet refs/tags/revoke-1; then
      git -C "$clone" -c gpg.ssh.allowedSignersFile="$signers" verify-tag revoke-1
      if git -C "$clone" cat-file tag revoke-1 | grep -Fxq "tag: $tag"; then exit 2; fi
    fi
    case "$tag" in
      v1.0.5) version=9; image=5 ;;
      v1.0.6) version=10; image=6 ;;
      v1.0.7) version=11; image=7 ;;
      v1.1.0) version=10; image=10 ;;
      v1.1.1) version=11; image=11 ;;
      *) exit 99 ;;
    esac
    epoch=${12}
    case "$(cat "$NODE_TEST/image-fault" 2>/dev/null || true)" in
      reject) exit 2 ;;
      tag) tag=v1.9.9 ;;
      kit) version=99 ;;
      epoch) epoch=99 ;;
      digest) printf '{"tag":"%s","kit_version":%s,"consensus_epoch":%s,"reference":"latest"}\n' "$tag" "$version" "$epoch"; exit ;;
    esac
    printf '{"tag":"%s","kit_version":%s,"consensus_epoch":%s,"reference":"ghcr.io/dendranetwork/dendra-miner-go@sha256:%064d"}\n' "$tag" "$version" "$epoch" "$image"
    ;;
  mainnet-node-control) if [[ $4 == release-epoch ]]; then cat "$NODE_TEST/local-epoch"; else [[ $4 == watch ]]; fi ;;
  *) exit 99 ;;
esac
STUB
cat > "$scratch/bin/crontab" <<'STUB'
#!/usr/bin/env bash
set -eu
if [[ $1 == -l ]]; then cat "$NODE_TEST/crontab"; else cp "$1" "$NODE_TEST/crontab"; fi
STUB
cat > "$scratch/bin/curl" <<'STUB'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >> "$NODE_TEST/calls"
cat "$NODE_TEST/published-epoch"
STUB
cat > "$scratch/bin/ps" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == '-C cron,crond -o pid=' ]]
STUB
chmod +x "$scratch/bin/"* "$scratch/updater"
printf '20 3 * * * other-task\n' > "$scratch/crontab"
: > "$scratch/calls"
printf '16\n' > "$scratch/local-epoch"
printf 'CONSENSUS_EPOCH=16\n' > "$scratch/published-epoch"

write_signers(){
  printf 'fixture@example.com namespaces="git,dendra-release" %s\n' "$(cut -d' ' -f1-2 "$scratch/$1.pub")" > "$origin/docker/RELEASE_SIGNERS"
}
release_tree(){
  local kit="$1" epoch="$2" version_kit="${3:-$1}" tree commit
  printf '%s\n' "$kit" > "$origin/docker/KIT_VERSION"
  printf '%s\n' "$epoch" > "$origin/docker/CONSENSUS_EPOCH"
  printf 'kit_version=%s\nconsensus_epoch=%s\nsource_commit=%040d\n' "$version_kit" "$epoch" 1 > "$origin/VERSION"
  {
    head -1 "$repo/deploy/mainnet-node/install.sh"
    printf 'echo kit %s >> "$NODE_TEST/script"\n' "$kit"
    tail -n +2 "$repo/deploy/mainnet-node/install.sh"
  } > "$origin/deploy/mainnet-node/install.sh"
  git -C "$origin" add .
  tree="$(git -C "$origin" write-tree)"
  commit="$(git -C "$origin" commit-tree "$tree" -m "Fixture kit $kit")"
  git -C "$origin" update-ref HEAD "$commit"
}
signed_tag(){
  git -C "$origin" -c gpg.format=ssh -c user.signingkey="$scratch/${2:-release}" \
    tag -fs "$1" -m "${3:-Fixture release}"
}
git init -q "$origin"
git -C "$origin" config user.name Fixture
git -C "$origin" config user.email fixture@example.com
mkdir "$origin/chain"
touch "$origin/chain/go.mod"
printf 'FROM golang:fixture@sha256:%064d AS build\n' 1 > "$origin/docker/Dockerfile.miner-go"
write_signers release
release_tree 9 16
signed_tag v1.0.5
git clone -q --no-local "$origin" "$clone"
git -C "$clone" remote set-url origin "$NODE_URL"
# A clone made under umask 002, the default of many systems.
[ "$(id -u)" = 0 ] || chmod -R g+w "$clone"

output="$scratch/output"
dir="$HOME/dendra-node/dendra"
settings="$dir/.env"
run(){ bash "$clone/deploy/mainnet-node/install.sh" "$@" > "$output" 2>&1; }
need(){ if ! "$@"; then if [[ -f $output ]]; then cat "$output" >&2; fi; echo "Failed: $*" >&2; exit 1; fi; }
refused(){ local rc=0; run "$@" || rc=$?; [[ $rc == 2 ]]; }
has(){ grep -qF -- "$1" "$2"; }
absent(){ [[ ! -e "$1" ]]; }
no_call(){ ! has "$1" "$scratch/calls"; }
no_tag(){ ! git -C "$clone" show-ref --verify --quiet "refs/tags/$1"; }
cron(){
  local job
  job="$(awk -v verb="$1" 'index($0, " " verb " ") && /# dendra-mainnet-node$/ {
    for (i=1; i<=5; i++) sub(/^[^ ]+ +/, ""); print
  }' "$scratch/crontab")"
  [[ -n $job ]] || return 1
  if /bin/sh -c "$job"; then return 0; fi
  cat "$dir/$1.log" >&2
  return 1
}

case_consent(){
  need refused
  need absent "$HOME/dendra-node"
  need test ! -s "$scratch/calls"
}
case_bootstrap(){
  git -C "$clone" tag -d v1.0.5 >/dev/null
  need refused --yes
  need no_call ' up -d '
  git -C "$clone" fetch -q origin refs/tags/v1.0.5:refs/tags/v1.0.5
  touch "$scratch/orphan-volume"
  need refused --yes
  need has 'Restore the matching .env' "$output"
  need no_call ' up -d '
}
case_install(){
  need run --yes
  need has 'NODE_RELEASE=v1.0.5' "$settings"
  need has ' up -d --no-build node upnp' "$scratch/calls"
  need has ' update ' "$scratch/crontab"
  need has ' watch ' "$scratch/crontab"
  need no_call ' --gpus '
  need run status
  need has 'node-running' "$output"
}
case_archive_permissions(){
  # Apply the extraction default GNU tar uses when run as root.
  TAR_OPTIONS=--same-permissions case_install
  need test "$(stat -c %a "$dir/releases/v1.0.5/deploy/mainnet-node/install.sh")" = 700
}
case_install_retry(){
  cat > "$scratch/bin/uname" <<'STUB'
#!/usr/bin/env bash
echo 'fixture-linux'
STUB
  chmod +x "$scratch/bin/uname"
  touch "$scratch/port-in-use"
  need refused install --no-upnp --yes
  need has 'Could not start the verified release' "$output"
  need absent "$settings"
  need test -e "$scratch/removed"
  need test -e "$scratch/orphan-volume"
  need refused install --no-upnp --yes
  need has 'Could not start the verified release' "$output"
  need has 'NODE_RELEASE=v1.0.5' "$settings.next"
  rm "$scratch/port-in-use"
  need run --yes
  need has 'NODE_RELEASE=v1.0.5' "$settings"
  need has 'DENDRA_UPNP=off' "$settings"
  need absent "$settings.next"
  need test -e "$scratch/running"
  need no_call ' down -v'
  need no_call ' down --volumes'
  need no_call ' volume rm '
}
case_remove_pending(){
  touch "$scratch/port-in-use"
  need refused --yes
  need run remove --yes
  need absent "$settings.next"
  need test -e "$scratch/orphan-volume"
  need has 'other-task' "$scratch/crontab"
}
case_compose_version(){
  touch "$scratch/old-compose"
  need refused --yes
  need has 'Docker Compose with --wait-timeout support' "$output"
  need absent "$HOME/dendra-node"
  need no_call 'curl '
}
case_schedule(){
  : > "$scratch/script"
  printf 'exit 9\n' >> "$clone/deploy/mainnet-node/release.sh"
  need cron watch
  need has 'kit 9' "$scratch/script"
  need has "mainnet-node-control $clone $dir watch" "$scratch/calls"
  git -C "$clone" restore deploy/mainnet-node/release.sh
  need refused install --no-upnp --yes
  chmod o+w "$dir"
  need refused start --yes
  chmod o-w "$dir"
  chmod o+w "$dir/releases/v1.0.5/deploy/mainnet-node/release.sh"
  need refused start --yes
}
case_refusal(){
  release_tree 10 16
  signed_tag v1.0.6 other
  need refused update --yes
  need no_tag v1.0.6
  # Older installers may already have stored the refused object.
  git -C "$clone" update-ref refs/tags/v1.0.6 "$(git -C "$origin" rev-parse refs/tags/v1.0.6)"
  signed_tag v1.0.6
  for fault in reject tag kit epoch digest; do
    echo "$fault" > "$scratch/image-fault"
    : > "$scratch/calls"
    need refused update --yes
    need no_call ' up -d '
    need has 'NODE_RELEASE=v1.0.5' "$settings"
  done
  rm "$scratch/image-fault"
  need run update --yes
  need has 'NODE_RELEASE=v1.0.6' "$settings"
  need git -C "$clone" show-ref --verify --quiet refs/tags/v1.0.6
}
case_gates(){
  release_tree 8 16
  signed_tag v1.0.6
  : > "$scratch/calls"
  need run update --yes
  need no_call ' pull '
  release_tree 10 17
  signed_tag v1.0.6
  need run update --yes
  need no_call ' pull '
  release_tree 10 16 8
  signed_tag v1.0.6
  need refused update --yes
  need has 'inconsistent release gates' "$output"
  write_signers other
  release_tree 10 16
  signed_tag v1.0.6
  need refused update --yes
  need has 'changes the release signers' "$output"
  write_signers release
  release_tree 10 16
  signed_tag v1.0.6
  echo 17 > "$scratch/local-epoch"
  need refused update --yes
  need has 'published epoch differs' "$output"
  echo 16 > "$scratch/local-epoch"
  cp "$clone/docker/RELEASE_SIGNERS" "$scratch/old-signers"
  printf '# different trust root\n' >> "$clone/docker/RELEASE_SIGNERS"
  need refused update --yes
  need has 'installed trust root' "$output"
  cp "$scratch/old-signers" "$clone/docker/RELEASE_SIGNERS"
  local verifier="$dir/releases/v1.0.5/dendra-updater"
  cp "$verifier" "$scratch/old-verifier"
  printf '\n# changed verifier\n' >> "$verifier"
  need refused update --yes
  need has 'failed its checksum' "$output"
  cat "$scratch/old-verifier" > "$verifier"
  git -C "$clone" remote set-url origin "$origin"
  need refused update --yes
  need has 'Dendra release repository' "$output"
}
case_tag_object(){
  release_tree 10 16
  signed_tag v1.0.6
  local ref=refs/tags/v1.0.6 valid fence='-----'
  valid="$(git -C "$origin" rev-parse "$ref")"
  signed_tag v1.0.4
  printf '%s %s\n' "$ref" "$(git -C "$origin" rev-parse refs/tags/v1.0.4)" > "$scratch/move-tag"
  need refused update --yes
  need has 'changed during verification' "$output"
  need refused update --yes
  need has 'signed header must name' "$output"
  git -C "$origin" cat-file tag "$valid" > "$scratch/armored-tag"
  printf '%sBEGIN OTHER SIGNATURE%s\n' "$fence" "$fence" >> "$scratch/armored-tag"
  git -C "$origin" update-ref "$ref" "$(git -C "$origin" hash-object -t tag -w "$scratch/armored-tag")"
  need refused update --yes
  need has 'has no SSH signature' "$output"
  git -C "$origin" update-ref "$ref" "$valid"
  need no_tag v1.0.6
}
case_update(){
  release_tree 10 16
  signed_tag v1.0.6
  touch "$scratch/bad-start"
  need refused update --yes
  need has 'NODE_RELEASE=v1.0.5' "$settings"
  need absent "$settings.next"
  need test -e "$scratch/running"
  rm "$scratch/bad-start"
  local helper="$dir/releases/v1.0.6/deploy/mainnet-node/release.sh"
  chmod o+w "$helper"
  need refused update --yes
  need has 'NODE_RELEASE=v1.0.5' "$settings"
  chmod o-w "$helper"
  touch "$scratch/interrupt-start"
  local rc=0
  run update --yes || rc=$?
  need test "$rc" -eq 137
  rm "$scratch/interrupt-start"
  need has 'NODE_RELEASE=v1.0.5' "$settings"
  need has 'NODE_RELEASE=v1.0.6' "$settings.next"
  : > "$scratch/script"
  need cron watch
  need absent "$settings.next"
  need has 'kit 9' "$scratch/script"
  : > "$scratch/script"
  need cron update
  need has 'kit 9' "$scratch/script"
  need has 'NODE_RELEASE=v1.0.6' "$settings"
  need has '00000006' "$settings"
  : > "$scratch/script"
  need cron watch
  need has 'kit 10' "$scratch/script"
  need test -f "$dir/releases/v1.0.5/deploy/mainnet-node/install.sh"
}
case_upgrade(){
  release_tree 10 17
  signed_tag v1.1.0
  printf 'CONSENSUS_EPOCH=17\n' > "$scratch/published-epoch"
  printf '17 v1.1.1 ghcr.io/dendranetwork/dendra-miner-go@sha256:%064d\n' 11 > "$scratch/local-epoch"
  need refused update --yes
  need has 'daily release precedes' "$output"
  printf '17 v1.1.0 ghcr.io/dendranetwork/dendra-miner-go@sha256:%064d\n' 99 > "$scratch/local-epoch"
  need refused update --yes
  need has 'signed digest differs' "$output"
  printf '17 v1.1.0 ghcr.io/dendranetwork/dendra-miner-go@sha256:%064d\n' 10 > "$scratch/local-epoch"
  signed_tag revoke-1 release $'dendra-revocation: 1\nname: revoke-1\ntag: v1.1.0'
  need refused update --yes
  need has 'image of v1.1.0 did not verify' "$output"
  need has 'NODE_RELEASE=v1.0.5' "$settings"
  release_tree 11 17
  signed_tag v1.1.1
  need run update --yes
  need has 'NODE_RELEASE=v1.1.1' "$settings"
}
case_rotation(){
  write_signers other
  release_tree 11 16
  signed_tag v1.0.7 other
  git -C "$clone" fetch -q origin refs/tags/v1.0.7:refs/tags/v1.0.7
  git -C "$clone" checkout -q --detach refs/tags/v1.0.7
  local prior changed
  prior="$(sed -n 's/^DENDRA_RELEASE_SIGNERS_SHA256=//p' "$settings")"
  need refused update --yes
  need has "DENDRA_RELEASE_SIGNERS_SHA256=$prior" "$settings"
  echo reject > "$scratch/image-fault"
  need refused install --yes --accept-new-signers
  need has 'image of v1.0.7 did not verify' "$output"
  need has "DENDRA_RELEASE_SIGNERS_SHA256=$prior" "$settings"
  rm "$scratch/image-fault"
  need run update --yes --accept-new-signers
  changed="$(sha256sum "$clone/docker/RELEASE_SIGNERS" | cut -d' ' -f1)"
  need has "DENDRA_RELEASE_SIGNERS_SHA256=$changed" "$settings"
  need has 'NODE_RELEASE=v1.0.7' "$settings"
  need has "$(ssh-keygen -lf "$scratch/other.pub" | cut -d' ' -f2)" "$output"
  need cron watch
}
case_stop(){
  need run stop --yes
  need absent "$scratch/running"
  : > "$scratch/calls"
  need run update --yes
  need run watch --yes
  need test ! -s "$scratch/calls"
  need run start --yes
  need test -e "$scratch/running"
}
case_remove(){
  need refused remove
  need run remove --yes
  need test -e "$scratch/removed"
  need no_call ' down -v'
  need no_call ' down --volumes'
  need no_call ' volume rm '
  need has 'other-task' "$scratch/crontab"
  if has 'dendra-mainnet-node' "$scratch/crontab"; then exit 1; fi
}
case_compose(){
  local file="$repo/deploy/mainnet-node/docker-compose.yml"
  need has 'ports: ["26656:26656/tcp"]' "$file"
  need has 'cap_drop: ["ALL"]' "$file"
  if grep -Eq '26657|docker[.]sock|privileged:' "$file"; then
    echo "The node recipe exposes RPC or grants host privileges." >&2
    exit 1
  fi
}

case "$1" in
  consent|bootstrap|archive_permissions|install_retry|remove_pending|compose_version|compose) "case_$1" ;;
  install) case_install ;;
  schedule|gates|tag_object|refusal|update|upgrade|rotation|stop|remove) case_install; "case_$1" ;;
  *) exit 2 ;;
esac
