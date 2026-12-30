#!/usr/bin/env bash
# One entry point for providers that mount a volume and expose an NVIDIA device.
set -euo pipefail
umask 077
refuse() { echo "[pod] $*" >&2; echo DENDRA_CLOUD_STATE=refused; exit 2; }
case "${DENDRA_NETWORK-}" in
    ""|mainnet) ;;
    *) refuse "Use DENDRA_NETWORK=mainnet." ;;
esac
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
# Keep work keys separate from any earlier installation on this volume.
store=$workspace/dendra-mainnet
# The web search is three programs, each with a user of its own, so root starts it (chain/cmd/dendra-miner/internal/searcher/podtool).
# Of this environment it gets its two settings and no more. It watches this script and ends with it, and nothing here waits for it.
web_search() {
    local image
    image=$(sed -n 's/^x-search-tool-image:.*:-\(.*\)}"$/\1/p' /opt/dendra/model-compose.yml 2>/dev/null) || image=""
    exec env -i PATH="$PATH" GOMAXPROCS=4 dendra-miner search-pod --choice "${DENDRA_WEB_SEARCH:-on}" \
        --machines "${DENDRA_WEB_SEARCH_MACHINES:-}" --image "$image" --state "$workspace/dendra-mainnet-search"
}
if (( EUID == 0 )); then
    if mkdir -- "$store" 2>/dev/null; then chown 65532:65532 "$store"; fi
    [[ -d $store && ! -L $store && $(stat -c %u "$store") == 65532 ]] ||
        refuse "The data directory must belong to uid 65532."
    if [[ ! -e /data && ! -L /data ]]; then ln -s -- "$store" /data; fi
    [[ /data -ef $store ]] || refuse "/data already points to another directory."
    exec 8> >(web_search) || echo "[pod] Web search: not started, this pod gives no pipe to a program." >&2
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
export DENDRA_HW_DIR=/data/hw
unset DENDRA_GPU_UUID
reader_env=(env -i DENDRA_NETWORK=mainnet PATH="$PATH" LD_LIBRARY_PATH="${LD_LIBRARY_PATH:-}" GOMAXPROCS="${GOMAXPROCS:-4}"
    DENDRA_INVENTORY_CLOUD_POD=yes DENDRA_INVENTORY_IMAGE="${DENDRA_INVENTORY_IMAGE:-}")

cloud_work_model(){
    if [[ -v DENDRA_MODEL_ID ]]; then
        echo "[pod] The kit selects the mainnet work model from the cards and ignores DENDRA_MODEL_ID." >&2
    fi
    local -a options=()
    local installed
    if [[ -f /data/config/dendra-miner.conf ]]; then
        installed="$(sed -n 's/^models=//p' /data/config/dendra-miner.conf)"
        [[ $installed != text-8gb && $installed != text-12gb ]] || options+=(--installed-small "$installed")
    else options+=(--first-install); fi
    DENDRA_MODEL_ID=$("${reader_env[@]}" DENDRA_HW_CARDS=gpu DENDRA_HW_HOST_CONTAINER=1 dendra-miner \
        probe --hw --once --out "$DENDRA_HW_DIR" --work-model "${options[@]}") ||
        refuse "Cannot select a work model from the visible cards. Check the NVIDIA driver and restart the pod."
    export DENDRA_MODEL_ID DENDRA_INIT_MODEL="$DENDRA_MODEL_ID" DENDRA_CARD_CHOICE="$DENDRA_HW_DIR/work-model.pull"
}
cloud_work_model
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
if command -v nvidia-smi >/dev/null; then
    cards=$(nvidia-smi --query-gpu=uuid --format=csv,noheader)
    [[ -n $cards && ( $cards != *$'\n'* || ${DENDRA_ALLOW_IDLE_GPUS:-0} == 1 ) ]] ||
        refuse "Expose one GPU, or set DENDRA_ALLOW_IDLE_GPUS=1."
fi
# The search waits for the work model: it starts nothing when no model of the pod may search. Started without root, it says so.
if [[ -e /proc/self/fd/8 ]]; then ( echo "$DENDRA_MODEL_ID" >&8 ) 2>/dev/null || true
else ( web_search <<< "$DENDRA_MODEL_ID" ) || true; fi
exec 8>&-
# The miner looks for the search where the image of the kit has it.
mkdir -p /data/search && ln -sfn /run/dendra-search/ask /data/search/ask || true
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
  local f line rest st pg
  for f in /proc/[0-9]*/stat; do
    IFS= read -r line 2>/dev/null < "$f" || continue
    rest="${line##*) }"
    read -r st _ pg _ <<< "$rest"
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
OLLAMA_NOPRUNE=1 setsid ollama serve & children+=("$!")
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
"${reader_env[@]}" DENDRA_HW_CARDS=gpu DENDRA_HW_HOST_CONTAINER=1 setsid dendra-miner probe --hw --out "$DENDRA_HW_DIR" &
children+=("$!")
touch /tmp/dendra-pod-ready
setsid dendra-miner run --id pod & children+=("$!")
echo DENDRA_CLOUD_STATE=running
wait -n "${children[0]}" "$!" || true
echo "[pod] Ollama or the miner stopped. Check the rental in the provider console." >&2
echo DENDRA_CLOUD_STATE=died
exit 1
