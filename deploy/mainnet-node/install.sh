#!/usr/bin/env bash
# Install and manage a mainnet full node from a downloaded release clone.
set -euo pipefail
export LC_ALL=C
umask 077

say(){ printf '%s\n' "$*"; }
refuse(){ printf '%s\n' "$*" >&2; exit 2; }
usage(){
  say "Usage: bash install.sh [install|start|status|update|stop|remove|logs] [--yes]"
  say "Use --no-upnp with the first install to leave router forwarding off."
  say "To accept new release signers, check out their signed tag and run update --yes --accept-new-signers."
}

action=install
case "${1:-}" in
  install|start|status|update|watch|stop|remove|logs) action="$1"; shift ;;
esac
yes=0; upnp=on; no_upnp=0; accept_new_signers=0
if [[ $(uname -r) =~ [Mm]icrosoft|[Ww][Ss][Ll] ]]; then upnp=off; fi
while [[ $# -gt 0 ]]; do
  case "$1" in
    --yes) yes=1 ;;
    --no-upnp) [[ $action == install ]] || refuse "--no-upnp is an install option."; no_upnp=1 ;;
    --accept-new-signers)
      [[ $action == install || $action == update ]] || refuse "--accept-new-signers is an install or update option."
      accept_new_signers=1 ;;
    -h|--help) usage; exit 0 ;;
    *) usage; refuse "Unrecognized option." ;;
  esac
  shift
done
case "$action" in
  status|logs) ;;
  *) [[ $yes == 1 ]] || { usage; refuse "Read this script, then pass --yes to make changes."; } ;;
esac

for name in $(compgen -e); do
  case "$name" in GIT_*|COMPOSE_*|DENDRA_*) unset "$name" ;; esac
done
export GIT_NO_REPLACE_OBJECTS=1 GIT_TERMINAL_PROMPT=0
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
kit_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
release_dir="$(cd "$kit_dir/../.." && pwd -P)"
repo="$release_dir"
source "$kit_dir/release.sh"
source "$release_dir/deploy/networks/declaration.sh"
network_declaration "$release_dir/deploy/networks" mainnet || refuse "Could not read the mainnet declaration."
# shellcheck disable=SC2154 # set by network_declaration
dir="$(realpath -e -- "$HOME")/dendra-node/$D_chain_id"
env_file="$dir/.env"
next="$dir/.env.next"
mode_file="$dir/node-state"
project=dendra-mainnet-node
tag_form='^v1[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$'
gate_form='^[1-9][0-9]{0,8}$'
kit_files=(deploy/mainnet-node/install.sh deploy/mainnet-node/release.sh deploy/mainnet-node/docker-compose.yml
  deploy/networks/declaration.sh deploy/networks/mainnet.conf deploy/mainnet-miner/update-cron.sh)
if [[ $release_dir == "$dir/releases/"* ]]; then
  repo="$(read_setting "$env_file" NODE_REPO)" || refuse "The installed release has no source clone."
  (( ! accept_new_signers )) || refuse "Run signer rotation from the newly signed checkout."
fi
[[ $dir =~ ^/[A-Za-z0-9._/-]+$ && $repo =~ ^/[A-Za-z0-9._/-]+$ ]] ||
  refuse "Use absolute home and clone paths with only letters, digits, dot, underscore and dash."

compose(){
  local file="$1" ref
  shift
  ref="$(read_setting "$file" NODE_RELEASE)" && [[ $ref =~ $tag_form ]] ||
    refuse "Could not read the installed release."
  docker compose -p "$project" --project-directory "$dir" --env-file "$file" \
    -f "$dir/releases/$ref/docker-compose.yml" "$@"
}

set_mode(){ printf '%s\n' "$1" > "$mode_file.new" && mv -fT -- "$mode_file.new" "$mode_file"; }

