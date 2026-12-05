#!/usr/bin/env bash
# One entry point for providers that mount a volume and expose an NVIDIA device.
set -euo pipefail
umask 077
refuse() { echo "[pod] $*" >&2; echo DENDRA_CLOUD_STATE=refused; exit 2; }
workspace=${DENDRA_WORKSPACE:-/workspace}
payout=${DENDRA_PAYOUT_ADDRESS:-}
[[ $payout =~ ^dendra1[023456789acdefghjklmnpqrstuvwxyz]{38}$ ]] ||
    refuse "Set DENDRA_PAYOUT_ADDRESS to an external public dendra1 address."
[[ $workspace = /* && $workspace != / ]] && mountpoint -q -- "$workspace" ||
    refuse "Attach the persistent volume at $workspace."
fs=$(stat -f -c %T -- "$workspace") || refuse "Cannot identify the workspace filesystem."
case $fs in
    ext2/ext3|xfs|btrfs) ;;
    tmpfs|ramfs|overlayfs|aufs) refuse "The workspace is on ephemeral storage." ;;
    *) refuse "The workspace must use a supported local filesystem (ext2/3/4, XFS or Btrfs)." ;;
esac
# Keep the former testnet identity in its own directory. Work keys are chain-specific.
store=$workspace/dendra-mainnet
if (( EUID == 0 )); then
    if mkdir -- "$store" 2>/dev/null; then chown 65532:65532 "$store"; fi
    [[ -d $store && ! -L $store && $(stat -c %u "$store") == 65532 ]] ||
        refuse "The data directory must belong to uid 65532."
    if [[ ! -e /data && ! -L /data ]]; then ln -s -- "$store" /data; fi
    [[ /data -ef $store ]] || refuse "/data already points to another directory."
    exec setpriv --reuid=65532 --regid=65532 --clear-groups --no-new-privs "$0"
fi
[[ /data -ef $store ]] || refuse "Start the image with its default user to attach the volume."
exec 9>/data/pod.lock
flock -n 9 || refuse "Another pod is using this identity."
mkdir -p /data/{keys,config,state,secrets,hw,engine/models}
pass=/data/secrets/keyring-passphrase
if [[ ! -e $pass ]]; then
    [[ ! -d /data/keys/cosmos/keyring-file ]] || refuse "Restore the passphrase with the keyring."
    tmp=$(mktemp /data/secrets/.pass.XXXXXX)
    od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > "$tmp"
    mv "$tmp" "$pass"
fi
export DENDRA_NETWORK=mainnet DENDRA_ENGINE_STORE=/data/engine DENDRA_ENGINE_MODELS_DIR=/data/engine
export DENDRA_EMBED_API_MODEL=nomic-embed-text
export OLLAMA_HOST=127.0.0.1:11434 OLLAMA_MODELS=/data/engine/models
export OLLAMA_NUM_PARALLEL=1 OLLAMA_KV_CACHE_TYPE=f16 OLLAMA_FLASH_ATTENTION=1 OLLAMA_KEEP_ALIVE=1h
export DENDRA_ENGINE_PARALLEL_SLOTS=$OLLAMA_NUM_PARALLEL DENDRA_ENGINE_KV_CACHE_TYPE=$OLLAMA_KV_CACHE_TYPE
export DENDRA_MODEL_ID=${DENDRA_MODEL_ID:-auto}
case $DENDRA_MODEL_ID in auto|text-8gb|text-12gb|text-24gb|text-32gb|text-48gb) ;; *) refuse "Unknown mainnet work model." ;; esac
write_config() {
    local conf
    conf=$(mktemp /data/config/.miner.XXXXXX)
    printf '%s\n' network=mainnet engine=http://127.0.0.1:11434 "models=$DENDRA_MODEL_ID" judge=off \
    "owner=$payout" "wallet=$payout" auto_stake=off > "$conf"
    mv "$conf" /data/config/dendra-miner.conf
}
write_config
# keys list validates the settings and signed network before any model download.
local_keys=$(dendra-miner keys list)
[[ $local_keys != *"\"$payout\""* ]] || refuse "The payout key is on this volume."
rm -f /tmp/dendra-pod-ready /data/state/status.json
if [[ $DENDRA_MODEL_ID == auto ]]; then
    # keys list has verified this declaration against the image's release signers.
    node=$(sed -n 's/^node=//p' /app/networks/mainnet.conf)
    [[ -n $node ]] || refuse "The signed mainnet declaration names no node."
    fit=$(dendra-miner fit --node "$node") || refuse "Cannot fit a registry model to this card."
    DENDRA_MODEL_ID=$(awk '$1 == "model" {print $2}' <<< "$fit")
    [[ $DENDRA_MODEL_ID =~ ^text-(8|12|24|32|48)gb$ ]] || refuse "No supported work model fits this GPU."
    write_config
fi
if command -v nvidia-smi >/dev/null; then
    cards=$(nvidia-smi --query-gpu=uuid --format=csv,noheader)
    [[ -n $cards && ( $cards != *$'\n'* || ${DENDRA_ALLOW_IDLE_GPUS:-0} == 1 ) ]] ||
        refuse "Expose one GPU, or set DENDRA_ALLOW_IDLE_GPUS=1."
fi
# The Go capacity sender validates this inventory before signing its report.
cloud_store_inventory(){
    local report count
    report=$(bash "$CLOUD_PROBE" --json "$2") || return 1
    count=$(python3 -Ic 'import json, sys
try:
    count = json.load(sys.stdin)["gpu_count"]
except (ValueError, KeyError, TypeError):
    sys.exit(1)
if type(count) is not int or count < 0:
    sys.exit(1)
print(count)' <<< "$report") || return 1
    if [[ $count == 0 ]] && command -v nvidia-smi >/dev/null && [[ -n $(nvidia-smi --query-gpu=name --format=csv,noheader) ]]; then
        return 1
    fi
    printf '%s\n' "$report" > "$1/capacity-inventory.json.new" &&
        mv -f "$1/capacity-inventory.json.new" "$1/capacity-inventory.json"
}
CLOUD_PROBE=/opt/dendra/hw_probe.sh
cloud_store_inventory /data/keys pod || echo "[pod] No usable capacity inventory." >&2

children=()
cloud_group_alive(){ # cloud_group_alive <pgid> -> 0 while a process of that group lives
  local f line rest st pp pg more
  for f in /proc/[0-9]*/stat; do
    IFS= read -r line 2>/dev/null < "$f" || continue
    rest="${line##*) }"
    read -r st pp pg more <<< "$rest"
    [ "$pg" = "$1" ] && [ "$st" != Z ] && return 0
  done
  return 1
}
stop() {
    local pid i alive
    trap - EXIT
    trap '' INT TERM HUP
    rm -f /tmp/dendra-pod-ready
    for pid in "${children[@]}"; do kill -TERM -- "-$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || true; done
    # Give every group time to release the volume, including descendants left
    # behind by a dead group leader. Bound shutdown even if a worker ignores TERM.
    for ((i=0; i<10; i++)); do
        alive=0
        for pid in "${children[@]}"; do
            if cloud_group_alive "$pid"; then alive=1; fi
        done
        (( alive )) || break
        sleep 1
    done
    for pid in "${children[@]}"; do kill -KILL -- "-$pid" 2>/dev/null || true; done
    wait || true
}
trap stop EXIT
trap 'echo DENDRA_CLOUD_STATE=stopped; exit 0' TERM INT HUP
echo "[pod] automatic update: not scheduled; redeploy this pod with the verified release digest and the same volume."
setsid python3 -EsB /opt/dendra/deploy/mainnet-miner/memtest_run.py --pod /data/hw/memory &
children+=("$!")
wait "${children[0]}" || echo "[pod] Card memory unread. Starting the engine." >&2
children=()
setsid ollama serve & children+=("$!")
for ((i=0; i<180; i++)); do
    kill -0 "${children[0]}" || exit 1
    if ollama list >/dev/null 2>&1; then break; fi
    sleep 1
done
ollama list >/dev/null || refuse "Ollama did not start."
setsid bash -eu /opt/dendra/model-init.sh & init=$!
children+=("$init")
wait -n -p ended || exit 1
[[ $ended == "$init" ]] || exit 1
children=("${children[0]}")
touch /tmp/dendra-pod-ready
setsid dendra-miner run --id pod & children+=("$!")
echo DENDRA_CLOUD_STATE=running
wait -n "${children[0]}" "$!" || true
echo "[pod] Ollama or the miner stopped. Check the rental in the provider console." >&2
echo DENDRA_CLOUD_STATE=died
exit 1
