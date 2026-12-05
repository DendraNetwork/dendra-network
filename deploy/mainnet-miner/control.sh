#!/usr/bin/env bash
# Run the controls of an installed mainnet miner from its release clone.
set -eu
usage(){ echo "usage: control.sh [--dir installation-root] watch | judge on | judge off" >&2; exit 2; }
root="${HOME:?}/dendra-miner"
if [[ ${1:-} == --dir ]]; then
  [[ $# -ge 3 && -n $2 ]] || usage
  root="$2"
  shift 2
fi
case "${1:-}" in
  watch|replay-pin) [[ $# == 1 ]] || usage; action="$1" ;;
  judge) [[ $# == 2 && ( $2 == on || $2 == off ) ]] || usage; action="judge-$2" ;;
  *) usage ;;
esac
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
chain="$(sed -n 's/^chain_id=//p' "$repo/deploy/networks/mainnet.conf")"
[[ $chain =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || { echo "Unreadable mainnet chain ID." >&2; exit 2; }
dir="$(cd "$root/$chain" && pwd -P)"
[[ -x $dir/dendra-updater ]] || { echo "The installation is missing its release verifier at $dir/dendra-updater." >&2; exit 2; }
expected="$(sed -n 's/^DENDRA_UPDATER_SHA256=//p' "$dir/.env")"
exec 5<"$dir/dendra-updater"
digest="$(sha256sum /proc/self/fd/5)"
[[ $expected =~ ^[0-9a-f]{64}$ && ${digest%% *} == "$expected" ]] || { echo "The installed release verifier failed its checksum." >&2; exit 2; }
exec /proc/self/fd/5 mainnet-control "$repo" "$dir" "$action"