safe_path(){
  local path="$1" owner mode
  while [[ $path != / ]]; do
    [[ ! -L $path ]] || refuse "The node cannot use a symbolic link at $path."
    if [[ -e $path ]]; then
      read -r owner mode < <(stat -c '%u %a' -- "$path") || refuse "Could not check permissions on $path."
      # Ubuntu clones are group-writable by default. Only root's cron needs the stricter rule.
      (( EUID == 0 ? owner == 0 && (8#$mode & 0022) == 0 : (8#$mode & 0002) == 0 )) ||
        refuse "The node cannot use $path because another user could change it."
    fi
    path="${path%/*}"
    path="${path:-/}"
  done
}

check_bundle(){
  local file
  for file in "${kit_files[@]}"; do
    safe_path "$1/$file"
    [[ -f $1/$file ]] || refuse "The node release is missing $file."
  done
}

schedule(){
  local ref cron_command
  ref="$(read_setting "$env_file" NODE_RELEASE)" && [[ $ref =~ $tag_form ]] ||
    refuse "Could not read the installed release."
  check_bundle "$dir/releases/$ref"
  source "$dir/releases/$ref/deploy/mainnet-miner/update-cron.sh"
  # The same atomic settings change selects the Compose file and both cron scripts.
  cron_command='tag=$(sed -n "s/^NODE_RELEASE=//p" "$1/.env"); [[ $tag =~ ^v1[.][0-9]+[.][0-9]+$ ]] && exec /bin/bash "$1/releases/$tag/deploy/mainnet-node/install.sh" "$2" --yes'
  local scratch rc=0 marker="# $project"
  scratch="$(mktemp -d)"
  (
    trap 'rm -rf -- "$scratch"' EXIT
    flock -x -w 15 8 || exit 1
    read_kit_crontab "$scratch/before" "$scratch/error" || rc=$?
    [[ $rc == 0 || $rc == 2 ]] || exit 1
    awk -v mark="$marker" 'substr($0, length($0)-length(mark)+1) != mark' "$scratch/before" > "$scratch/after" || exit 1
    if [[ $1 == on ]]; then
      local minute
      minute="$(od -An -N1 -tu1 /dev/urandom)"
      printf "%s 4 * * * /bin/bash -c '%s' node %s update >>%s/update.log 2>&1 %s\n" \
        "$((minute % 60))" "$cron_command" "$dir" "$dir" "$marker" >> "$scratch/after"
      printf "* * * * * /bin/bash -c '%s' node %s watch >>%s/watch.log 2>&1 %s\n" \
        "$cron_command" "$dir" "$dir" "$marker" >> "$scratch/after"
    fi
    if ! cmp -s "$scratch/before" "$scratch/after"; then
      local now=0
      read_kit_crontab "$scratch/current" "$scratch/error" || now=$?
      [[ $rc == "$now" ]] && cmp -s "$scratch/before" "$scratch/current" || exit 1
      crontab "$scratch/after"
    fi
  ) 8<"$HOME"
}

open_verifier(){
  local ref expected binary
  ref="$(read_setting "$env_file" NODE_RELEASE)" && [[ $ref =~ $tag_form ]] || refuse "Unreadable installed release."
  expected="$(read_setting "$env_file" DENDRA_UPDATER_SHA256)" || refuse "Missing verifier checksum."
  binary="$dir/releases/$ref/dendra-updater"
  [[ -x $binary ]] || refuse "The installed verifier is missing."
  exec 5<"$binary" || refuse "The installed verifier could not be opened."
  [[ $expected =~ ^[0-9a-f]{64}$ && "$(sha256 /proc/self/fd/5)" == "$expected" ]] ||
    refuse "The installed verifier failed its checksum."
}

# A daily update stays within the local epoch until the watcher confirms a migration.
apply_release() (
  local tag object commit epoch kit image scratch signers recorded current_kit current_epoch current_pin applied
  local verifier="" confirmed_tag="" bundle staged_bundle="" head_tag="" head_commit="" private_ref="refs/dendra-node/$$"
  scratch="$(mktemp -d)"
  trap 'git_here update-ref -d "$private_ref"; rm -rf -- "$scratch"; if [[ -n $staged_bundle ]]; then rm -rf -- "$staged_bundle"; fi' EXIT
  [[ "$(git_here rev-parse --show-toplevel)" == "$repo" && "$(git_here remote get-url origin)" == https://github.com/DendraNetwork/dendra-network.git ]] ||
    refuse "Download the kit from the Dendra release repository."
  cp "$repo/docker/RELEASE_SIGNERS" "$scratch/signers" || refuse "Could not read the release signers."
  signers="$(sha256 "$scratch/signers")"
  if [[ -f $env_file ]]; then
    recorded="$(read_setting "$env_file" DENDRA_RELEASE_SIGNERS_SHA256)" && [[ $recorded =~ ^[0-9a-f]{64}$ ]] ||
      refuse "The installed trust root is unreadable."
    if [[ $recorded != "$signers" ]] && (( ! accept_new_signers )); then
      refuse "The release signers differ from the installed trust root. Compare the project fingerprints before using --accept-new-signers."
    fi
    current_kit="$(read_setting "$env_file" NODE_KIT)" && current_epoch="$(read_setting "$env_file" NODE_EPOCH)" &&
      [[ $current_kit =~ $gate_form && $current_epoch =~ $gate_form ]] || refuse "Unreadable installed release gates."
    open_verifier
    verifier=/proc/self/fd/5
    applied="$("$verifier" mainnet-node-control "$repo" "$dir" release-epoch)" ||
      refuse "The local node upgrade could not be confirmed."
    read -r current_epoch confirmed_tag current_pin <<< "$applied"
    [[ $current_epoch =~ $gate_form ]] || refuse "The local node epoch could not be read."
  fi

  if [[ ! -f $env_file ]] || (( accept_new_signers )); then
    head_tag="$(git_here tag --points-at HEAD --list 'v1.*' | awk -v form="$tag_form" '$0 ~ form')" &&
      [[ $head_tag =~ $tag_form ]] || refuse "Check out exactly one signed mainnet release tag before running this command."
    # shellcheck disable=SC2034 # read by release.sh::verify_tag
    head_commit="$(git_here rev-parse HEAD)"
  fi
  [[ -n $D_config_url ]] || refuse "The mainnet declaration is missing its network information URL."
  curl -q --proto '=https' --proto-redir '=https' --max-redirs 5 -fsSL -m 30 --max-filesize 65536 \
    -- "$D_config_url" | tr -d '\r' > "$scratch/network-info" || refuse "Could not read the mainnet epoch over HTTPS."
  (( $(wc -c < "$scratch/network-info") <= 65536 )) || refuse "The mainnet network information is too large."
  epoch="$(read_setting "$scratch/network-info" CONSENSUS_EPOCH)" &&
    [[ $epoch =~ $gate_form ]] || refuse "The mainnet did not declare one consensus epoch."
  if [[ -n $verifier && $current_epoch != "$epoch" ]]; then
    refuse "The published epoch differs from the local node. The voted upgrade watcher controls the transition."
  fi

  select_release
  if [[ -n $verifier && -z $confirmed_tag ]] && (( kit <= current_kit )); then
    say "The node already has the newest kit for epoch $epoch."
    return
  fi
  if [[ -n $confirmed_tag ]]; then
    [[ $confirmed_tag =~ $tag_form && "$(printf '%s\n' "$tag" "$confirmed_tag" | sort -V | tail -1)" == "$tag" ]] ||
      refuse "The daily release precedes the applied upgrade."
    (( kit >= current_kit )) || refuse "The candidate would lower the installed kit version."
  fi
  if [[ -z $verifier ]]; then
    build_verifier
    verifier="$scratch/dendra-updater"
  fi
  pin_image "$verifier"
  if [[ $tag == "$confirmed_tag" && $image != "$current_pin" ]]; then
    refuse "The signed digest differs from the image that applied the upgrade."
  fi
  if [[ $verifier != "$scratch/dendra-updater" ]]; then build_verifier; fi

  bundle="$dir/releases/$tag"
  mkdir -p -- "$dir/releases"
  safe_path "$bundle"
  if [[ -e $bundle ]]; then
    [[ "$(cat "$bundle/tag-object")" == "$object" ]] || refuse "The saved bundle for $tag describes a different tag object."
    check_bundle "$bundle"
  else
    staged_bundle="$(mktemp -d "$dir/releases/.incoming.XXXXXX")"
    git_here archive "$commit" "${kit_files[@]}" | tar --no-same-permissions -xf - -C "$staged_bundle" ||
      refuse "Could not extract the signed node kit from $tag."
    check_bundle "$staged_bundle"
    install -m 600 "$staged_bundle/deploy/mainnet-node/docker-compose.yml" "$staged_bundle/docker-compose.yml"
    install -m 700 "$scratch/dendra-updater" "$staged_bundle/dendra-updater"
    printf '%s\n' "$object" > "$staged_bundle/tag-object"
    mv -T -- "$staged_bundle" "$bundle"
  fi
  git_here update-ref "refs/tags/$tag" "$object" || refuse "Could not record the verified tag $tag."
  docker pull "$image"
  local saved_settings="$env_file"
  if [[ ! -f $saved_settings ]]; then saved_settings="$next"; fi
  if [[ -f $saved_settings ]]; then
    upnp="$(read_setting "$saved_settings" DENDRA_UPNP)" || refuse "The UPnP setting is missing."
    [[ $upnp == on || $upnp == off ]] || refuse "The UPnP setting is invalid."
  fi
  if (( no_upnp )); then upnp=off; fi
  printf '%s\n' network=mainnet judge=off > "$dir/dendra-miner.conf.new"
  chmod 644 "$dir/dendra-miner.conf.new"
  mv -fT -- "$dir/dendra-miner.conf.new" "$dir/dendra-miner.conf"
  {
    printf 'NODE_RELEASE=%s\nNODE_KIT=%s\nNODE_EPOCH=%s\nNODE_REPO=%s\n' "$tag" "$kit" "$epoch" "$repo"
    printf 'DENDRA_NETWORK=mainnet\nDENDRA_NODE_MODE=on\nDENDRA_MINER_CONF=%s/dendra-miner.conf\n' "$dir"
    printf 'DENDRA_MINER_GO_IMAGE=%s\nDENDRA_UPNP=%s\n' "$image" "$upnp"
    printf 'DENDRA_RELEASE_SIGNERS_SHA256=%s\nDENDRA_UPDATER_SHA256=%s\n' "$signers" "$(sha256 "$bundle/dendra-updater")"
  } > "$next.new"
  mv -fT -- "$next.new" "$next"

  local -a start_options=(-d --no-build)
  if [[ -f $env_file ]]; then start_options+=(--wait --wait-timeout 180); fi
  if ! compose "$next" up "${start_options[@]}" node upnp; then
    recover_update
    refuse "Could not start the verified release $tag."
  fi
  mv -fT -- "$next" "$env_file"
  say "Mainnet node release $tag is installed."
)

recover_update(){
  [[ -f $next ]] || return 0
  if [[ -f $env_file ]]; then
    compose "$env_file" up -d --no-build node upnp
    rm -f -- "$next"
  else
    # A retry needs these settings to recognize the volume from the first attempt.
    compose "$next" down
  fi
}

stop_node(){
  local file="$env_file"
  if [[ -f $next ]]; then file="$next"; fi
  compose "$file" stop node upnp || return
  compose "$file" run --rm --no-deps upnp upnp --remove --trace /data/hw/forward.json
}

if [[ $action == status || $action == logs ]]; then
  file="$env_file"
  if [[ -f $next ]]; then file="$next"; fi
  [[ -f $file ]] || { say "The mainnet node is not installed."; exit 0; }
  if [[ $action == logs ]]; then compose "$file" logs --tail 40 node upnp; exit; fi
  say "Kit $(read_setting "$file" NODE_RELEASE), node $(cat "$mode_file" 2>/dev/null || echo pending)."
  if [[ $file == "$next" ]]; then say "A release change is pending."; fi
  compose "$file" ps -a node upnp
  if [[ -n "$(compose "$file" ps -q --status running node)" ]]; then
    compose "$file" exec -T node dendrad status --node tcp://127.0.0.1:26657 ||
      say "The node RPC is still unavailable."
  fi
  exit
fi

safe_path "$env_file"
safe_path "$next"
safe_path "$dir/releases"
if [[ $action == install || $action == start || $action == update || $action == watch ]]; then
  safe_path "$repo/.git/config"
  safe_path "$repo/docker/RELEASE_SIGNERS"
fi

if [[ $action == install ]]; then
  for tool in docker git curl ssh-keygen python3 crontab flock; do
    command -v "$tool" >/dev/null || refuse "Install $tool before installing the node."
  done
  docker compose up --help | grep -E '^[[:space:]]*--wait-timeout([[:space:]]|$)' >/dev/null ||
    refuse "Install Docker Compose with --wait-timeout support before installing the node."
  ps -C cron,crond -o pid= >/dev/null || refuse "Start the cron service before installing the node."
  mkdir -p "$dir"
elif [[ ! -f $env_file && ! -f $next ]]; then
  [[ $action == stop || $action == remove ]] && exit 0
  refuse "Install the mainnet node first."
fi
exec 7>>"$dir/.node-operation.lock"
if [[ $action == watch ]]; then
  flock -n 7 || exit 0
else
  flock -w 30 7 || refuse "Another node operation is running. Try again shortly."
fi

case "$action" in
  install|start)
    if (( no_upnp )) && [[ -f $env_file ]]; then
      refuse "--no-upnp is only available on the first install."
    fi
    if [[ ! -f $env_file && ! -f $next ]]; then
      volume="$(docker volume ls --format '{{.Name}}' --filter name=dendra-mainnet-node-only-data)" ||
        refuse "Could not check for existing node data."
      if grep -Fxq dendra-mainnet-node-only-data <<< "$volume"; then
        refuse "The node data volume already exists. Restore the matching .env and release directory from backup before starting it."
      fi
    fi
    recover_update
    if [[ -f $env_file ]] && (( ! accept_new_signers )); then
      compose "$env_file" up -d --no-build node upnp
    else
      apply_release
    fi
    set_mode running
    schedule on
    ;;
  update|watch)
    [[ $(cat "$mode_file" 2>/dev/null) == running ]] || exit 0
    recover_update
    if [[ $action == update ]]; then apply_release
    else
      open_verifier
      /proc/self/fd/5 mainnet-node-control "$repo" "$dir" watch
    fi
    ;;
  stop|remove)
    if [[ -f $mode_file && $(cat "$mode_file") == removed ]]; then exit 0; fi
    set_mode stopped
    cleanup=0
    stop_node || cleanup=$?
    if [[ $action == remove ]]; then
      if [[ -f $next ]]; then compose "$next" down
      else compose "$env_file" down
      fi
      rm -f -- "$next"
      if [[ -f $env_file ]]; then
        schedule off || refuse "Could not remove the node's cron entries."
      fi
      set_mode removed
      say "Node services and schedule removed. The data volume, including its keys, was kept."
    fi
    exit "$cleanup"
    ;;
esac
