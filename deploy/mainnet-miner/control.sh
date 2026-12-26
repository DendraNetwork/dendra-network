#!/usr/bin/env bash
# Run the controls of an installed mainnet miner from its release clone.
set -eu
usage(){ echo "Missing or invalid command. Check the arguments and run bash $0 watch to inspect the node. Usage: control.sh [--dir installation-root] stop | watch | judge on | judge off | search on | off | sources | retry | check | log | search machines <number>" >&2; exit 2; }
root="${HOME:?}/dendra-miner"
if [[ ${1:-} == --dir ]]; then
  [[ $# -ge 3 && -n $2 ]] || usage
  root="$2"
  shift 2
fi
case "${1:-}" in
  stop|watch|replay-pin) [[ $# == 1 ]] || usage; action="$1" ;;
  judge) [[ $# == 2 && ( $2 == on || $2 == off ) ]] || usage; action="judge-$2" ;;
  search)
    case "$#:${2:-}" in
      2:on|2:off|2:sources|2:retry|2:check|2:log|3:machines) action=search ;;
      *) usage ;;
    esac ;;
  *) usage ;;
esac
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
chain="$(sed -n 's/^chain_id=//p' "$repo/deploy/networks/mainnet.conf")"
[[ $chain =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || { echo "Unreadable mainnet chain ID. Restore the signed release and check grep ^chain_id= deploy/networks/mainnet.conf." >&2; exit 2; }
dir="$(cd "$root/$chain" && pwd -P)" || {
  rc=$?
  printf 'The installed folder could not be opened. Check the original --dir and permissions with ls -ld %q and retry as the installing user.\n' "$root/$chain" >&2
  exit "$rc"
}
# It asks for no lock of the kit: the search is turned off during an update too.
if [ "$action" = search ]; then
  shift
  exec bash "$repo/deploy/mainnet-miner/search.sh" "$dir" "$@"
fi
if [ "$action" = stop ]; then
  exec 9>>"$dir/.kit-update.lock"
  exec 7<"$dir"
  # The web search looks at this lock for an instant.
  if ! flock -w 2 9 || ! flock -n 7 || [ -e "$dir/.kit-update.pending" ] || [ -e "$dir/memtest.window" ]; then
    echo "An installation, update or memory check needs to finish before the miner can stop. Wait for it to finish, retry the stop and check docker ps." >&2
    exit 2
  fi
  grep -Fxq 'DENDRA_NETWORK=mainnet' "$dir/.env" || { echo "The installation does not select mainnet. Check --dir and run grep ^DENDRA_NETWORK= $dir/.env to verify it." >&2; exit 2; }
  source "$repo/deploy/mainnet-miner/card-slots.sh"
  miners="$(running_kit_miners "$repo/deploy/mainnet-miner" --all)" || {
    rc=$?
    echo "The running miners could not be identified. No stop was attempted. Check Docker access with docker ps and verify the installation folder." >&2
    exit "$rc"
  }
  if [ -n "$miners" ]; then
    ids=() slots=()
    while read -r id slot; do
      conf="$dir/dendra-miner.conf"
      [ "$slot" = 0 ] || conf="$dir/gpu/$slot/dendra-miner.conf"
      mounted="$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/data/config/dendra-miner.conf"}}{{.Source}}{{end}}{{end}}' "$id")"
      if [ "$mounted" != "$conf" ]; then
        echo "Container $id uses different miner settings. Check the installation folder with pwd and retry from the original clone." >&2
        exit 2
      fi
      ids+=("$id")
      slots+=("$slot")
    done <<< "$miners"
    for slot in "${slots[@]}"; do miner_stop_marker "$dir" "$slot" stop; done
    docker stop "${ids[@]}"
  fi
  # The web search goes with the miners. Its containers are removed, not stopped, and the miner's choice stays. It comes back at the
  # next daily visit, or with `search retry`, once a miner runs.
  bash "$repo/deploy/mainnet-miner/search.sh" "$dir" remove || exit
  exit 0
fi
[[ -x $dir/dendra-updater ]] || { echo "The installation is missing its release verifier at $dir/dendra-updater. Restore the signed installation and check ls -l $dir/dendra-updater." >&2; exit 2; }
expected="$(sed -n 's/^DENDRA_UPDATER_SHA256=//p' "$dir/.env")"
exec 5<"$dir/dendra-updater"
digest="$(sha256sum /proc/self/fd/5)"
[[ $expected =~ ^[0-9a-f]{64}$ && ${digest%% *} == "$expected" ]] || {
  # The app reads the first line as a whole, so it stays alone. The help follows.
  echo "The installed release verifier failed its checksum." >&2
  echo "A copy may be incomplete. Restore the verified release and check sha256sum $dir/dendra-updater." >&2
  exit 2
}
exec /proc/self/fd/5 mainnet-control "$repo" "$dir" "$action"
