#!/usr/bin/env bash
# Start a mainnet validator node and print the steps for bonding it.
# Usage: bash deploy/join.sh --network mainnet --validator [--statesync]

set -u
JOIN_ARGS_ORIG=("$@")
ROLE=miner; DRY_RUN=0; OWN_NODE=1
JUDGE=0; NO_JUDGE=0; AUTO_UPDATE="${DENDRA_AUTO_UPDATE:-}"
GPUS_SPEC=""; REASSIGN=""; PLAN_ONLY=0; PLAIN_KEYS=0; PAYOUT_ADDRESS=""; OWNER_ADDRESS=""
SYNC_CHOICE=""
ACCEPT_NEW_SIGNERS=0
AFTER_UPGRADE=""; AFTER_UPGRADE_SWITCH=0; AFTER_UPGRADE_HALT_WHY=""; AFTER_UPGRADE_WOKEN=0; AFTER_UPGRADE_ACCEPTED=0
NETWORK_OPT=""
SITE_BASE="https://dendranetwork.com"
site_url(){
  case "$1" in
    need)     printf '%s/miner/#need' "$SITE_BASE" ;;
    judge)    printf '%s/miner/#judge' "$SITE_BASE" ;;
    install)  printf '%s/miner/#install' "$SITE_BASE" ;;
    update)   printf '%s/update/#update' "$SITE_BASE" ;;
    deadline) printf '%s/update/#deadline' "$SITE_BASE" ;;
    upgrade)  printf '%s/docs/#upgrade-window' "$SITE_BASE" ;;
    sync)     printf '%s/node/#check' "$SITE_BASE" ;;
    node)     printf '%s/node/#help' "$SITE_BASE" ;;
    help)     printf '%s/miner/#help' "$SITE_BASE" ;;
  esac
}
site_topic(){
  case "$*" in
    *upgrade*|*"network rules"*|*AppHash*) printf upgrade ;;
    *KIT_MIN*|*KIT_DEADLINE*|*deadline*) printf deadline ;;
    *RELEASE_SIGNERS*|*"release tag"*|*kit_update*|*"--ref"*|*"git pull"*|*kit-before-update*) printf update ;;
    *"state-sync"*|*"state sync"*|*STATESYNC*|*"Consensus fork"*|*"waiting for the sync"*|*"sync wait"*) printf sync ;;
    *"compose up failed for the node"*) printf node ;;
    *"compose up"*) printf help ;;
    *"a node"*|*"node kit"*|*"the node"*|*NODE_*|*GENESIS_URL*) printf node ;;
    *[Jj]udge*) printf judge ;;
    *GPU*|*gpu*|*NVIDIA*|*nvidia*|*[Cc]ard*|*"--reassign"*|*[Ss]lot*|*RAM*|*disk*|*hw_probe*) printf need ;;
    *docker*|*Docker*|*compose*|*sudo*) printf install ;;
    *) printf help ;;
  esac
}
refusal_link(){
  if [ "$#" = 2 ]; then
    printf '[join] %s (%s).\n' "$2" "$(site_url "$1")" >&2
    return
  fi
  printf '[join] More: %s\n' "$(site_url "$1")" >&2
}
while [ $# -gt 0 ]; do case "$1" in
  --dry-run) DRY_RUN=1; shift;;
  --validator) ROLE=validator; shift;;
  --miner) ROLE=miner; shift;;
  --own-node) OWN_NODE=1; shift;;
  --remote-rpc|--no-node) OWN_NODE=0; shift;;
  --reset-judge-settings|--payout-lock) shift;;
  --id) [ "$#" -ge 2 ] || { echo "[join] --id needs a name"; refusal_link help; exit 2; }; shift 2;;
  --judge) JUDGE=1; shift;;
  --no-judge) NO_JUDGE=1; shift;;
  --auto-update) AUTO_UPDATE=1; shift;;
  --no-auto-update) AUTO_UPDATE=0; shift;;
  --gpus) GPUS_SPEC="${2:-}"; [ -n "$GPUS_SPEC" ] || { echo "[join] --gpus needs a value: all, card indices (0,2) or card UUIDs. Nothing was changed."; refusal_link need; exit 2; }; shift 2;;
  --plan) PLAN_ONLY=1; shift;;
  --reassign) REASSIGN="${2:-}"; [ -n "$REASSIGN" ] || { echo "[join] --reassign needs <slot>=<card index or UUID>. Nothing was changed."; refusal_link need; exit 2; }; shift 2;;
  --plain-keys) PLAIN_KEYS=1; shift;;
  --payout-address) PAYOUT_ADDRESS="${2:-}"; [ -n "$PAYOUT_ADDRESS" ] || { echo "[join] --payout-address needs an address (dendra1...)"; refusal_link help; exit 2; }; shift 2;;
  --owner) OWNER_ADDRESS="${2:-}"; [ -n "$OWNER_ADDRESS" ] || { echo "[join] --owner needs an address (dendra1...)"; refusal_link help; exit 2; }; shift 2;;
  --network)
    NETWORK_OPT="${2:-}"
    [ -n "$NETWORK_OPT" ] || { echo "[join] --network needs the name of a network: mainnet. Nothing was changed."; refusal_link install; exit 2; }
    if [ "$NETWORK_OPT" != mainnet ]; then
      refusal_link node "The value given to --network (${#NETWORK_OPT} characters) is not mainnet, the only network this file joins. Nothing was changed. Run bash deploy/join.sh --network mainnet --validator"
      exit 2
    fi
    shift 2;;
  --accept-new-signers) ACCEPT_NEW_SIGNERS=1; shift;;
  --after-upgrade) AFTER_UPGRADE="${2:-}"; [ -n "$AFTER_UPGRADE" ] || { echo "[join] --after-upgrade needs the name of the upgrade plan. Nothing was changed."; refusal_link upgrade; exit 2; }; shift 2;;
  --replay) SYNC_CHOICE=replay; shift;;
  # --replay wins in either order: a later --statesync does not undo it (a replay needs no trust point).
  --statesync) [ "$SYNC_CHOICE" = replay ] || SYNC_CHOICE=statesync; shift;;
  -h|--help)
    echo "Usage: bash deploy/join.sh --network mainnet --validator [--dry-run]"
    echo "       --validator   start a full node and print the steps for bonding and anchoring a VRF key"
    echo "       --dry-run     show the steps without contacting the network or changing any files"
    echo "       --replay      a new node replays every block from the genesis instead of starting from a snapshot"
    echo "       --statesync   start a new validator node from a snapshot when a peer offers one (--replay wins)"
    echo "                     A new node of this tree replays nothing below the height where the network applied one of"
    echo "                     its upgrade plans: there a replay is refused, and a state sync needs network-info.txt to"
    echo "                     publish a snapshot past that height (STATESYNC_TRUST_HEIGHT)"
    echo "       --network <name>  the network this clone joins, declared in deploy/networks/<name>.conf; without it, the"
    echo "                     one this clone recorded, else the declared mainnet;"
    echo "                     one clone joins one network"
    echo "       --remote-rpc  check the upgrade plan through the chain RPC (DENDRA_NODE). Requires a verified genesis."
    echo "       --accept-new-signers  accept a docker/RELEASE_SIGNERS that differs from the one this kit recorded (prints its fingerprints);"
    echo "                             a gesture of this run only, never written into the recorded re-run the automatic update replays"
    echo "       --after-upgrade <plan>  the join after the governed upgrade <plan> (node_upgrade_watch.sh runs it): a tree one upgrade"
    echo "                             ahead of network-info.txt is accepted only when this kit's node (under --remote-rpc,"
    echo "                             the chain RPC it reads) answers that plan applied with a height. The recorded re-run keeps"
    echo "                             it only while network-info.txt still declares the rules before this tree's."
    echo "                             A node of this kit that the chain confirms at that plan's halt is first started on this"
    echo "                             tree's node image (the gesture of a kit whose automatic update is off, a HiveOS rig)"
    exit 0;;
  *) echo "[join] unknown arg: $1 (see --help)"; refusal_link install; exit 2;;
esac; done
if [ "$JUDGE" = 1 ] && [ "$NO_JUDGE" = 1 ]; then
  printf '[join] --judge and --no-judge together: pick one. Nothing was changed.\n' >&2; refusal_link judge; exit 2
fi
case "$AUTO_UPDATE" in ""|0|1) : ;; *) printf '[join] DENDRA_AUTO_UPDATE=%s is neither 0 nor 1. Nothing was changed.\n' "$AUTO_UPDATE" >&2; refusal_link update; exit 2 ;; esac
GPUS_SPEC_RE='^(all|[0-9]+(,[0-9]+)*|GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*)$'
REASSIGN_RE='^(0|[1-9][0-9]*)=([0-9]+|GPU-[0-9a-f-]+)$'
if [ -n "$GPUS_SPEC" ]; then
  [[ $GPUS_SPEC =~ $GPUS_SPEC_RE ]] \
    || { printf '[join] --gpus %s is not all, a list of card indices (0,2) or a list of card UUIDs (GPU-...). Nothing was changed.\n' "$GPUS_SPEC" >&2; refusal_link need; exit 2; }
  [ "$ROLE" = miner ] || { printf '[join] --gpus applies to a miner (one identity per card), not to --%s. Nothing was changed.\n' "$ROLE" >&2; refusal_link need; exit 2; }
fi
if [ -n "$AFTER_UPGRADE" ] && ! [[ $AFTER_UPGRADE =~ ^[A-Za-z0-9._-]{1,128}$ ]]; then
  printf '[join] --after-upgrade %s is not the name of an upgrade plan (letters, digits and . _ -). Nothing was changed.\n' "$AFTER_UPGRADE" >&2; refusal_link upgrade; exit 2
fi
if [ -n "$REASSIGN" ]; then
  [[ $REASSIGN =~ $REASSIGN_RE ]] \
    || { printf '[join] --reassign %s is not <slot>=<card index or UUID>. Nothing was changed.\n' "$REASSIGN" >&2; refusal_link need; exit 2; }
fi
if [ "$PLAN_ONLY" = 1 ] && [ "$ROLE" != miner ]; then
  printf '[join] --plan describes a miner'"'"'s cards and identities, not --%s. Nothing was changed.\n' "$ROLE" >&2; refusal_link need; exit 2
fi
if [ "${DENDRA_JOIN_LIB:-0}" != 1 ] && [ "$ROLE" != validator ]; then
  option=--miner
  [ "$JUDGE" != 1 ] || option=--judge
  refusal_link install "To install a miner, run bash deploy/install.sh --network mainnet --owner ADDRESS $option with your wallet address"
  exit 2
fi
SELF="$(cd "$(dirname "$0")" 2>/dev/null && pwd)"
REPO="$(cd "$SELF/.." 2>/dev/null && pwd)"
# A piped command has no script path. Search upward from its working directory in that case.
join_repo_root(){ [ -r "$1/deploy/join.sh" ] || [ -d "$1/deploy/node-kit" ]; }
if [ -n "${DENDRA_REPO:-}" ] && join_repo_root "$DENDRA_REPO"; then
  REPO="$DENDRA_REPO"
elif ! join_repo_root "$REPO"; then
  _d="$PWD"
  while [ "$_d" != "/" ] && [ -n "$_d" ]; do
    if join_repo_root "$_d"; then REPO="$_d"; break; fi
    _d="$(dirname "$_d")"
  done
fi
join_repo_root "$REPO" || { echo "[join] FATAL: repository root not found (try: export DENDRA_REPO=/path/to/Dendra)"; refusal_link install; exit 1; }
NODE_KIT="$REPO/deploy/node-kit"
# A clone can carry settings and cron jobs written by an earlier installer.
MINER_KIT="$REPO/deploy/testnet-miner"
say(){ printf '%s\n' "$*"; }
die(){ printf '[join] FATAL: %s\n' "$*" >&2; refusal_link "$(site_topic "$*")"; exit 1; }
warn(){ printf '[join] WARN: %s\n' "$*"; }

node_settings_file(){
  local current="$NODE_KIT/.env" legacy="$REPO/deploy/testnet-node/.env"
  if [ "$current" != "$legacy" ] && [ ! -e "$current" ] && [ ! -L "$current" ] &&
     { [ -e "$legacy" ] || [ -L "$legacy" ]; }; then
    printf '%s\n' "$legacy"
  else
    printf '%s\n' "$current"
  fi
}

# Verify the old settings in place, then copy them before Compose reads the new directory.
migrate_node_settings(){
  local source target="$NODE_KIT/.env" draft
  source="$(node_settings_file)"
  [ "$source" != "$target" ] || return 0
  [ -f "$source" ] && [ -r "$source" ] || return 1
  draft="$(mktemp "$NODE_KIT/.env.migrate.XXXXXX")" || return 1
  if ! cat -- "$source" > "$draft" || ! ln -T -- "$draft" "$target"; then
    rm -f -- "$draft"
    return 1
  fi
  rm -f -- "$draft"
  say "  [i] Copied node settings from $source to $target."
}
recorded_network(){
  local v settings
  settings="$(node_settings_file)"
  if [ -e "$settings" ] || [ -L "$settings" ]; then
    [ -f "$settings" ] && [ -r "$settings" ] || return 1
    v="$(sed -n 's/^DENDRA_NETWORK=//p' "$settings")" || return 1
    v="$(printf '%s\n' "$v" | tail -1 | tr -d '\r[:space:]')"
    printf '%s' "${v:-testnet}"; return 0
  fi
  if [ -e "$REPO/deploy/testnet-miner/.env" ] || [ -L "$REPO/deploy/testnet-miner/.env" ]; then
    printf testnet
  fi
  return 0
}

resolve_network(){
  local rec why record lib="$REPO/deploy/networks/declaration.sh"
  rec="$(recorded_network)" || {
    printf '[join] Cannot read node settings in %s. Nothing was changed.\n' "$(node_settings_file)" >&2
    refusal_link install; exit 2
  }
  NETWORK=""
  if [ -n "$NETWORK_OPT" ]; then
    NETWORK="$NETWORK_OPT"; NETWORK_FROM=option
    if [ -n "$rec" ] && [ "$rec" != "$NETWORK" ]; then
      record="$(node_settings_file)"
      [ -e "$record" ] || record="$REPO/deploy/testnet-miner/.env"
      printf '[join] --network %s refused: the kits of this clone joined network %s (%s). One clone joins one network: its .env files, its compose projects and its node volume are that network'"'"'s. Join %s from another clone (bash deploy/install.sh --network %s puts it in a directory of its own). Nothing was changed.\n' \
        "$NETWORK" "$rec" "$record" "$NETWORK" "$NETWORK" >&2
      refusal_link install; exit 2
    fi
  elif [ -n "$rec" ]; then
    NETWORK="$rec"; NETWORK_FROM=recorded
  fi
  if [ ! -r "$lib" ]; then
    printf '[join] the reader of the network declarations (%s) is missing from this clone. Nothing was changed.\n' "$lib" >&2
    refusal_link install; exit 2
  fi
  # shellcheck source=deploy/networks/declaration.sh
  . "$lib"
  if [ -z "$NETWORK" ]; then
    NETWORK_FROM=default
    NETWORK=mainnet
  fi
  [ "$NETWORK" = mainnet ] || { refusal_link node "The network is $NETWORK (read from: $NETWORK_FROM), and only mainnet can be joined. Nothing was changed. Use a separate mainnet clone and run bash deploy/join.sh --network mainnet --validator"; exit 2; }
  why="$(network_declaration "$REPO/deploy/networks" "$NETWORK")" \
    || { printf '[join] network %s refused: %s. Nothing was changed.\n' "$NETWORK" "$why" >&2; refusal_link install; exit 2; }
  # Read again in this shell: the subshell above only judged.
  network_declaration "$REPO/deploy/networks" "$NETWORK" >/dev/null
  # D_chain_id is set by network_declaration, from the file sourced above.
  # shellcheck disable=SC2154
  JOIN_CHAIN_ID="$D_chain_id"
  say "[join] network $NETWORK ($NETWORK_FROM): chain id $JOIN_CHAIN_ID, declared in deploy/networks/$NETWORK.conf"
  if [ -z "${DENDRA_PROJECT:-}" ]; then
    DENDRA_PROJECT="$(sed -n 's/^DENDRA_PROJECT=//p' "$(node_settings_file)" 2>/dev/null | tail -1 | tr -d '\r[:space:]')"
    DENDRA_PROJECT="${DENDRA_PROJECT:-dendra-node-$NETWORK}"
    export DENDRA_PROJECT
  fi
  return 0
}
NETWORK=""; NETWORK_FROM=""; JOIN_CHAIN_ID="${JOIN_CHAIN_ID:-}"
# check_network_chain_id -> the CHAIN_ID this run was given (network-info.txt, or the environment) is the chain id
# the network's declaration names. CHAIN_ID travels in the same plain-HTTP file as the genesis: a config URL that
# serves another chain is the mixing this option exists to prevent, refused before any .env is written. The one
# named opt-out is DENDRA_ALLOW_UNVERIFIED_GENESIS=1, for a network the operator already trusts (a private
# rehearsal), and the script says so. An empty CHAIN_ID compares nothing here: the node kit refuses to start without one.
check_network_chain_id(){
  # JOIN_CHAIN_ID is empty only in library mode, where no network is resolved and no role runs.
  [ -n "${JOIN_CHAIN_ID:-}" ] || return 0
  [ -n "${CHAIN_ID:-}" ] || return 0
  [ "$CHAIN_ID" = "$JOIN_CHAIN_ID" ] && return 0
  if [ "${DENDRA_ALLOW_UNVERIFIED_GENESIS:-0}" = "1" ]; then
    warn "the config names chain '$CHAIN_ID' and network $NETWORK declares '$JOIN_CHAIN_ID' + DENDRA_ALLOW_UNVERIFIED_GENESIS=1 -> joining a chain this clone does not declare (trusted network only)."
    return 0
  fi
  printf '[join] the config names chain %s, and network %s declares %s (deploy/networks/%s.conf): this config URL serves another network. Check CONFIG_URL, or name the network it serves (--network). Nothing was changed.\n' \
    "$CHAIN_ID" "$NETWORK" "$JOIN_CHAIN_ID" "$NETWORK" >&2
  refusal_link install; exit 2
}
# Older validator commands can carry miner flags. Keep the checks before any node action.
payout_address_check(){
  local svc="$REPO/deploy/hiveos/dendra"
  [ -r "$svc/payout.py" ] || { echo "the address check (payout.py) is not in this clone"; return 3; }
  command -v python3 >/dev/null 2>&1 || { echo "python3 is required to verify the address checksum, and this host has none"; return 3; }
  ( cd "$svc" && python3 -IB -c '
import sys
sys.path.insert(0, ".")
try:
    from payout import payable_address
except Exception as e:
    print("the address check could not be loaded: " + type(e).__name__)
    sys.exit(3)
why = payable_address(sys.argv[1])
print(why)
sys.exit(1 if why else 0)' "$1" 2>/dev/null )
}
miner_secrets_dir(){
  local d="${DENDRA_SECRETS_DIR:-}"
  if [ -z "$d" ] && [ -f "$MINER_KIT/.env" ]; then
    d="$(sed -n 's/^DENDRA_SECRETS_DIR=//p' "$MINER_KIT/.env" 2>/dev/null | head -1 | tr -d '\r')"
  fi
  printf '%s' "${d:-${XDG_CONFIG_HOME:-$HOME/.config}/dendra/miner-secrets}"
}
if [ -n "$PAYOUT_ADDRESS" ]; then
  _pwhy="$(payout_address_check "$PAYOUT_ADDRESS")"; _prc=$?
  case "$_prc" in
    0) PAYOUT_ADDRESS="$(printf '%s' "$PAYOUT_ADDRESS" | tr 'A-Z' 'a-z')"
       say "[join] payout address $PAYOUT_ADDRESS: checksum verified, payable" ;;
    1) printf '[join] --payout-address %s is refused: %s. Nothing was changed.\n' "$PAYOUT_ADDRESS" "${_pwhy:-not a payable address}" >&2
       refusal_link help; exit 2 ;;
    *) printf '[join] --payout-address %s cannot be verified on this host: %s. Nothing was changed. Declare it later from the Dendra application, or install python3 and run this again.\n' "$PAYOUT_ADDRESS" "${_pwhy:-unknown}" >&2
       refusal_link help; exit 2 ;;
  esac
fi
if [ -n "$OWNER_ADDRESS" ]; then
  printf '[join] --owner applies to a miner, not to --%s. Nothing was changed.\n' "$ROLE" >&2; refusal_link help; exit 2
fi
if [ "$PLAIN_KEYS" = 1 ] && [ -e "$(miner_secrets_dir)/keyring-passphrase" ]; then
  printf '[join] --plain-keys refused: %s exists, so the keyring of this miner may already be encrypted with it, and unencrypted keys would be a keyring it cannot open. Nothing was changed. To keep a miner unencrypted, start from a new volume.\n' "$(miner_secrets_dir)/keyring-passphrase" >&2
  refusal_link help; exit 2
fi
if [ "${DENDRA_JOIN_LIB:-0}" != 1 ]; then
  resolve_network
  gas_price_form "$D_min_gas_price" || die "Restore min_gas_price in deploy/networks/$NETWORK.conf."
  export DENDRA_MIN_GAS_PRICES="$D_min_gas_price"
  CONFIG_URL=${CONFIG_URL:-$D_config_url}
  if [ "$DRY_RUN" = 1 ]; then
    say "Check the genesis, network rules and release signers, then sync the node in $NODE_KIT (${SYNC_CHOICE:-replay})."
    say "Show the bond instructions for bash deploy/bond_validator.sh and schedule the validator health watch."
    exit 0
  fi
fi

NET_INFO_LOADED=0; NET_SNAPSHOT_HEIGHT=""
_load_config_url(){ # _load_config_url <url>
  local url="$1" tmp; tmp="$(mktemp)"
  if ! curl -fsSL "$url" -o "$tmp"; then
    rm -f "$tmp"
    die "CONFIG_URL unreachable: $url"
  fi
  local k v line
  while IFS= read -r line; do
    case "$line" in \#*|"") continue;; esac
    k="${line%%=*}"; v="${line#*=}"
    case "$k" in
      CHAIN_ID|GENESIS_URL|GENESIS_SHA256|SEEDS|PERSISTENT_PEERS|DENDRA_NODE|DENDRA_RELAY|FAUCET|EXPLORER_URL|DENDRA_CAPACITY_URL|DENDRA_FINAL_SEASON_URL|CONSENSUS_EPOCH|CONSENSUS_EPOCH_PROVEN|KIT_VERSION|KIT_MIN|KIT_DEADLINE)
        # value must be a plain URL / host:port / node-id / hex: no shell metacharacters, no spaces
        case "$v" in
          *[!A-Za-z0-9:/._@,-]*) warn "config: value for $k rejected (invalid characters) — ignored"; continue;;
        esac
        export "$k=$v";;
      # The state-sync trust point, where a new node's trust begins, does not come from this file either.
      # A light client starts from the trusted hash, not from the genesis, so a trust point read from this
      # plain-HTTP file let whoever sits on the path hand a new node their own chain, bypassing the
      # genesis pinned in docker/GENESIS_SHA256. It is derived instead, at every join, over TLS, from the
      # servers docker/STATESYNC_RPC names in the clone (statesync_trust_point). Reported when a value is
      # served, so an operator who still publishes these keys learns that they no longer do anything.
      # Its height alone is kept, as the network's word that a snapshot exists at that block: after a governed
      # upgrade a new node of this tree starts only from a snapshot past it (snapshot_past_upgrade). A forged
      # height can only make that node try a state sync that its trust point still verifies, or refuse.
      STATESYNC_RPC|STATESYNC_TRUST_HEIGHT|STATESYNC_TRUST_HASH)
        [ "$k" = STATESYNC_TRUST_HEIGHT ] && NET_SNAPSHOT_HEIGHT="$v"
        [ -z "$v" ] || say "  [i] config: $k served by CONFIG_URL is ignored: the state-sync trust point is derived over TLS from docker/STATESYNC_RPC in your clone";;

      DENDRA_NODE_IMAGE) say "  [i] config: DENDRA_NODE_IMAGE served by CONFIG_URL is ignored: the node image is pinned by docker/NODE_IMAGE in your clone";;
      *) : ;;  # unknown key = ignored (no execution of remote content)
    esac
  done < "$tmp"
  rm -f "$tmp"
  NET_INFO_LOADED=1
  say "[join] config loaded from CONFIG_URL (${DENDRA_NODE:-?} / ${DENDRA_RELAY:-?} / ${FAUCET:-?})"
}
if [ -n "${CONFIG_URL:-}" ]; then
  _load_config_url "$CONFIG_URL"
elif [ -f "$(node_settings_file)" ]; then
  say "[join] config from $(node_settings_file)"
fi
# The chain the config names is the chain the network's declaration names (check_network_chain_id), before
# anything below reads the config. Library mode resolves no network (see resolve_network).
[ "${DENDRA_JOIN_LIB:-0}" = 1 ] || check_network_chain_id

# A pinned installation can have recorded its own update instructions in the old kit.
if [ -z "${DENDRA_UPDATE_HINT:-}" ] && [ -f "$MINER_KIT/.env" ]; then
  _uh="$(sed -n 's/^DENDRA_KIT_UPDATE_HINT=//p' "$MINER_KIT/.env" 2>/dev/null | head -1 | tr -d '\r')"
  if [ -n "$_uh" ] && [ -z "$(printf '%s' "$_uh" | LC_ALL=C tr -d 'A-Za-z0-9 :/._~%?=+@,;&()-')" ]; then
    DENDRA_UPDATE_HINT="$_uh"; say "[join] update instruction of this copy read from $MINER_KIT/.env (DENDRA_KIT_UPDATE_HINT): $_uh"
  elif [ -n "$_uh" ]; then
    warn "DENDRA_KIT_UPDATE_HINT in $MINER_KIT/.env holds a character join.sh does not write: ignored (the update instruction is the git one of a clone)."
  fi
fi

check_prereqs(){
  say "== [join] pre-flight =="
  # Docker + compose v2
  if ! docker compose version >/dev/null 2>&1; then
    say "  [FAIL] Docker/Compose v2 missing -> https://docs.docker.com/engine/install/"
    # No Docker-free fallback is shipped, and none is named: a file outside the published repository
    # would send the reader to a dead end. Docker Compose v2 is a hard prerequisite
    # here, and the message says so.
    say "       Docker Compose v2 is a requirement of this kit: there is no Docker-free path in this repository."
    refusal_link install
    exit 1
  fi
  say "  [OK] docker compose"
  [ -r "$NODE_KIT/docker-compose.yml" ] || die "the node kit is missing $NODE_KIT/docker-compose.yml"
  [ -n "${GENESIS_URL:-}" ] || [ -f "$(node_settings_file)" ] \
    || die "missing config: provide CONFIG_URL=<network-info.txt> (GENESIS_URL/SHA256/SEEDS) or fill $NODE_KIT/.env"
  local freeg
  freeg=$(df -BG --output=avail "$REPO" 2>/dev/null | tail -1 | tr -dc '0-9')
  [ -n "$freeg" ] && [ "$freeg" -lt 10 ] 2>/dev/null && warn "free disk ${freeg}G under the clone: the images and the chain state -> plan for >=10-15 GB."
  if [ -n "${DENDRA_NODE:-}" ]; then
    local rpc_http="${DENDRA_NODE/tcp:\/\//http://}"
    if curl -fsS -m 8 "$rpc_http/status" >/dev/null 2>&1; then
      say "  [OK] public RPC reachable ($DENDRA_NODE)"
    else
      warn "RPC $DENDRA_NODE unreachable (the node will use SEEDS to sync)."
    fi
  fi
}

tree_at(){
  local top here t=""
  top="$(git -C "$REPO" rev-parse --show-toplevel 2>/dev/null)"; here="$(cd "$REPO" 2>/dev/null && pwd -P)"
  if [ -n "$top" ] && [ "$top" = "$here" ]; then
    t="$(git -C "$REPO" tag --points-at HEAD 2>/dev/null | grep -E '^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$' | sort -rV | head -1)"
  fi
  if [ -n "$t" ]; then printf 'at %s' "$t"; else printf 'not at a release tag'; fi
}
verify_consensus_epoch(){
  local mine theirs f="$REPO/docker/CONSENSUS_EPOCH"
  mine="$(head -1 "$f" 2>/dev/null | tr -dc 0-9)"
  theirs="$(printf '%s' "${CONSENSUS_EPOCH:-}" | tr -dc 0-9)"
  if [ -z "$mine" ]; then
    warn "docker/CONSENSUS_EPOCH unreadable in this tree -> cannot tell whether your build matches the network."
    return 0
  fi
  if [ -z "$theirs" ]; then
    warn "this network does not declare its network rules (CONSENSUS_EPOCH), so whether your tree matches them is not checked."
    say  "       Your tree is $(tree_at). If the operator runs other rules, your node will sync"
    say  "       normally and then stop on an AppHash mismatch at the first transaction that exercises"
    say  "       the difference — which looks like a network problem and is not one."
    say  "       Ask the operator to add CONSENSUS_EPOCH= to the file named by CONFIG_URL."
    return 0
  fi
  if [ "$mine" = "$theirs" ]; then
    # Matching the declaration is not matching the chain. The number in the config file is written by
    # the operator's publisher; unless it also says where it read it, an agreement here only proves
    # that two trees carry the same digit. `CONSENSUS_EPOCH_PROVEN=1` means the publisher took it from
    # the marker written after the chain was actually brought up; anything else means it took it from
    # the operator's tree, which can sit ahead of what is deployed.
    if [ "${CONSENSUS_EPOCH_PROVEN:-}" = "1" ]; then
      say "  [OK] network rules — your tree takes the same state transitions as this network,"
      say "       and the network declares these rules from the chain it actually deployed."
    else
      say "  [OK] network rules — your tree matches what this network declares."
      warn "the network does not certify where that declaration came from: it may be the operator's tree"
      say  "       rather than the chain that is running. If they differ, your node syncs and then halts"
      say  "       on an AppHash mismatch. Ask the operator to publish with CONSENSUS_EPOCH_PROVEN=1."
    fi
    return 0
  fi
  # After a governed upgrade the network's file declares the old epoch until its operator republishes it.
  if [ -n "${AFTER_UPGRADE:-}" ] && after_upgrade_applied "$mine" "$theirs"; then AFTER_UPGRADE_ACCEPTED=1; return 0; fi
  # A tree one epoch ahead may be the release of an upgrade the chain has applied while network-info.txt still
  # declares the older epoch: the refusal then names this tree's re-run with the plan, never the older release.
  EPP_STATE=none; EPP_PLAN=""; EPP_WHY=""
  [ "${AFTER_UPGRADE_WOKEN:-0}" = 1 ] || epoch_plan_probe "$mine" "$theirs"
  if [ "$EPP_STATE" = applied ] || [ "$EPP_STATE" = halt ]; then
    say "  [FAIL] network rules: your tree is $(tree_at) and network-info.txt still declares the rules before it, but $EPP_WHY."
    say "       The network passed the governed upgrade $EPP_PLAN that leads to this tree, and this run did not name it."
  else
    say "  [FAIL] network rules mismatch: your tree is $(tree_at), and this network runs other rules."
    say "       A node built here would agree on the genesis and disagree on the rules. It will sync"
    say "       until the first transaction that exercises the difference, then halt on an AppHash"
    say "       mismatch — a failure that looks like a slow peer and is not."
    say "       Ways out: check out the release this network runs, or wait for the operator to deploy"
    say "       yours. DENDRA_ALLOW_EPOCH_MISMATCH=1 forces it for a network you are testing against."
  fi
  epoch_way_out "$mine" "$theirs"
  if [ "${DENDRA_ALLOW_EPOCH_MISMATCH:-0}" = "1" ]; then
    warn "DENDRA_ALLOW_EPOCH_MISMATCH=1 -> joining anyway with a known state-machine difference."
    return 0
  fi
  die "network rules mismatch: your tree is $(tree_at) and this network runs other rules -> refusing to build a node that would fork."
}

# epoch_way_out <this tree's epoch> <the epoch network-info declares> -- the gesture after a refused mismatch, named
# rather than described: the newest release origin publishes at the declared epoch (release_tag_of_epoch), as a
# package, or as the kit's update instruction on that tag (kit_update_hint, with this run's options). When that
# release cannot be resolved here, the installer of this tree resolves it itself (deploy/install.sh without --ref),
# except for a tree above that epoch, which the installer refuses without --ref: this join is named again instead.
# For a tree one epoch ahead that registers an upgrade plan, the gesture follows what the chain answers about it
# (epoch_plan_probe, read by verify_consensus_epoch): applied, or this kit's node at its halt, and the gesture is this
# tree re-run with --after-upgrade <plan>, the older release never named (its binary cannot run the upgraded state);
# not applied, and a kit runs the release of the declared epoch until the halt, then applies this tree; unread, and the re-run with the plan comes first (that run asks the chain itself and refuses
# unless the plan is applied), the older release only for a plan the chain does not apply. A node this run started
# again on its own image (node_wake) is on its way to that halt: the gesture is then to wait for it.
epoch_way_out(){
  local mine="$1" theirs="$2" tag clone bare='^[A-Za-z0-9,._:/@%+=-]+$'
  # The clone's path written as kit_update_hint writes it: bare when a shell reads it back unchanged, else quoted.
  clone="${REPO:-.}"; [[ $clone =~ $bare ]] || clone="$(printf '%q' "$clone")"
  if [ "$mine" -gt "$theirs" ] 2>/dev/null; then
    tree_plans
    if [ "$TREE_PLANS_STATE" = read ]; then
      case "${EPP_STATE:-none}" in
        applied|halt)
          say "       Keep this tree: the release this network still declares cannot run the state the chain moved to. Re-run this join"
          if [ "$EPP_STATE" = halt ]; then
            say "       with the plan named (it starts this kit's node on this tree's node image, then asks the chain again):"
          else
            say "       with the plan named:"
          fi
          if [ -n "${DENDRA_UPDATE_HINT:-}" ]; then
            say "       this release, re-run with --after-upgrade $EPP_PLAN (a HiveOS package passes the plan it names, DENDRA_UPGRADE_PLAN)."
          else
            say "       $(kit_update_hint rerun) --after-upgrade $EPP_PLAN"
          fi
          return 0 ;;
        not)
          say "       This tree carries the governed upgrade $TREE_PLANS, which the chain this kit follows has"
          say "       not applied yet. Use the release the network declares until the halt." ;;
        unread)
          say "       This tree carries the governed upgrade $TREE_PLANS, and whether the network passed it was not"
          say "       read here ($EPP_WHY). If the chain answers plan $EPP_PLAN applied, keep this tree and re-run this join with"
          say "       the plan named (that run asks the chain itself, and refuses unless the plan is applied):"
          say "       $(kit_update_hint rerun) --after-upgrade $EPP_PLAN"
          say "       Only if that run says the plan is not applied:" ;;
        nonode)
          say "       This tree carries the governed upgrade $TREE_PLANS. This kit has no node yet, and a new node is"
          say "       installed from the release this network declares. At the halt, run this"
          say "       tree's join with --after-upgrade $EPP_PLAN." ;;
        *)
          say "       This tree carries the governed upgrade $TREE_PLANS, which network-info.txt does not declare:"
          say "       use the release the network declares until the halt." ;;
      esac
    fi
  fi
  if [ "${AFTER_UPGRADE_WOKEN:-0}" = 1 ]; then
    say "       This kit's node was stopped below the plan's height and has been started again on the image it ran:"
    say "       Run this command again at the halt to confirm it and switch to this tree's node image."
    return 0
  fi
  release_tag_of_epoch "$theirs"
  tag="$ROE_TAG"

  if [ -n "${DENDRA_UPDATE_HINT:-}" ]; then
    if [ -n "$tag" ]; then say "       The newest release this network can run is $tag: install that release in place of this one (its package, or its image)."
    else say "       Install the newest release that runs the rules this network declares in place of this one (its package, or its image)."; fi
  elif [ -n "$tag" ]; then
    say "       The newest release this network can run is $tag: $(kit_update_hint at "$theirs")"
  elif [ "$mine" -gt "$theirs" ] 2>/dev/null; then
    # The installer without --ref refuses a clone above the declared epoch and prints this tree's join again
    # (deploy/install.sh::clone_epoch_gate): naming it here would send the operator round in a circle.
    say "       The release this network runs was not resolved here ($ROE_WHY), and install.sh without --ref never moves"
    say "       a clone to earlier network rules. Run this same join again once that release can be resolved here"
    say "       (it then names it), or once network-info.txt declares the rules of this tree:"
    say "       $(kit_update_hint rerun)"
  else
    say "       The release this network runs was not resolved here ($ROE_WHY):"
    say "       DENDRA_DIR=$clone bash $clone/deploy/install.sh --yes (with the options of your first installation:"
    say "       install.sh keeps none of them; it resolves that release itself, verifies its signature, or refuses and says why)."
  fi
}

# epoch_plan_probe <this tree's epoch> <the epoch network-info declares> -> EPP_STATE, EPP_PLAN and EPP_WHY, for a run
# refused on a tree one epoch ahead whose binary registers plans (tree_plans): applied (the chain this kit follows
# answers one of them with a height), halt (this kit's node stands at its halt, node_halt_confirmed), not (an answer
# without a height: proto3 omits a zero), unread (nothing answered), nonode (this kit runs its node and has no node
# container yet), none (no such tree). Asked once, without waiting and without starting anything; the same readers as
# after_upgrade_applied, through the node kit, or the chain RPC of a kit without a node of its own.
epoch_plan_probe(){
  local mine="$1" theirs="$2" p h unread=""
  EPP_STATE=none; EPP_PLAN=""; EPP_WHY=""
  [ "$((10#$mine))" -eq "$((10#$theirs + 1))" ] 2>/dev/null || return 0
  tree_plans
  [ "$TREE_PLANS_STATE" = read ] && [ -n "$TREE_PLANS" ] || return 0
  if [ "${OWN_NODE:-1}" != 1 ]; then
    AFTER_UPGRADE_RPC="${DENDRA_NODE:-$(_env_file_get "$MINER_KIT/.env" DENDRA_NODE)}"
    if [ -z "$AFTER_UPGRADE_RPC" ]; then
      EPP_STATE=unread; EPP_PLAN="${TREE_PLANS%% *}"
      EPP_WHY="this kit runs no node of its own and names no chain RPC (DENDRA_NODE)"; return 0
    fi
  else
    node_container_status
    if [ ! -r "$NODE_KIT/docker-compose.yml" ] || [ "$NODE_CSTATUS" = none ]; then
      EPP_STATE=nonode; EPP_PLAN="${TREE_PLANS%% *}"; return 0
    fi
  fi
  for p in $TREE_PLANS; do
    h="$(after_upgrade_height "$p")"
    case "$h" in
      0) : ;;
      ''|*[!0-9]*) unread="$p" ;;
      *) EPP_STATE=applied; EPP_PLAN="$p"
         if [ "${OWN_NODE:-1}" = 1 ]; then EPP_WHY="this kit's node answers plan $p applied at height $h"
         else EPP_WHY="the chain RPC this kit reads ($AFTER_UPGRADE_RPC) answers plan $p applied at height $h"; fi
         return 0 ;;
    esac
    if [ "${OWN_NODE:-1}" = 1 ] && node_halt_confirmed "$p"; then
      EPP_STATE=halt; EPP_PLAN="$p"; EPP_WHY="$AFTER_UPGRADE_HALT_WHY"; return 0
    fi
  done
  if [ -n "$unread" ]; then
    EPP_STATE=unread; EPP_PLAN="$unread"
    if [ "${OWN_NODE:-1}" = 1 ]; then EPP_WHY="this kit's node did not answer whether plan $unread was applied, and $AFTER_UPGRADE_HALT_WHY"
    else EPP_WHY="the chain RPC this kit reads ($AFTER_UPGRADE_RPC) did not answer whether plan $unread was applied"; fi
  else
    EPP_STATE=not; EPP_PLAN="${TREE_PLANS%% *}"
  fi
}

# release_tag_of_epoch <epoch> -> ROE_TAG, ROE_STATE (found|absent|unread) and ROE_WHY: the newest release tag origin
# publishes (vMAJOR.MINOR.PATCH, in version order) whose docker/CONSENSUS_EPOCH reads that epoch on line 1. The tags
# are listed on origin and fetched by their full name, never read from this clone alone: each release republishes
# the repository as a new root commit, so `git fetch origin` brings none of the tags off main, and a clone's own tags
# can name an older release of that epoch. Origin's tags are read under a namespace of this file (ROE_NS), never
# straight into refs/tags, so a tag this clone holds under another object (re-made upstream) stops nothing but its own
# choice. The chosen tag must be a tag object of a commit whose header names it: a signature covers the header, not
# the name a forge publishes it under, so the signed object of an older release republished under a newer name is not
# named. A chosen tag that this clone holds under another object is not named either: the reason says how to follow
# it on purpose. Unread is never absent. Read once per run and epoch. Nothing is checked out. The tag chosen is kept
# in refs/tags under its name when this clone holds none: the update instruction fetches it again (without +) and
# verifies it with this clone's signers file (kit_update_hint), and git refuses that fetch for a tag re-made since.
ROE_NS=refs/dendra-join-tags
release_tag_of_epoch(){
  local want="$1" top here lsr names t e n ty oid mine
  [ "${ROE_FOR-x}" = "$want" ] && return 0
  ROE_FOR="$want"; ROE_TAG=""; ROE_STATE=unread; ROE_WHY=""
  case "$want" in
    ""|*[!0-9]*) ROE_WHY="network-info.txt declares no network rules (CONSENSUS_EPOCH)"; return 0 ;;
  esac
  command -v git >/dev/null 2>&1 || { ROE_WHY="git is not installed"; return 0; }
  # git -C climbs to a parent repository and would answer for that one: this tree must be the top of its clone.
  top="$(git -C "$REPO" rev-parse --show-toplevel 2>/dev/null)"; here="$(cd "$REPO" 2>/dev/null && pwd -P)"
  [ -n "$top" ] && [ "$top" = "$here" ] || { ROE_WHY="this tree is not the top of a git clone"; return 0; }
  lsr="$(_git_net -C "$REPO" ls-remote --tags origin 2>/dev/null)" || { ROE_WHY="origin did not answer git ls-remote"; return 0; }
  names="$(printf '%s\n' "$lsr" | awk 'NF >= 2 { print $2 }' | sed -n 's#^refs/tags/##p' | grep -v '[{][}]$' \
           | grep -E '^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$' | sort -rV)"
  roe_ns_clear
  for t in $names; do
    _git_net -C "$REPO" fetch -q --no-tags origin "+refs/tags/$t:$ROE_NS/$t" >/dev/null 2>&1 \
      || { roe_ns_clear; ROE_WHY="the tag $t could not be fetched from origin"; return 0; }
    e="$(git -C "$REPO" show "$ROE_NS/$t:docker/CONSENSUS_EPOCH" 2>/dev/null | head -1 | tr -dc 0-9)"
    [ "$e" = "$want" ] || continue
    n="$(roe_tag_header "$ROE_NS/$t" tag)"; ty="$(roe_tag_header "$ROE_NS/$t" type)"
    oid="$(git -C "$REPO" rev-parse -q --verify "$ROE_NS/$t" 2>/dev/null)"
    mine="$(git -C "$REPO" rev-parse -q --verify "refs/tags/$t" 2>/dev/null)"
    roe_ns_clear
    if [ "$n" != "$t" ] || [ "$ty" != commit ]; then
      ROE_WHY="the tag $t origin publishes is not a release tag object of that name (its header names ${n:-no tag}, of type ${ty:-unread}): the signed object of another release under a newer name is not followed"
      return 0
    fi
    if [ -n "$mine" ] && [ "$mine" != "$oid" ]; then
      ROE_WHY="this clone holds a tag $t that differs from the $t origin publishes now, and a tag re-made upstream is not followed by itself; if the project announced that it re-made $t, remove this clone's copy first: git -C $(roe_word "$REPO") tag -d $t"
      return 0
    fi
    # Kept as read: the line printed later fetches the tag by name, a fetch reads no header and a signature does not
    # cover the name, so without this copy a tag re-made on the forge would be followed unread.
    if [ -z "$mine" ] && ! git -C "$REPO" update-ref "refs/tags/$t" "$oid" "" 2>/dev/null; then
      ROE_WHY="the tag $t could not be kept in this clone (git update-ref refs/tags/$t failed), and an instruction that fetches it later would not be held to the object read here"
      return 0
    fi
    ROE_TAG="$t"; ROE_STATE=found; return 0
  done
  roe_ns_clear
  ROE_STATE=absent; ROE_WHY="no release tag origin publishes runs the rules this network declares"
}
roe_ns_clear(){
  git -C "$REPO" for-each-ref --format='%(refname)' "$ROE_NS/" 2>/dev/null \
    | while read -r r; do git -C "$REPO" update-ref -d "$r" 2>/dev/null; done
  return 0
}
# roe_tag_header <ref> <field> -> one field of the tag object's header (object, type, tag), read before its first blank line.
roe_tag_header(){ git -C "$REPO" cat-file tag "$1" 2>/dev/null | tr -d '\r' | awk -v k="$2" 'NF == 0 { exit } $1 == k { print $2; exit }'; }
# roe_word <word> -> the word bare when a shell reads it back unchanged, else quoted by printf %q.
roe_word(){ if [[ $1 =~ ^[A-Za-z0-9,._:/@%+=-]+$ ]]; then printf '%s' "$1"; else printf '%q' "$1"; fi; }
# _git_net <git args> -- git bounded in time where timeout exists: an origin that never answers is read as unread.
_git_net(){ if command -v timeout >/dev/null 2>&1; then timeout 120 git "$@"; else git "$@"; fi; }
# kit_update_hint_prepare -- the release of the declared epoch resolved once in this shell, so that the update
# instruction, printed from subshells, does not ask origin again each time. Nothing to resolve for a package.
kit_update_hint_prepare(){
  [ -n "${DENDRA_UPDATE_HINT:-}" ] && return 0
  release_tag_of_epoch "$(hint_epoch)"
}

# tree_plans -> TREE_PLANS (space-separated), TREE_PLANS_STATE (read|none|unreadable) and TREE_PLANS_WHY: the upgrade
# plans this tree's binary applies, read by the tree's own reader (deploy/shared/upgrade-plans.sh, which
# reads `upgradePlans` of chain/app/upgrades.go and moves nothing). Read once per run.
tree_plans(){
  local out
  [ -n "${TREE_PLANS_STATE:-}" ] && return 0
  TREE_PLANS=""; TREE_PLANS_STATE=unreadable; TREE_PLANS_WHY="deploy/shared/upgrade-plans.sh, the plan reader of this tree, is not in it"
  [ -r "$REPO/deploy/shared/upgrade-plans.sh" ] || return 0
  out="$(bash "$REPO/deploy/shared/upgrade-plans.sh" "$REPO" 2>/dev/null)"
  TREE_PLANS_STATE="$(printf '%s\n' "$out" | sed -n 's/^plans_state=//p' | head -1)"
  TREE_PLANS="$(printf '%s\n' "$out" | sed -n 's/^plans=//p' | head -1)"
  TREE_PLANS_WHY="$(printf '%s\n' "$out" | sed -n 's/^plans_why=//p' | head -1)"
  case "$TREE_PLANS_STATE" in
    read|none) : ;;
    *) TREE_PLANS_STATE=unreadable; TREE_PLANS=""; [ -n "$TREE_PLANS_WHY" ] || TREE_PLANS_WHY="the plan reader of this tree gave no answer" ;;
  esac
}

# node_container_status -> NODE_CID and NODE_CSTATUS: this kit's node container, a stopped one included (docker compose
# ps -a), and its state as docker inspect names it (running, restarting, exited, created, ...); NODE_CSTATUS is none
# when the node kit has no container, unread when docker did not answer.
node_container_status(){
  local out
  NODE_CID=""; NODE_CSTATUS=unread
  out="$( cd "$NODE_KIT" 2>/dev/null && docker compose ps -a -q node 2>/dev/null )" || return 0
  NODE_CID="$(printf '%s\n' "$out" | head -1 | tr -dc '0-9A-Za-z')"
  if [ -z "$NODE_CID" ]; then NODE_CSTATUS=none; return 0; fi
  NODE_CSTATUS="$(docker inspect --format '{{.State.Status}}' "$NODE_CID" 2>/dev/null | tr -dc 'a-z')"
  [ -n "$NODE_CSTATUS" ] || NODE_CSTATUS=unread
}

# node_wake <plans> -> 0 when this kit's node container was stopped (exited, or created and never started) and is
# started here on the image it was created with (docker compose start: nothing rebuilt, nothing recreated); 1 otherwise.
# A node stopped below the height of a plan stays there until something starts it, and the binary it holds its chain


node_wake(){
  node_container_status
  case "$NODE_CSTATUS" in exited|created) : ;; *) return 1 ;; esac
  if ( cd "$NODE_KIT" 2>/dev/null && docker compose start node >/dev/null 2>&1 ); then
    say "  [i] this kit's node container was stopped ($NODE_CSTATUS): it is started again on the image it was created with"
    say "      (docker compose start node, nothing rebuilt), so that it can reach the halt of a plan it has not applied ($1)."
    return 0
  fi
  say "  [i] this kit's node container is stopped ($NODE_CSTATUS), and docker compose start node failed: it stays stopped."
  return 1
}

# node_last_height -> the last block this kit's node applied, from its /abci_info read inside its container (as
# node_halt_confirmed reads it): a number, an absent field being 0 (proto3 omits a zero), or ? when it did not answer.
node_last_height(){
  local doc v
  [ -n "${NODE_CID:-}" ] || node_container_status
  { [ -n "$NODE_CID" ] && command -v python3 >/dev/null 2>&1; } || { printf '?'; return 0; }
  doc="$(docker exec "$NODE_CID" curl -fsS -m 10 http://127.0.0.1:26657/abci_info 2>/dev/null)" || { printf '?'; return 0; }
  v="$(printf '%s' "$doc" | python3 -I -c '
import json, sys
try:
    r = json.loads(sys.stdin.read())["result"]["response"]
    h = r.get("last_block_height", 0) if isinstance(r, dict) else None
except (ValueError, KeyError, TypeError):
    h = None
if isinstance(h, bool) or not isinstance(h, (int, str)) or not str(h).isdigit():
    h = None
print(h if h is not None else "?")' 2>/dev/null)"
  case "$v" in ''|*[!0-9]*) printf '?' ;; *) printf '%s' "$((10#$v))" ;; esac
}

# The local node reports the height only after running the plan's block.
# A validator stopped at the halt may first need the binary that implements that plan.
after_upgrade_applied(){
  local mine="$1" theirs="$2" plan="$AFTER_UPGRADE" bound="${DENDRA_AFTER_UPGRADE_WAIT_S:-300}" waited=0 h="?" who="this kit's node"
  case "$bound" in ""|*[!0-9]*) bound=300 ;; esac
  if ! [ "$((10#$mine))" -eq "$((10#$theirs + 1))" ] 2>/dev/null; then
    say "  [i] --after-upgrade $plan: this tree is not one upgrade ahead of the network, so no upgrade explains the difference."
    return 1
  fi
  tree_plans
  case " $TREE_PLANS " in
    *" $plan "*) : ;;
    *) case "$TREE_PLANS_STATE" in
         read) say "  [i] --after-upgrade $plan: this tree's binary does not register that plan (upgradePlans of chain/app/upgrades.go: $TREE_PLANS), so that upgrade does not lead to this tree." ;;
         none) say "  [i] --after-upgrade $plan: this tree's binary registers no upgrade plan (upgradePlans of chain/app/upgrades.go is empty), so no upgrade leads to this tree." ;;
         *) say "  [i] --after-upgrade $plan: the plans this tree's binary registers were not read ($TREE_PLANS_WHY), so nothing says that upgrade leads to this tree." ;;
       esac
       return 1 ;;
  esac
  if [ "${OWN_NODE:-1}" != 1 ]; then
    AFTER_UPGRADE_RPC="${DENDRA_NODE:-$(_env_file_get "$MINER_KIT/.env" DENDRA_NODE)}"
    if [ -z "$AFTER_UPGRADE_RPC" ]; then
      say "  [i] --after-upgrade $plan: this kit runs no node of its own and names no chain RPC (DENDRA_NODE), so nothing answers whether the plan was applied."
      return 1
    fi
    who="the chain RPC this kit reads ($AFTER_UPGRADE_RPC)"
  elif [ ! -r "$NODE_KIT/docker-compose.yml" ]; then
    say "  [i] --after-upgrade $plan: this kit has no node kit ($NODE_KIT), so no node answers whether the plan was applied."
    return 1
  fi
  while :; do
    h="$(after_upgrade_height "$plan")"
    case "$h" in ''|*[!0-9]*|0) : ;; *) break ;; esac
    # A node of this kit still on the binary before the upgrade stands at the plan's halt and answers no height. Once
    # the chain confirms that halt, this run starts it on this tree's node image and asks it again then
    # (after_upgrade_finish): the gesture of a kit whose watch is off, a HiveOS rig among them.
    if [ "$waited" = 0 ] && [ "${OWN_NODE:-1}" = 1 ] && node_halt_confirmed "$plan"; then
      AFTER_UPGRADE_SWITCH=1
      say "  [i] --after-upgrade $plan: this kit's node answers no height for that plan yet, and $AFTER_UPGRADE_HALT_WHY."
      say "       It is started on this tree's node image, then asked again before the join goes on (after_upgrade_finish)."
      return 0
    fi
    if [ "$waited" = 0 ] && [ "${OWN_NODE:-1}" = 1 ] && [ "$h" = "?" ]; then
      node_container_status
      if [ "$NODE_CSTATUS" = none ]; then
        say "  [i] --after-upgrade $plan: this kit has no node container yet, and a new node is not started at a plan's halt: it is installed from the release the network declares (below)."
        return 1
      fi
      node_wake "$plan" && AFTER_UPGRADE_WOKEN=1
    fi
    [ "$waited" -ge "$bound" ] && break
    sleep 10; waited=$((waited + 10))
  done
  case "$h" in
    0) say "  [i] --after-upgrade $plan: $who answers no height for that plan (the field is absent: proto3 omits a zero, the plan is not applied on the chain it follows)."
       return 1 ;;
    ''|*[!0-9]*) say "  [i] --after-upgrade $plan: whether that plan was applied was not read ($who did not answer, or the tools that read the answer are not on this host)."
       return 1 ;;
  esac
  say "  [OK] network rules: this network still declares the rules before this tree's, and $who answers plan $plan applied at height $h."
  say "       That node ran the governed upgrade; the chain moves on once its validators run this tree's binary, and the"
  say "       network's operator republishes network-info.txt afterwards."
  return 0
}
after_upgrade_height(){
  local raw
  if [ "${OWN_NODE:-1}" != 1 ]; then applied_height_via_rpc "${AFTER_UPGRADE_RPC:-}" "$1"; return 0; fi
  raw="$( cd "$NODE_KIT" 2>/dev/null && docker compose exec -T node dendrad query upgrade applied "$1" -o json 2>/dev/null )" || { printf '?'; return 0; }
  upgrade_height_of_json "$raw"
}
# A running node must be one block below the scheduled height. For a stopped node,
# read the plan that x/upgrade wrote to data/upgrade-info.json before halting.
node_halt_confirmed(){
  local plan="$1" cid st pdoc adoc v
  AFTER_UPGRADE_HALT_WHY="whether this kit's node stands at the halt of plan $plan was not read"
  command -v python3 >/dev/null 2>&1 || { AFTER_UPGRADE_HALT_WHY="python3, which reads the node's answers, is not on this host"; return 1; }
  cid="$( cd "$NODE_KIT" 2>/dev/null && docker compose ps -a -q node 2>/dev/null | head -1 | tr -dc '0-9A-Za-z' )"
  [ -n "$cid" ] || { AFTER_UPGRADE_HALT_WHY="no node container of this kit was found"; return 1; }
  st="$(docker inspect --format '{{.State.Status}}' "$cid" 2>/dev/null | tr -dc 'a-z')"
  if [ "$st" = running ] && pdoc="$(docker exec "$cid" dendrad query upgrade plan -o json 2>/dev/null)" \
     && adoc="$(docker exec "$cid" curl -fsS -m 10 http://127.0.0.1:26657/abci_info 2>/dev/null)"; then
    v="$(node_halt_judge chain "$plan" "$pdoc" "$adoc" < /dev/null)"
  else
    v="$(docker cp "$cid:/root/.dendra/data/upgrade-info.json" - 2>/dev/null | node_halt_judge record "$plan")"
  fi
  case "$v" in
    "yes "*) AFTER_UPGRADE_HALT_WHY="${v#yes }"; return 0 ;;
    "no "*|"unread "*) AFTER_UPGRADE_HALT_WHY="${v#* }" ;;
  esac
  return 1
}
# node_halt_judge chain <plan> <plan document> <abci_info document> | node_halt_judge record <plan> < tar
# -> "yes|no|unread <why>". Documents are parsed, never searched as text; an absent field is its zero value.
node_halt_judge(){
  python3 -I -c '
import json, sys, tarfile
mode, plan = sys.argv[1], sys.argv[2]
def num(x):
    if isinstance(x, bool):
        return None
    if isinstance(x, int):
        return x
    if isinstance(x, str) and x.isdigit():
        return int(x)
    return None
def doc(t):
    try:
        return json.loads(t)
    except ValueError:
        return None
if mode == "chain":
    p, a = doc(sys.argv[3]), doc(sys.argv[4])
    r = a.get("result") if isinstance(a, dict) else None
    r = r.get("response") if isinstance(r, dict) else None
    last = num(r.get("last_block_height", 0)) if isinstance(r, dict) else None
    pl = p.get("plan") if isinstance(p, dict) else None
    if not isinstance(p, dict) or last is None or (pl is not None and not isinstance(pl, dict)):
        print("unread the node answered documents this run does not read")
    elif pl is None or pl.get("name", "") != plan or not num(pl.get("height", 0)):
        print("no the chain this node follows does not schedule plan %s" % plan)
    elif last != num(pl.get("height", 0)) - 1:
        print("no the last block of this node is %d, and a node stopped by plan %s stays at %d" % (last, plan, num(pl.get("height", 0)) - 1))
    else:
        print("yes the chain schedules plan %s at height %d, and this node stands at block %d, the halt" % (plan, num(pl.get("height", 0)), last))
else:
    data = None
    try:
        with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as t:
            for m in t:
                if m.isfile():
                    f = t.extractfile(m)
                    data = f.read() if f else None
                    break
    except (tarfile.TarError, OSError, EOFError):
        data = None
    d = doc(data.decode("utf-8", "replace")) if data else None
    if not isinstance(d, dict):
        print("unread the node does not answer, and its halt record (data/upgrade-info.json) could not be read")
    elif d.get("name", "") == plan and num(d.get("height", 0)):
        print("yes the node does not answer, and its halt record (data/upgrade-info.json, written by x/upgrade as it stops) names plan %s at height %d" % (plan, num(d.get("height", 0))))
    else:
        print("no the node does not answer, and its halt record (data/upgrade-info.json) does not name plan %s" % plan)' "$@" 2>/dev/null
}
# after_upgrade_finish -- after node_compose_up, when after_upgrade_applied or node_env_image_reconcile started this
# kit's node on this tree's image at the halt (AFTER_UPGRADE_SWITCH): the node is asked again whether the plan was
# applied, every 10 s up to DENDRA_AFTER_UPGRADE_WAIT_S. 1 and AFTER_UPGRADE_WHY when it does not answer a height.
after_upgrade_finish(){
  local bound="${DENDRA_AFTER_UPGRADE_WAIT_S:-300}" waited=0 h
  [ "${AFTER_UPGRADE_SWITCH:-0}" = 1 ] || return 0
  case "$bound" in ""|*[!0-9]*) bound=300 ;; esac
  while :; do
    h="$(after_upgrade_height "$AFTER_UPGRADE")"
    case "$h" in ''|*[!0-9]*|0) : ;; *) break ;; esac
    [ "$waited" -ge "$bound" ] && break
    sleep 10; waited=$((waited + 10))
  done
  case "$h" in
    0) AFTER_UPGRADE_WHY="this kit's node now runs this tree's node image, and it answers plan $AFTER_UPGRADE not applied yet: it has not run the plan's block on the new binary"; return 1 ;;
    ''|*[!0-9]*) AFTER_UPGRADE_WHY="this kit's node now runs this tree's node image, and whether plan $AFTER_UPGRADE was applied was not read (the node did not answer yet)"; return 1 ;;
  esac
  say "  [OK] this kit's node runs this tree's node image and answers plan $AFTER_UPGRADE applied at height $h."
  return 0
}
applied_height_via_rpc(){
  local rpc="$1" data doc v
  case "$rpc" in tcp://*) rpc="http://${rpc#tcp://}" ;; http://*|https://*) : ;; *) printf '?'; return 0 ;; esac
  if ! [[ $2 =~ ^[A-Za-z0-9._-]{1,127}$ ]] || ! command -v curl >/dev/null 2>&1 || ! command -v python3 >/dev/null 2>&1; then
    printf '?'; return 0
  fi
  # QueryAppliedPlanRequest{name}: field 1, a string shorter than 128 bytes, so its length is one byte.
  data="$(python3 -I -c 'import sys; b = sys.argv[1].encode(); print("0a%02x%s" % (len(b), b.hex()))' "$2")"
  doc="$(curl -fsS -m 10 "$rpc/abci_query?path=%22/cosmos.upgrade.v1beta1.Query/AppliedPlan%22&data=0x$data" 2>/dev/null)" || { printf '?'; return 0; }
  v="$(printf '%s' "$doc" | python3 -I -c '
import base64, json, sys
def uv(b, i):
    x, s = 0, 0
    while True:
        if i >= len(b) or s > 63:
            raise ValueError("varint")
        c = b[i]
        i += 1
        x |= (c & 127) << s
        s += 7
        if c < 128:
            return x, i
try:
    r = json.loads(sys.stdin.read())["result"]["response"]
    if not isinstance(r, dict) or r.get("code", 0) != 0:
        raise ValueError("refused")
    b = base64.b64decode(r.get("value") or "", validate=True)
    h, i = 0, 0
    if b:
        k, i = uv(b, 0)
        if k != 8:
            raise ValueError("field")
        h, i = uv(b, i)
    if i != len(b):
        raise ValueError("trailing")
    print(h)
except (ValueError, KeyError, TypeError):
    print("?")' 2>/dev/null)"
  case "$v" in ''|*[!0-9]*) printf '?' ;; *) printf '%s' "$((10#$v))" ;; esac
}
# upgrade_height_of_json <document> -> the height field of a QueryAppliedPlanResponse: a positive integer when the
# plan was applied, 0 when the field is absent (proto3 omits a zero height: never applied), ? when the document is
# not one (parsed by python3 or jq, never searched as text; neither on this host gives ?). The same function, byte
upgrade_height_of_json(){
  local v=""
  if command -v python3 >/dev/null 2>&1; then
    v="$(printf '%s' "$1" | python3 -I -c '
import json, sys
try:
    d = json.loads(sys.stdin.read())
except ValueError:
    d = None
h = d.get("height", 0) if isinstance(d, dict) else None
if isinstance(h, bool) or not isinstance(h, (int, str)):
    h = None
print(h if h is not None else "?")' 2>/dev/null)"
  elif command -v jq >/dev/null 2>&1; then
    v="$(printf '%s' "$1" | jq -r 'if type == "object" then (if has("height") then (.height | tostring) else "0" end) else "?" end' 2>/dev/null)"
  fi
  case "$v" in ''|*[!0-9]*) printf '?' ;; *) printf '%s' "$((10#$v))" ;; esac
}

# Kit version: "is the code I run current?", a different question from "does my binary agree on the rules?".
#
# Three answers, and none of them refuses. A kit behind the network still joins: the defect it carries
# affects this operator, not the chain. Refusing here would lock a joiner out over a script fix, and the
# epoch check above already covers the case that must refuse. Two numbers, because one cannot serve
# both: merged, it would either refuse a joiner over a fix, or stay silent on a fork.
#
# Why it exists: a shipped defect had no way to announce itself. The operator ran code that could not do
# its job, everything looked healthy, and nothing said "update". The epoch could not carry that signal,
# because nothing about consensus had changed.
verify_kit_version(){
  local mine theirs f="$REPO/docker/KIT_VERSION"
  mine="$(head -1 "$f" 2>/dev/null | tr -dc 0-9)"
  theirs="$(printf '%s' "${KIT_VERSION:-}" | tr -dc 0-9)"
  if [ -z "$mine" ]; then
    warn "docker/KIT_VERSION unreadable in this tree -> cannot tell whether your kit is current."
    return 0
  fi
  if [ -z "$theirs" ]; then
    say "  [i] this network does not declare a kit version, so whether yours is current is not checked."
    say "      Yours is $(tree_at). Ask the operator to add KIT_VERSION= to the file named by CONFIG_URL."
    return 0
  fi
  if [ "$mine" -ge "$theirs" ] 2>/dev/null; then
    say "  [OK] kit ($(tree_at)) — current with what this network publishes."
    return 0
  fi
  warn "Kit behind: yours is $(tree_at), and this network publishes a newer kit."
  say  "       Your node still joins. What you may be missing are fixes to the scripts and services"
  say  "       you run — and a defect there is silent by nature: the code does its job badly rather"
  say  "       than failing, so neither you nor the network can see it."
  kit_deadline_notice "$mine"
  kit_update_hint_prepare
  say  "       Update:  $(kit_update_hint)"
  # DENDRA_UPDATE_HINT replaces the git instruction where this check runs from something other than a clone (the
  # cloud pod, a package on a release tag): the reason about git pull is given only with the git instruction.
  [ -n "${DENDRA_UPDATE_HINT:-}" ] \
    || say "       ('git pull' does not work here: each release republishes this repository as a new root commit, so it refuses with 'refusing to merge unrelated histories' and leaves the old tree in place.)"
  return 0
}

# kit_update_hint -> the single update instruction of this kit, printed and never run. It names a release tag,
# never a branch: main is republished by force and carries no signature, and during a governed upgrade it holds a
# release of an epoch the network has not reached. The tag is the newest one origin publishes at the epoch
# network-info.txt declares (release_tag_of_epoch), fetched by its full name, since `git fetch origin` brings none
# of the tags off main. deploy/install.sh documents the same git words (the kit-update bench of the development
# repository executes them against a mirror republished as a new root commit). `checkout --detach`, never
# `reset --hard`: it refuses rather than overwrite a file git does not track, and it carries an uncommitted change
# over instead of destroying it. The tag is verified before the checkout, with the signers file of the tree the clone
# sits on (git verify-tag, gpg.program pointed at /bin/false), as the automatic update does: the join of the tag's
# tree verifies it again, but that join is the code being judged. A clone without that file is sent to the installer,
# which picks its trust root itself (deploy/install.sh::present_trust). The tag named is the release of hint_epoch.
# `branch -f kit-before-update` comes first: the checkout leaves the commit the clone sits on, and a commit of the
# operator's own would then live in the reflog only. The branch keeps the tree the clone leaves (until the
# next update), so nothing the operator committed is silently dropped.
# When the tag cannot be resolved here (network-info declares no epoch, origin does not answer, no release of that
# epoch), the instruction is the installer of this tree without --ref, which resolves the release itself or
# refuses and says why: never main.
# Preserve the validator's options, quoting each word for a shell. Approval of new signers
# is for this run alone. Repeat a plan only while it accounts for an epoch difference.
kit_update_hint(){
  local a w dir rerun skip=0 bare='^[A-Za-z0-9,._:/@%+=-]+$'
  dir="${REPO:-.}"; [[ $dir =~ $bare ]] || dir="$(printf '%q' "$dir")"
  rerun="bash $dir/deploy/join.sh"
  for a in "${JOIN_ARGS_ORIG[@]+"${JOIN_ARGS_ORIG[@]}"}"; do
    if [ "$skip" = 1 ]; then skip=0; continue; fi
    case "$a" in --after-upgrade) skip=1; continue ;; esac
    case "$a" in --reassign) skip=1; continue ;; --plan|--accept-new-signers|--judge|--no-judge|--reset-judge-settings) continue ;; esac
    w="$a"; [[ $w =~ $bare ]] || w="$(printf '%q' "$w")"
    rerun="$rerun $w"
  done
  # A run that accepted this tree one epoch ahead of network-info.txt on a plan (verify_consensus_epoch, which sets
  # AFTER_UPGRADE_ACCEPTED only then) keeps that plan in its re-run: replayed without it while the file still declares
  # the older epoch, the same tree is refused. A join made once the file declares this tree's epoch passes on equality,
  # never sets it, and records the re-run without the plan.
  if [ "${AFTER_UPGRADE_ACCEPTED:-0}" = 1 ] && [ -n "${AFTER_UPGRADE:-}" ]; then
    rerun="$rerun --after-upgrade $AFTER_UPGRADE"
  fi
  if [ -n "${CONFIG_URL:-}" ]; then
    w="$CONFIG_URL"; [[ $w =~ $bare ]] || w="$(printf '%q' "$w")"
    rerun="CONFIG_URL=$w $rerun"
  fi
  if [ "${1:-}" = rerun ]; then printf '%s' "$rerun"; return 0; fi
  if [ -n "${DENDRA_UPDATE_HINT:-}" ]; then printf '%s' "$DENDRA_UPDATE_HINT"; return 0; fi
  local want declared why
  declared="$(printf '%s' "${CONSENSUS_EPOCH:-}" | tr -dc 0-9)"
  if [ "${1:-}" = at ]; then want="$(printf '%s' "${2:-}" | tr -dc 0-9)"; else want="$(hint_epoch)"; fi
  release_tag_of_epoch "$want"
  # The tag is verified before the clone moves, with the signers file of the tree it sits on (the file this kit
  # recorded, verify_release_signers), never with the file the tag ships: the join of the tag's tree would otherwise
  # be the code that judges itself.
  if [ "$ROE_STATE" = found ] && [ -r "$REPO/docker/RELEASE_SIGNERS" ]; then
    printf 'cd %s && git fetch origin refs/tags/%s:refs/tags/%s && git -c gpg.program=/bin/false -c gpg.ssh.allowedSignersFile=docker/RELEASE_SIGNERS verify-tag refs/tags/%s && git branch -f kit-before-update && git checkout --detach refs/tags/%s, then re-run %s (with the same options; the tag is verified with the signers file of the tree you leave, which stays on the branch kit-before-update until the next update)' \
      "$dir" "$ROE_TAG" "$ROE_TAG" "$ROE_TAG" "$ROE_TAG" "$rerun"
    return 0
  fi
  if [ -n "$want" ] && [ "$want" != "$declared" ] && [ "${1:-}" != at ]; then
    printf 'stay on this tree: it is ahead of the network rules network-info.txt declares (a governed upgrade the file does not show yet), and the release of the rules it carries was not resolved here (%s); read this line again once network-info.txt declares them' \
      "${ROE_WHY:-unread}"
    return 0
  fi
  why="$ROE_WHY"
  [ "$ROE_STATE" = found ] && why="$ROE_TAG was found, but this clone carries no docker/RELEASE_SIGNERS to verify its tag with"
  printf 'DENDRA_DIR=%s bash %s/deploy/install.sh --yes, with the options of your first installation (the release tag this network declares was not resolved here: %s; install.sh resolves it, verifies its signature, or refuses and says why)' \
    "$dir" "$dir" "$why"
}
# hint_epoch -> the epoch whose release the update instruction names: the one network-info.txt declares, or this
# tree's own when the tree is ahead of it. A tree ahead that a join accepted is the release of a governed upgrade the
# chain has applied while the network's file still declares the old epoch (verify_consensus_epoch, --after-upgrade);
# naming the older release then would send a kit already past the halt back below it, onto a binary that cannot run
# the upgraded state. A tree ahead that is refused is answered by epoch_way_out, which names the declared release
# itself (kit_update_hint at <epoch>) unless the chain answers the tree's plan applied (epoch_plan_probe). A tree
# epoch that cannot be read leaves the declared one.
hint_epoch(){
  local d t
  d="$(printf '%s' "${CONSENSUS_EPOCH:-}" | tr -dc 0-9)"
  t="$(head -1 "$REPO/docker/CONSENSUS_EPOCH" 2>/dev/null | tr -dc 0-9)"
  if [ -n "$d" ] && [ -n "$t" ] && [ "$((10#$t))" -gt "$((10#$d))" ] 2>/dev/null; then printf '%s' "$t"; else printf '%s' "$d"; fi
}

# Report the minimum kit version and its enforcement date when published.
kit_deadline_notice(){
  local mine="$1" kmin dl
  kmin="$(printf '%s' "${KIT_MIN:-}" | tr -dc 0-9)"; dl="${KIT_DEADLINE:-}"
  [ -n "$kmin" ] || return 0
  if [ "$mine" -lt "$kmin" ] 2>/dev/null; then
    say "       Update before ${dl:-the deadline the network publishes (KIT_DEADLINE)}: from then the network's services"
    say "       (relay, faucet, season) refuse a kit older than the minimum the network publishes (KIT_MIN), and yours is $(tree_at)."
  else
    say "       Kits older than the minimum the network publishes (KIT_MIN) are refused from ${dl:-the published deadline (KIT_DEADLINE)}; yours ($(tree_at)) is above that floor."
  fi
  return 0
}

RELEASE_SIGNERS_FILE="$REPO/docker/RELEASE_SIGNERS"
RELEASE_TAG_RE='^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$'
SIGNERS_SHA_RECORD=""
# signers_record_env -> the .env that holds DENDRA_RELEASE_SIGNERS_SHA256 for this run's role.
signers_record_env(){
  node_settings_file
}
# signers_key_lines <file> -> "principal keytype key" per entry: the key starts at the first field that names a
# key type, the options (none, or namespaces=...) sit before it. Comments and blank lines are skipped.
signers_key_lines(){
  awk '!/^[[:space:]]*(#|$)/ { for (i = 2; i <= NF; i++) if ($i ~ /^(sk-)?(ssh|ecdsa)-/) { print $1, $i, $(i + 1); break } }' "$1" 2>/dev/null | tr -d '\r'
}
# signers_fingerprints <file> -> "SHA256:<fingerprint> <principal>" per key; nothing when ssh-keygen is absent.
signers_fingerprints(){
  local f="$1" t p k v fp
  command -v ssh-keygen >/dev/null 2>&1 || return 1
  t="$(mktemp)" || return 1
  while read -r p k v; do
    [ -n "$v" ] || continue
    printf '%s %s\n' "$k" "$v" > "$t"
    fp="$(ssh-keygen -lf "$t" 2>/dev/null | awk '{ print $2 }')"
    [ -n "$fp" ] && printf '%s %s\n' "$fp" "$p"
  done < <(signers_key_lines "$f")
  rm -f "$t"
  return 0
}
# release_tag_here -> the release tag this clone sits on exactly, else nothing (a clone that follows main, a
# tree without git, a tag of another form).
release_tag_here(){
  local t
  t="$(git -C "$REPO" describe --exact-match --tags HEAD 2>/dev/null | head -1 | tr -d '\r')"
  [[ $t =~ $RELEASE_TAG_RE ]] && printf '%s' "$t"
  return 0
}
# verify_tag_signature <tag> <signers file> -> 0 when git verifies the tag with that file; the reason on stdout
# otherwise, and 1. Run with ssh-keygen present only: without it git cannot verify an SSH signature, and the
# caller treats that as not measured. Only an SSH signature is verified: the tag's signature block is read first,
# and git runs with gpg.program pointed at /bin/false, since a tag signed with gpg would otherwise be checked against
# this host's gpg keyring, where the signers file counts for nothing.
verify_tag_signature(){
  local out blk d='-----'  # the dashes of a block line are composed here, so no key-block marker is written in this file
  blk="$(git -C "$REPO" cat-file tag "$1" 2>/dev/null | grep "^${d}BEGIN " | tail -1)"
  if [ "$blk" != "${d}BEGIN SSH SIGNATURE${d}" ]; then
    printf 'the tag carries %s; the project signs its releases with an SSH key named in docker/RELEASE_SIGNERS, and nothing else is verified\n' "${blk:-no signature block}"; return 1
  fi
  if out="$(git -C "$REPO" -c gpg.program=/bin/false -c gpg.ssh.allowedSignersFile="$2" verify-tag "$1" 2>&1)"; then
    printf '%s' "$out" | grep -o 'SHA256:[A-Za-z0-9+/=]*' | head -1; return 0
  fi
  printf '%s\n' "$out" | head -4; return 1
}
verify_release_signers(){
  local f="$RELEASE_SIGNERS_FILE" have="" rec="" tag fps out renv
  SIGNERS_SHA_RECORD=""
  [ -r "$f" ] && have="$(sha256sum "$f" 2>/dev/null | cut -d' ' -f1)"
  renv="$(signers_record_env)"
  if [ -e "$renv" ] || [ -L "$renv" ]; then
    [ -f "$renv" ] && [ -r "$renv" ] &&
      rec="$(sed -n 's/^DENDRA_RELEASE_SIGNERS_SHA256=//p' "$renv")" ||
      die "cannot read the kit settings in $renv to check the recorded release signers"
    rec="$(printf '%s\n' "$rec" | head -1 | tr -d '\r')"
  fi
  fps="$(signers_fingerprints "$f" 2>/dev/null)"
  if [ -z "$have" ]; then
    if [ -n "$rec" ] && [ "$ACCEPT_NEW_SIGNERS" != 1 ]; then
      printf '[join] refused: docker/RELEASE_SIGNERS is absent or unreadable in this clone, and this kit recorded one (sha256 %s). A clone that lost its release signers file cannot verify any release: put the tree back (git checkout -- docker/RELEASE_SIGNERS), or re-run with --accept-new-signers to drop the record on purpose. Nothing was changed.\n' "$rec" >&2
      refusal_link update; exit 2
    fi
    [ -n "$rec" ] && warn "docker/RELEASE_SIGNERS is absent from this clone and its record is dropped (--accept-new-signers): no release signature is verified until the file is back."
    [ -n "$rec" ] || say "  [i] docker/RELEASE_SIGNERS is absent from this clone: no release signature can be verified here, and none is recorded. The project ships it from kit v0.2.2."
  elif [ -z "$rec" ]; then
    SIGNERS_SHA_RECORD="$have"
    say "  [i] docker/RELEASE_SIGNERS recorded for this kit (sha256 $have): trusted over HTTPS to the forge this first time, as the genesis pin is. Every later run refuses a file that differs."
    [ -n "$fps" ] && printf '%s\n' "$fps" | sed 's/^/      key /'
    [ -n "$fps" ] || say "      (its fingerprints were not read: ssh-keygen is not installed, or the file names no key)"
  elif [ "$rec" = "$have" ]; then
    SIGNERS_SHA_RECORD="$have"
    say "  [OK] docker/RELEASE_SIGNERS matches the file this kit recorded."
  elif [ "$ACCEPT_NEW_SIGNERS" = 1 ]; then
    SIGNERS_SHA_RECORD="$have"
    warn "docker/RELEASE_SIGNERS differs from the file this kit recorded, and --accept-new-signers accepts it: recorded $rec, this clone $have. Its keys:"
    [ -n "$fps" ] && printf '%s\n' "$fps" | sed 's/^/      key /'
    [ -n "$fps" ] || say "      (fingerprints not read: ssh-keygen is not installed, or the file names no key)"
  else
    printf '[join] refused: docker/RELEASE_SIGNERS differs from the file this kit recorded (recorded sha256 %s, this clone %s). A changed signers file is a changed trust root for every release this kit will verify. Compare the fingerprints below with the ones the project announced, then re-run with --accept-new-signers to record this file. Nothing was changed.\n' "$rec" "$have" >&2
    [ -n "$fps" ] && printf '%s\n' "$fps" | sed 's/^/        key /' >&2
    refusal_link update; exit 2
  fi
  tag="$(release_tag_here)"
  if [ -z "$tag" ]; then
    say "  [i] this clone is not at a release tag: no tag signature to verify (a clone that follows main, or a tree without git)."
    return 0
  fi
  if [ -z "$have" ]; then
    printf '[join] refused: this clone sits on the release tag %s and carries no readable docker/RELEASE_SIGNERS, so the tag signature cannot be verified, and a release whose signature cannot be checked is not run. Nothing was changed.\n' "$tag" >&2
    refusal_link update; exit 2
  fi
  if ! command -v ssh-keygen >/dev/null 2>&1; then
    printf '[join] refused: this clone sits on the release tag %s, and ssh-keygen is not installed, so git cannot verify its SSH signature. Not measured is not a pass: install openssh-client, then re-run. Nothing was changed.\n' "$tag" >&2
    refusal_link update; exit 2
  fi
  if out="$(verify_tag_signature "$tag" "$f")"; then
    say "  [OK] release tag $tag: signature verified with docker/RELEASE_SIGNERS (key ${out:-?})."
  else
    printf '[join] refused: the release tag %s does not verify with docker/RELEASE_SIGNERS of this clone. git said:\n' "$tag" >&2
    printf '%s\n' "$out" | sed 's/^/        /' >&2
    printf '        Reading, for anyone: git -c gpg.ssh.allowedSignersFile=docker/RELEASE_SIGNERS verify-tag %s. Nothing was changed.\n' "$tag" >&2
    refusal_link update; exit 2
  fi
  return 0
}

verify_genesis_info(){
  # No GENESIS_URL is legitimate: the node kit may already carry a filled .env (see the config check
  # above), and node-join.sh enforces the hash from that file. Say so rather than skipping mutely.
  if [ -z "${GENESIS_URL:-}" ]; then
    if [ "${OWN_NODE:-1}" = "0" ]; then
      if [ "${DENDRA_ALLOW_UNVERIFIED_GENESIS:-0}" = "1" ]; then
        warn "--remote-rpc with no GENESIS_URL + DENDRA_ALLOW_UNVERIFIED_GENESIS=1 -> the chain identity is not verified (trusted network only)."
        return 0
      fi
      say "  [FAIL] --remote-rpc and no GENESIS_URL: nothing would check which chain this is."
      say "       Without a node kit there is no second line of defence — node-join.sh never runs in"
      say "       this mode, so this check is the only one, and it has nothing to check against."
      say "       Pass the operator's config (CONFIG_URL=<network-info.txt>), or set"
      say "       DENDRA_ALLOW_UNVERIFIED_GENESIS=1 for a network you already trust."
      die "--remote-rpc without GENESIS_URL -> refusing to serve a chain whose identity is unverified."
    fi
    say "  [i] no GENESIS_URL in this config -> genesis not checked here (the node kit enforces its own)"
    return 0
  fi
  if [ -z "${GENESIS_SHA256:-}" ]; then
    if [ "${DENDRA_ALLOW_UNVERIFIED_GENESIS:-0}" = "1" ]; then
      warn "GENESIS_SHA256 empty + DENDRA_ALLOW_UNVERIFIED_GENESIS=1 -> anti-MITM verification disabled (trusted network only)."
      return 0
    fi
    say "  [FAIL] this config carries GENESIS_URL but no GENESIS_SHA256."
    say "       A network-info.txt without the hash cannot be verified — and that is exactly what a"
    say "       forged one would look like. Obtain the sha independently — security@dendranetwork.com,"
    say "       or a node you already trust — and put it in GENESIS_SHA256,"
    say "       or set DENDRA_ALLOW_UNVERIFIED_GENESIS=1 for a network you already trust."
    die "genesis SHA256 missing from the config (anti-MITM) -> refusing to join blind."
  fi
  local tmp sha; tmp="$(mktemp)"
  if curl -fsSL "$GENESIS_URL" -o "$tmp" 2>/dev/null; then
    sha=$(sha256sum "$tmp" | cut -d' ' -f1)
    rm -f "$tmp"
    if [ "$sha" = "$GENESIS_SHA256" ]; then
      say "  [OK] genesis matches the hash published with it."
      # That is all it proves.
      # No wording here may claim network identity, because this check cannot establish it:
      # GENESIS_SHA256 arrives in the same network-info.txt as GENESIS_URL, over plain HTTP, from the
      # same host. Whoever can serve a forged genesis can serve the matching hash beside it, and this
      # check returns OK. What it does rule out: a corrupted download, a config that drifted from the
      # genesis it names, and an attacker who alters only one of the two.
      say "       It does not prove which network this is: the hash travels in the same file as the"
      say "       URL, over plain HTTP. It rules out a corrupted download and a config that drifted"
      say "       from its genesis — not an operator who serves you both."
      # The second source. `docker/GENESIS_SHA256` in the tree this script runs from names the genesis
      # this kit was published for, and it reaches you through the repository host, not through the host
      # that serves the genesis. Two hosts, one operator: this closes a forged genesis. It does not close
      # a forged operator (who holds both hosts), nor the other lines of network-info (trust point, RPC
      # endpoint, seeds), and no wording here may say more.
      # The pin holds one line per network, and the line read is the one of JOIN_CHAIN_ID: the chain id
      # that deploy/networks/<network>.conf of this clone declares for the network this run joins
      # (resolve_network), never one read from network-info. CHAIN_ID unlocks nothing: it travels in the
      # same network-info.txt as the genesis, and a config whose CHAIN_ID is not JOIN_CHAIN_ID is refused
      # before this point (check_network_chain_id). A line pinned for another network vouches for nothing
      # here: the first version of this block read line 1 whatever the network, so a tree that pins two
      # networks would have let a host serve the genesis of one as the other.
      # Four answers, never two: equal -> reported; different -> refuse; no line for this chain id -> refuse;
      # missing or malformed -> refuse as well, because every published path runs from a clone that carries
      # the file (its absence means a clone older than the pin, or an edited tree). The one named opt-out is
      # the same as above: DENDRA_ALLOW_UNVERIFIED_GENESIS=1.
      # The file is read by deploy/networks/genesis_pin.sh, the one reader of its format: a carriage return
      # (a Windows checkout) and uppercase hex are accepted, a stray word after the hash is malformed, not a
      # different genesis, and the message says which.
      local pin_f="${REPO:-}/docker/GENESIS_SHA256" pin_tool="${REPO:-}/deploy/networks/genesis_pin.sh"
      local pin_id="${JOIN_CHAIN_ID:-}" pin_sha="" pin_why pin_rc=2 pin_ok=0
      if [ -z "$pin_id" ]; then
        pin_why="no network is named for this run, so no line of it can be read (JOIN_CHAIN_ID is empty)"; pin_rc=3
      elif [ -r "$pin_f" ] && [ -r "$pin_tool" ]; then
        pin_why="$(bash "$pin_tool" get "$pin_id" < "$pin_f" 2>/dev/null)"; pin_rc=$?
      else
        pin_why="$pin_f or its reader $pin_tool is not readable"
      fi
      if [ "$pin_rc" = 0 ]; then pin_sha="$pin_why"; pin_ok=1; fi
      if [ "$pin_ok" = 1 ] && [ "$pin_sha" = "$sha" ]; then
        say "  [OK] the served genesis is the one the published kit names (docker/GENESIS_SHA256, chain '$pin_id'):"
        say "       clone from the repository host, genesis from $GENESIS_URL -- two hosts, one operator."
      elif [ "${DENDRA_ALLOW_UNVERIFIED_GENESIS:-0}" = "1" ]; then
        if [ "$pin_ok" = 1 ]; then
          warn "the served genesis ($sha) is not the one docker/GENESIS_SHA256 names for chain '$pin_id' ($pin_sha) + DENDRA_ALLOW_UNVERIFIED_GENESIS=1 -> joining a chain the published kit does not name (trusted network only)."
        else
          warn "docker/GENESIS_SHA256 names no genesis for chain '${pin_id:-<no network>}' in this tree (${pin_why:-unreadable}) + DENDRA_ALLOW_UNVERIFIED_GENESIS=1 -> the served genesis is not cross-checked against the published kit (trusted network only)."
        fi
      elif [ "$pin_rc" = 1 ]; then
        say "  [FAIL] docker/GENESIS_SHA256 in this tree pins no genesis for chain '$pin_id', the network this run joins."
        say "       It pins other networks only: this clone predates the publication of that network, or names another one."
        say "       Update:  $(kit_update_hint)"
        say "       or set DENDRA_ALLOW_UNVERIFIED_GENESIS=1 for a network you already trust."
        die "no genesis pinned for chain '$pin_id' in this tree -> refusing to join a chain the published kit does not name."
      elif [ "$pin_ok" != 1 ]; then
        say "  [FAIL] docker/GENESIS_SHA256 is missing or malformed in this tree (${pin_why:-unreadable})."
        say "       Every published path runs from a clone that carries it: yours predates its publication, or was edited."
        say "       Update:  $(kit_update_hint)"
        say "       or set DENDRA_ALLOW_UNVERIFIED_GENESIS=1 for a network you already trust."
        die "no readable genesis pin in this tree -> refusing to join a chain the published kit cannot vouch for."
      else
        say "  [FAIL] the served genesis ($sha) is not the one the published kit names ($pin_sha, chain '$pin_id')."
        say "       Most likely: your copy of the kit predates a network relaunch -> $(kit_update_hint)."
        say "       Or the kit has not been republished yet after a relaunch: look at the last change to docker/GENESIS_SHA256 before writing to anyone."
        say "       If it still differs, this host serves a genesis the published kit does not name: stop, and write to security@dendranetwork.com."
        die "genesis differs from the one pinned in docker/GENESIS_SHA256 -> refusing to join a chain the published kit does not name."
      fi
    else
      die "published genesis SHA256 != expected ($GENESIS_SHA256) -> altered network / possible MITM. Get the sha from a second source (security@dendranetwork.com, or a node you already trust) before doing anything else."
    fi
  else
    # Never a silent skip: an unreachable genesis would leave the operator believing the check had passed.
    rm -f "$tmp"
    die "could not download the genesis at $GENESIS_URL -> the network identity cannot be verified. Check the URL, or the operator's host."
  fi
}

cron_add_line(){
  local mark="$1" line="$2" what="$3" detail="${4:-}" obsolete="${5:-}" entry d
  d="$(mktemp -d)" || { say "  [!] no temporary directory: the crontab is left as it is. Add this line yourself:  $line"; return 1; }
  if crontab -l > "$d/tab" 2> "$d/err"; then :
  elif grep -qi 'no crontab' "$d/err" 2>/dev/null; then : > "$d/tab"
  else
    say "  [!] the crontab could not be read, so it is not rewritten (writing it back replaces it whole)."
    say "      Add this line yourself:  $line"
    rm -rf "$d"; return 1
  fi
  if [ -n "$obsolete" ]; then
    while IFS= read -r entry || [ -n "$entry" ]; do
      # shellcheck disable=SC2053  # $obsolete is a glob pattern on purpose: an entry that matches it is dropped
      [[ "$entry" == $obsolete ]] || printf '%s\n' "$entry"
    done < "$d/tab" > "$d/new"
  else
    cp "$d/tab" "$d/new"
  fi
  if grep -qF -- "$mark" "$d/new" && cmp -s "$d/tab" "$d/new"; then
    say "  [OK] $what already scheduled (crontab)"
    rm -rf "$d"; return 0
  fi
  if ! grep -qF -- "$mark" "$d/new"; then
    [ -s "$d/new" ] && [ -n "$(tail -c1 "$d/new")" ] && printf '\n' >> "$d/new"
    printf '%s\n' "$line" >> "$d/new"
  fi
  if crontab "$d/new" 2>/dev/null; then
    say "  [OK] $what scheduled (crontab${detail:+, $detail})"
    rm -rf "$d"; return 0
  fi
  say "  [!] could not write the crontab. Add this line yourself:"
  say "        $line"
  rm -rf "$d"; return 1
}

VH_SCRIPT="$REPO/deploy/validator_health.sh"
install_health_cron(){
  local alert="$NODE_KIT/validator-health.ALERT" obsolete=""
  local log_cmd="bash $VH_SCRIPT --cron $alert"
  [ -n "${DENDRA_NODE:-}" ] && log_cmd="DENDRA_NODE=$DENDRA_NODE $log_cmd"
  say ""
  say "  Alert file : $alert"
  say "               It does not exist while everything is fine. If it appears, your validator has a"
  say "               problem and the file contains the full report. Nothing else to watch."
  command -v crontab >/dev/null 2>&1 || {
    say "  [!] no crontab on this host — schedule this yourself, or a jail can sit unnoticed for days:"
    say "        $log_cmd"
    return 0
  }
  # Cron runs with a minimal PATH and this check
  # needs curl and python3/jq resolved the way the operator's shell resolves them.
  case "$VH_SCRIPT$alert${DENDRA_NODE:-}" in
    *[!A-Za-z0-9/._:@,-]*)
      say "  [!] This path or node address needs quoting in cron. Schedule the watch yourself: $log_cmd"
      return 0 ;;
  esac
  if [ "$NODE_KIT" = "$REPO/deploy/node-kit" ]; then
    obsolete="43 \* \* \* \* bash -lc '?(DENDRA_NODE=* )bash $VH_SCRIPT --cron $REPO/deploy/testnet-node/validator-health.ALERT'"
  fi
  cron_add_line "bash $VH_SCRIPT --cron $alert'" "43 * * * * bash -lc '$log_cmd'" "hourly jail watch" "minute 43" "$obsolete" \
    || say "      Without it a jail can sit unnoticed for days."
}

_jail_params_cmds(){
  local host rest
  if [ -n "${DENDRA_REST:-}" ]; then rest="${DENDRA_REST%/}"
  elif [ -n "${DENDRA_NODE:-}" ]; then host="${DENDRA_NODE#*://}"; host="${host%%:*}"; rest="http://$host:1317"
  else rest=""; fi
  say "      docker compose -f $NODE_KIT/docker-compose.yml exec -T node dendrad query slashing params -o json"
  say "                                            # once your node is up — always available"
  [ -n "$rest" ] && say "      curl -s $rest/cosmos/slashing/v1beta1/params   # from any machine, if the operator exposes the API"
}

validator_health_notice(){
  # This branch exists for clones without the health script. A one-line "missing, no jail watch
  # installed" would leave the operator with a warning and no way to act on it, so the fallback hands
  # over the chain reads the script would have made.
  [ -f "$VH_SCRIPT" ] || {
    warn "deploy/validator_health.sh is not in this checkout — no automatic jail watch can be installed."
    say  "      Read your downtime exposure off the chain yourself, and put a reminder in your own"
    say  "      monitoring: a jailed validator keeps running and stops earning, with no local symptom."
    _jail_params_cmds
    say  "      signed_blocks_window minus round(signed_blocks_window x min_signed_per_window) is how"
    say  "      many blocks you may miss inside one window; the one after that jails you. The product"
    say  "      alone is how many you must sign, which is a different number as soon as the ratio"
    say  "      leaves 0.5 — cosmos-sdk x/slashing/keeper/infractions.go, maxMissed := signedBlocksWindow"
    say  "      - MinSignedPerWindow(), jailing when MissedBlocksCounter > maxMissed."
    say  "      slash_fraction_downtime is what a jail costs; downtime_jail_duration is how long it lasts."
    return 0
  }
  say ""
  say "  =================================================================="
  say "  Being jailed is the default outcome of unplanned downtime."
  say "  Miss enough consecutive blocks and the chain jails your validator and takes a percentage of"
  say "  your stake — any outage that outlasts the window is enough. Nothing warns you:"
  say "  your node keeps running, it simply stops being in the consensus set. The exact figures for"
  say "  this chain are printed below, read from the chain itself rather than repeated here:"
  say ""
  say "      bash $VH_SCRIPT                     # identifies your validator from this node"
  say "      bash $VH_SCRIPT dendravaloper1...   # or name it explicitly, from any machine"
  say "  =================================================================="
  # CRLF-safe invocation (the runbooks pipe scripts through `tr -d '\r'`), and DENDRA_HEALTH_CMD so the
  # commands it prints name the repository path rather than the temporary one it is running from.
  local _t; _t="$(mktemp)"
  tr -d '\r' < "$VH_SCRIPT" > "$_t" 2>/dev/null
  DENDRA_HEALTH_REPO="$REPO" DENDRA_HEALTH_CMD="bash $VH_SCRIPT" bash "$_t" 2>&1 | sed 's/^/  | /'
  rm -f "$_t"
  say ""
  say "  A validator has not bonded yet at this point, so the report above says so and stops there."
  say "  Re-run it after create-validator: it then names your validator, your jail state and your margin."
  install_health_cron
}

NODE_IMAGE_RE='^ghcr\.io/dendranetwork/dendra-node@sha256:[0-9a-f]{64}$'
BUILT_FOR_RE='^# built-for: kit_version=([0-9]+) consensus_epoch=([0-9]+) release=(v[0-9]+\.[0-9]+\.[0-9]+)$'
image_pin(){
  IMAGE_PIN=""; IMAGE_STATE=none; IMAGE_WHY=""
  local name="docker/$1" key="$2" re="$3" f lines n v
  f="${REPO:-}/$name"
  if [ ! -r "$f" ]; then
    IMAGE_WHY="$name is not in this tree"; return 0
  fi
  # A Windows checkout adds a CR; comment and blank lines carry no value.
  lines="$(tr -d '\r' < "$f" | grep -vE '^[[:space:]]*(#|$)' || true)"
  n="$(printf '%s' "$lines" | grep -c . || true)"
  if [ "${n:-0}" = 0 ]; then
    IMAGE_WHY="$name names no image yet (no release has been pinned)"; return 0
  fi
  IMAGE_STATE=refused
  if [ "$n" != 1 ]; then
    IMAGE_WHY="$name carries $n value lines where exactly one is expected"; return 0
  fi
  case "$lines" in
    "$key="*) v="${lines#"$key"=}" ;;
    *) IMAGE_WHY="$name is not of the form $key=<reference>"; return 0 ;;
  esac
  if [ -z "$v" ]; then
    IMAGE_STATE=none
    IMAGE_WHY="$name names no image yet (no release has been pinned)"; return 0
  fi
  if LC_ALL=C grep -Eq "$re" <<<"$v"; then
    IMAGE_PIN="$v"; IMAGE_STATE=pinned; return 0
  fi
  IMAGE_WHY="$name names '$v', which is not $4"
}

image_built_for(){
  local bf nb kv ce
  IMAGE_GATES_OK=0; IMAGE_GATES=""
  bf="$(tr -d '\r' < "${REPO:-}/docker/$1" 2>/dev/null | grep -E "$BUILT_FOR_RE" || true)"
  nb="$(printf '%s' "$bf" | grep -c . || true)"
  kv="$(head -1 "${REPO:-}/docker/KIT_VERSION" 2>/dev/null | tr -dc 0-9)"
  ce="$(head -1 "${REPO:-}/docker/CONSENSUS_EPOCH" 2>/dev/null | tr -dc 0-9)"
  if [ "${nb:-0}" != 1 ]; then
    IMAGE_WHY="docker/$1 pins an image without exactly one '# built-for:' line (${nb:-0} found): the gates it was built for are unknown"; return 0
  fi
  if [ -z "$kv" ] || [ -z "$ce" ]; then
    IMAGE_WHY="the gates of this tree (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) could not be read, so the pinned $2 image cannot be checked against them"; return 0
  fi
  [[ "$bf" =~ $BUILT_FOR_RE ]] || { IMAGE_WHY="docker/$1: its '# built-for:' line could not be read"; return 0; }
  if [ "$((10#${BASH_REMATCH[1]}))" != "$((10#$kv))" ] || [ "$((10#${BASH_REMATCH[2]}))" != "$((10#$ce))" ]; then
    IMAGE_WHY="the pinned $2 image was built for kit_version=${BASH_REMATCH[1]} consensus_epoch=${BASH_REMATCH[2]}, and this tree is kit_version=$kv consensus_epoch=$ce"; return 0
  fi
  IMAGE_GATES_OK=1; IMAGE_GATES="kit_version=$((10#$kv)) consensus_epoch=$((10#$ce))"
}
# tree_gates -> TREE_GATES: "kit_version=K consensus_epoch=E" read from docker/KIT_VERSION and
# docker/CONSENSUS_EPOCH (line 1 of each), or empty when either cannot be read.
tree_gates(){
  local kv ce
  TREE_GATES=""
  kv="$(head -1 "${REPO:-}/docker/KIT_VERSION" 2>/dev/null | tr -dc 0-9)"
  ce="$(head -1 "${REPO:-}/docker/CONSENSUS_EPOCH" 2>/dev/null | tr -dc 0-9)"
  [ -n "$kv" ] && [ -n "$ce" ] || return 0
  TREE_GATES="kit_version=$((10#$kv)) consensus_epoch=$((10#$ce))"
}
node_image_pin(){
  NODE_IMAGE_BUILT_FOR=""
  image_pin NODE_IMAGE DENDRA_NODE_IMAGE "$NODE_IMAGE_RE" "ghcr.io/dendranetwork/dendra-node@sha256:<64 lowercase hex>"
  NODE_IMAGE_PIN="$IMAGE_PIN"; NODE_IMAGE_STATE="$IMAGE_STATE"; NODE_IMAGE_WHY="$IMAGE_WHY"
  [ "$NODE_IMAGE_STATE" = pinned ] || return 0
  image_built_for NODE_IMAGE node
  if [ "$IMAGE_GATES_OK" != 1 ]; then
    NODE_IMAGE_STATE=refused; NODE_IMAGE_PIN=""; NODE_IMAGE_WHY="$IMAGE_WHY"; return 0
  fi
  # What node_compose_up writes beside the digest in the kit .env, so a later run can tell a pin of this
  # tree's gates from one an earlier release left there (node_env_image_reconcile).
  NODE_IMAGE_BUILT_FOR="$IMAGE_GATES"
}

image_platform(){
  local img host
  IMAGE_PLATFORM=unknown; IMAGE_WHY=""
  img="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$1" 2>/dev/null | tr -d '\r' || true)"
  host="$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}' 2>/dev/null | tr -d '\r' || true)"
  # A half-read value ("linux/" or "/amd64") is as unread as an empty one.
  case "$img" in /*|*/|"") img="" ;; esac
  case "$host" in /*|*/|"") host="" ;; esac
  if [ -z "$img" ] || [ -z "$host" ]; then
    IMAGE_WHY="the platform of the pinned $2 image (${img:-unread}) or of this Docker engine (${host:-unread}) could not be read"
    return 0
  fi
  if [ "$img" = "$host" ]; then
    IMAGE_PLATFORM=same; return 0
  fi
  IMAGE_PLATFORM=different
  IMAGE_WHY="the pinned $2 image is built for $img and this Docker engine runs $host"
}

# ================================================================ sync watch
# Why this is a progress watch and not a timeout.
#
# A fixed deadline on a sync is bound to be wrong. Replaying a chain from block 1 takes as long as the
# chain is long: on a host applying ~23 blocks per second, ~92 000 blocks need about an hour, and that
# number grows every day the network runs. Any wall-clock limit is therefore certain to fire on a node
# that is working, and the operator, told to "check SEEDS/network", looks at something that is not the
# cause.
#
#  (a) A duration cannot tell "slow" from "dead". The chain only grows, hosts differ by an order of
#      magnitude in disk throughput, and any constant is wrong for somebody, today or in a month when
#      the chain is twice as long. What separates the two cases is progression. So the bound below is on
#      time without a new block, never on total time: a sync that crawls is waited on for as long as it
#      moves forward, and one that has stopped is reported in minutes rather than in half an hour.
#
#  (b) The old message named a cause the measurement contradicts. "check SEEDS/network" sent the
#      operator to inspect peers and firewall, while the one fact that mattered was never said: the
#      container keeps syncing after this script returns. So the failure path reports what was observed
#      (height reached, network head, rate this node actually sustained, how long since the height last
#      moved) and says explicitly that nothing is lost.
#
#  (c) A textual predicate on JSON cannot have three answers. The old line grepped the status output for
#      `"catching_up": *(true|false)`. A failed `docker exec`, a node not yet listening, a status document
#      in an unexpected shape, and an encoder that omits a boolean worth false all produce the same empty
#      string. The reader below returns `unreadable` as a value of its own and never lets it count as
#      caught up.

# ---- reading a status document --------------------------------------------------------------------
# A real parser is preferred and a by-key text read is the documented fallback, announced when it is
# used. This kit does not require an interpreter (see warn_model_registry: it runs on hosts that carry
# neither jq nor python3), so demanding one here would turn a sync wait into a hard prerequisite.
# The fallback still answers three states, because what makes a probe unreadable is decided on the
# document (is this a status document at all), not on whether one field could be extracted from it.
_SYNC_JSON=""

# _status_fields RAW -> "<height> <true|false|absent>", or the single word NOSTATUS.
# Extraction only. It decides nothing: `absent` is reported as `absent` and the caller applies the
# proto3 rule, so the place where "omitted" becomes "false" is one line, in one function, below.
_status_fields(){
  local raw="$1"
  case "$raw" in *"{"*) raw="{${raw#*\{}";; *) printf 'NOSTATUS\n'; return 0;; esac
  case "$_SYNC_JSON" in
    python3)
      printf '%s' "$raw" | python3 -c '
import json,sys
raw=sys.stdin.read()
try: d,_=json.JSONDecoder().raw_decode(raw)
except Exception: print("NOSTATUS"); raise SystemExit(0)
if isinstance(d,dict) and isinstance(d.get("result"),dict): d=d["result"]
s=None
if isinstance(d,dict):
    for k in ("sync_info","SyncInfo"):
        if isinstance(d.get(k),dict): s=d[k]; break
if s is None: print("NOSTATUS"); raise SystemExit(0)
try: h=int(str(s.get("latest_block_height",0)))
except Exception: h=0
if "catching_up" in s:
    v=s["catching_up"]; c="true" if (v is True or v=="true") else "false"
else:
    c="absent"
print("%d %s"%(h,c))
' 2>/dev/null
      ;;
    jq)
      # `.catching_up // "absent"` would be wrong, which is why `has` is used instead: jq treats
      # `false` as empty for the alternative operator, so a node that has caught up would be reported
      # as a node whose field is missing.
      printf '%s' "$raw" | jq -r '
        (if (type=="object" and has("result") and (.result|type)=="object") then .result else . end) as $d
        | ($d.sync_info // $d.SyncInfo) as $s
        | if ($s|type)!="object" then "NOSTATUS"
          else ((($s.latest_block_height // 0)|tostring) + " "
                + (if ($s|has("catching_up")) then ($s.catching_up|tostring) else "absent" end))
          end' 2>/dev/null
      ;;
    *)
      # Fallback: fields read by their key (never a count of occurrences, never a match on a whole
      # `"key": value` pair). The document is qualified first: no sync_info, no status.
      case "$raw" in *'"sync_info"'*|*'"SyncInfo"'*) : ;; *) printf 'NOSTATUS\n'; return 0;; esac
      local h c
      h="$(printf '%s' "$raw" | sed -nE 's/.*"latest_block_height"[[:space:]]*:[[:space:]]*"?([0-9]+)"?.*/\1/p' | head -1)"
      c="$(printf '%s' "$raw" | sed -nE 's/.*"catching_up"[[:space:]]*:[[:space:]]*"?(true|false)"?.*/\1/p' | head -1)"
      printf '%s %s\n' "${h:-0}" "${c:-absent}"
      ;;
  esac
}

# ---- The reader is checked before it is trusted -----------------------------------------------------
# A reader is picked here from what the host happens to carry, so at most one of the three branches
# above runs on any given machine, and the branch that runs on somebody else's machine may never have
# run on ours. A wrong option, a jq expression that does not compile, a python that is really python2:
# each returns nothing, which this loop would read as "unreadable" forever, turning into a 15-minute
# wait that ends in a false report. So the selected reader is made to answer a document whose correct
# answer is known, and a reader that fails its own fixture is not used.
# Fixture A is the RPC envelope (tests the `result` unwrap) and carries catching_up true.
# Fixture B is the bare `dendrad status` shape and carries catching_up false, the case a jq
# alternative operator silently swallows.
_SYNC_FIX_A='{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_hash":"AB12","latest_block_height":"55882","catching_up":true}}}'
_SYNC_FIX_B='{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"92405","earliest_block_height":"1","catching_up":false},"validator_info":{"voting_power":"0"}}'
_sync_reader_ok(){
  [ "$(_status_fields "$_SYNC_FIX_A")" = "55882 true" ] || return 1
  [ "$(_status_fields "$_SYNC_FIX_B")" = "92405 false" ] || return 1
}
# --- The age of the last block: the only value that tells a live chain from a stopped one ----------
# `catching_up=false` does not say the chain is advancing: it says this node has applied everything
# it was offered. A network that stopped seven hours ago answers like a healthy one, and the node
# really is synchronised, with a dead chain. The height does not help either: it is high, just
# motionless. The one quantity that separates the two is the block timestamp.
#
# This reader returns that timestamp in epoch seconds, never an age: the age is computed by the caller
# through `_sync_now`, the clock already indirected for the bench. A reader calling its own clock would
# be untestable, and three branches with three clocks would be three places for a defect.
#
# It can return `?`. Converting an ISO date to epoch in portable shell is not a given: `date -d` is a
# GNU extension. A host without python3, without jq and without GNU date cannot date the block, and `?`
# is returned, which the caller displays as unknown and never reads as fresh. Same rule as everywhere
# here: a field absent means zero, while not having been able to find out is a distinct sentinel.
# That `?` must not disqualify the `_status_fields` reader: dating the block is a supplement, reading
# the height is the service. So this function has its own probe, apart from `_sync_reader_ok`.
_status_block_epoch(){
  local raw="$1" ts
  case "$raw" in *"{"*) raw="{${raw#*\{}";; *) printf '?\n'; return 0;; esac
  case "$_SYNC_JSON" in
    python3)
      printf '%s' "$raw" | python3 -c '
import calendar,json,re,sys
raw=sys.stdin.read()
try: d,_=json.JSONDecoder().raw_decode(raw)
except Exception: print("?"); raise SystemExit(0)
if isinstance(d,dict) and isinstance(d.get("result"),dict): d=d["result"]
s=None
if isinstance(d,dict):
    for k in ("sync_info","SyncInfo"):
        if isinstance(d.get(k),dict): s=d[k]; break
if s is None: print("?"); raise SystemExit(0)
t=s.get("latest_block_time")
if not isinstance(t,str) or not t: print("?"); raise SystemExit(0)
m=re.match(r"^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2}):(\d{2})", t)
if not m: print("?"); raise SystemExit(0)
print(calendar.timegm(tuple(int(x) for x in m.groups())+(0,0,0)))
' 2>/dev/null || printf '?\n'
      ;;
    jq)
      # `[.]` and not a backslash escape: jq 1.8 refuses one it does not know inside a string literal, and
      # the whole branch then answered `?`.
      # The fractional seconds are stripped before conversion: `fromdateiso8601` rejects
      # `...:26.772062712Z` and would raise, i.e. yield `?`, on a readable document.
      printf '%s' "$raw" | jq -r '
        (if (type=="object" and has("result") and (.result|type)=="object") then .result else . end) as $d
        | ($d.sync_info // $d.SyncInfo) as $s
        | if ($s|type)!="object" or (($s.latest_block_time // "")|type)!="string"
             or ($s.latest_block_time // "")=="" then "?"
          else (try (($s.latest_block_time|sub("[.][0-9]+";"")|sub("[+-][0-9]{2}:[0-9]{2}$";"Z")
                     |(if endswith("Z") then . else .+"Z" end))|fromdateiso8601|tostring)
                catch "?")
          end' 2>/dev/null || printf '?\n'
      ;;
    *)
      # Fallback: the string is extracted by its key, then handed to `date`. If that `date` is not
      # GNU it rejects `-d` and `?` is returned, an admission rather than an approximation.
      case "$raw" in *'"latest_block_time"'*) : ;; *) printf '?\n'; return 0;; esac
      ts="${raw#*\"latest_block_time\"}"; ts="${ts#*:}"; ts="${ts#*\"}"; ts="${ts%%\"*}"
      case "$ts" in [0-9][0-9][0-9][0-9]-*) : ;; *) printf '?\n'; return 0;; esac
      date -u -d "$ts" +%s 2>/dev/null || printf '?\n'
      ;;
  esac
}


# Past this, a last block stops being proof of life. The value is an order of magnitude, stated as
# such, not a derivation: the interval between blocks is fixed by no consensus parameter (it emerges
# from `timeout_commit` and from propagation), so no number on the chain turns into this threshold.
# 300 s lets a hiccup, a restart or a slightly skewed clock through, and does not let a stop through.
# The comparison brings the clock of the joining machine into the verdict: a host with a wrong date
# sees an old block that is not old. That is why this finding warns and blocks nothing: the node
# itself is up to date.
: "${DENDRA_STALE_BLOCK_SECS:=300}"

_SYNC_READER_PICKED=0
_sync_pick_reader(){
  [ "$_SYNC_READER_PICKED" = 1 ] && return 0
  _SYNC_READER_PICKED=1
  local c
  for c in python3 jq __by_key__; do
    case "$c" in
      python3|jq) command -v "$c" >/dev/null 2>&1 || continue; _SYNC_JSON="$c";;
      *) _SYNC_JSON="";;
    esac
    if _sync_reader_ok; then
      [ -n "$_SYNC_JSON" ] || warn "neither python3 nor jq on this host: the sync check reads the status fields by key from the text. It still tells 'caught up' from 'still syncing' from 'unreadable' — install jq if you want the document parsed."
      return 0
    fi
    warn "the '$c' status reader failed its own fixture (a document whose answer is known) -> trying the next reader."
  done
  _SYNC_JSON=""
  warn "no working status reader on this host. The sync wait will report 'unreadable' rather than guess — install jq or python3."
  return 1
}

# _sync_state RAW -> "<state> <height> <catching_up>"
#   state  : synced | syncing | unreadable   <- three answers. `unreadable` is a sentinel of its own.
#   height : an integer inside a document that parsed; `?` when there is no document to read.
#
# The zero rule, applied twice and in opposite directions:
#   - Inside a document that parsed, an omitted boolean is the zero of its type, i.e. false. Absent and
#     false are the same claim and get the same treatment.
#   - But `catching_up` false is not sufficient, because `latest_block_height` is a uint and gets
#     omitted at zero too. A node that has applied nothing reports, by omission alone, "height 0, not
#     catching up", which read literally announces a finished sync at block zero. So the claim is
#     bounded from below: caught up requires 0 < height, not merely "not catching up".
_sync_state(){
  local f h c state
  f="$(_status_fields "$1")"
  case "$f" in ''|NOSTATUS*) printf 'unreadable ? ?\n'; return 0;; esac
  h="${f%% *}"; c="${f##* }"
  case "$h" in ''|*[!0-9]*) printf 'unreadable ? ?\n'; return 0;; esac
  case "$c" in true|false|absent) : ;; *) printf 'unreadable ? ?\n'; return 0;; esac
  if [ "$c" != "true" ] && [ "$h" -gt 0 ]; then state=synced; else state=syncing; fi
  printf '%s %s %s\n' "$state" "$h" "$c"
}

# ---- probes ----------------------------------------------------------------------------------------
# stderr is captured, not discarded: some SDK builds print `status` on stderr, and `2>/dev/null` on a
# probe turns "the answer went to the other stream" into "the node never answered". Everything before
# the first brace is dropped by the reader, so a docker warning in front of the document is harmless.
_probe_node_status(){ docker compose -f "$NODE_KIT/docker-compose.yml" exec -T node dendrad status 2>&1; }

# The network head, from the operator's public RPC. Best effort by design: it decorates the report and
# never decides anything, so `?` (not a number, not a zero) is what an unanswered RPC yields.
_probe_net_head(){
  local rpc raw line
  rpc="${DENDRA_NODE:-}"; [ -n "$rpc" ] || { printf '?'; return 0; }
  rpc="${rpc/tcp:\/\//http://}"
  raw="$(curl -fsS -m 8 "$rpc/status" 2>/dev/null)" || { printf '?'; return 0; }
  line="$(_sync_state "$raw")"
  case "$line" in unreadable*) printf '?';; *) line="${line#* }"; printf '%s' "${line%% *}";; esac
}

# The bench has to drive the shipped loop, not a copy of it: a bench that re-implements the decision
# proves things about the copy. So the probe, the head and the clock are indirected. The indirection is
# honoured only under DENDRA_SELFTEST=1, and none of these names is in the CONFIG_URL allow-list, so no
# downloaded network-info.txt can reach them.
_sync_probe(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ] && [ -n "${DENDRA_SELFTEST_PROBE:-}" ]; then "$DENDRA_SELFTEST_PROBE"; return 0; fi
  _probe_node_status
}
_sync_head(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ] && [ -n "${DENDRA_SELFTEST_HEAD:-}" ]; then printf '%s' "$DENDRA_SELFTEST_HEAD"; return 0; fi
  _probe_net_head
}
_sync_now(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ] && [ -n "${DENDRA_SELFTEST_CLOCK:-}" ]; then
    cat "$DENDRA_SELFTEST_CLOCK" 2>/dev/null || printf '0'
    return 0
  fi
  date +%s
}
_sync_nap(){ [ "${DENDRA_SELFTEST:-0}" = "1" ] && return 0; sleep "$1"; }

# ---- State sync, seen from the log: what a height of 0 cannot say -----------------------------------------
# While a snapshot is restored the node reports height 0, for as long as the restore takes, and then
# jumps to the snapshot's height. Read from the height alone, a restore is a stall. What moves meanwhile is
# the node's log, so at height 0 a new restore line counts as progress and resets the stall clock.
# The lines are CometBFT's own (statesync/syncer.go). A progress line only ever extends the wait. A failure
# line can shorten it, and that is a deliberate decision. wait_for_sync stops on two conditions together:
# at least DENDRA_SYNC_RESTORE_FAILS failure lines in the window it reads (the last DENDRA_SYNC_LOG_TAIL
# lines of the log), and no advance line after the last of them. An advance line (a snapshot accepted, a
# chunk fetched or applied, the app verified, the snapshot restored) is written only while a snapshot is
# being restored. So three snapshots rejected and a fourth one restoring is not stopped: its chunks come
# after the last failure. A restore that keeps failing is stopped by a read that falls between one
# attempt's failure and the next attempt's acceptance; a read that falls inside an attempt waits for the
# next one. A phrasing that changes with a CometBFT release costs patience (the stall clock runs as before)
# or reads as no failure at all; it cannot invent one. --timestamps makes every line distinct, so "a new
# line" is a comparison of the last one with the last one seen.
SS_LOG_PROGRESS='Discovered new snapshot|Offering snapshot to ABCI app|Snapshot accepted, restoring|Fetching snapshot chunk|Applied snapshot chunk to ABCI app|Verified ABCI app|Snapshot restored'
SS_LOG_ADVANCE='Snapshot accepted, restoring|Fetching snapshot chunk|Applied snapshot chunk to ABCI app|Verified ABCI app|Snapshot restored'
SS_LOG_FAILURE='Snapshot rejected|Snapshot format rejected|Snapshot senders rejected|Snapshot sender rejected|Timed out waiting for snapshot chunks|Timed out validating snapshot|failed to fetch and verify|appHash verification failed|No valid peers found for snapshot'
SS_LOG_DISCOVERY='Discovering snapshots'
# The refusal of this tree's binary to run the state the node holds, as the message of an error line: the consensus
# epoch guard (chain/app/epoch_guard.go), or x/upgrade while a plan of this tree is pending in that state. The
# level is read where the logger writes it, after the compose prefix, the timestamp and the time (colour codes may
# wrap each), or as the first key of a JSON line, so a field value that spells the same words never matches.
SS_LOG_REFUSAL_MSG='(consensus epoch guard: |BINARY UPDATED BEFORE TRIGGER! )'
SS_LOG_REFUSAL='^([A-Za-z0-9_.-]+ +[|] )?([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z )?([^ ]+ [^ ]{0,5}ERR[^ ]{0,4} [^ ]{0,4}|[{]"level":"error",.*"message":")'"$SS_LOG_REFUSAL_MSG"
# Same indirection as the probes above; under DENDRA_SELFTEST=1 without the seam it reads nothing, so a
# bench never reads the logs of a real node that happens to share the project name.
_sync_logs(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ]; then
    [ -n "${DENDRA_SELFTEST_SYNCLOGS:-}" ] || return 1
    "$DENDRA_SELFTEST_SYNCLOGS"; return $?
  fi
  docker compose -f "$NODE_KIT/docker-compose.yml" logs --timestamps --no-color --tail "$DENDRA_SYNC_LOG_TAIL" node 2>/dev/null
}
# _ss_log_scan -> SS_LOG (restored|offered|discovering|silent|unread), SS_LOG_LAST (the last restore line),
# SS_LOG_FAIL (the last restore failure line), SS_LOG_NFAIL (how many failure lines the window holds),
# SS_LOG_FAIL_OPEN (1 when no advance line follows the last failure line, 0 otherwise or without failure),
# SS_LOG_REFUSED (the last line where this tree's binary refuses the state the node holds, SS_LOG_REFUSAL).
# Four states read, and `unread` is not `silent`.
_ss_log_scan(){
  local lg nf na
  SS_LOG=unread; SS_LOG_LAST=""; SS_LOG_FAIL=""; SS_LOG_NFAIL=0; SS_LOG_FAIL_OPEN=0; SS_LOG_REFUSED=""
  lg="$(_sync_logs)" || return 0
  [ -n "$lg" ] || return 0
  SS_LOG_REFUSED="$(printf '%s\n' "$lg" | grep -E "$SS_LOG_REFUSAL" | tail -1)"
  SS_LOG_LAST="$(printf '%s\n' "$lg" | grep -E "$SS_LOG_PROGRESS" | tail -1)"
  SS_LOG_FAIL="$(printf '%s\n' "$lg" | grep -E "$SS_LOG_FAILURE" | tail -1)"
  # `grep -c` prints 0 and returns 1 when nothing matches: the count is read, never completed by a second 0.
  SS_LOG_NFAIL="$(printf '%s\n' "$lg" | grep -cE "$SS_LOG_FAILURE")"
  # Line numbers of the last failure and of the last advance line, 0 when there is none.
  nf="$(printf '%s\n' "$lg" | grep -nE "$SS_LOG_FAILURE" | tail -1 | cut -d: -f1)"
  na="$(printf '%s\n' "$lg" | grep -nE "$SS_LOG_ADVANCE" | tail -1 | cut -d: -f1)"
  if [ -n "$nf" ] && [ "$nf" -gt "${na:-0}" ]; then SS_LOG_FAIL_OPEN=1; fi
  if grep -qF 'Snapshot restored' <<<"$lg"; then SS_LOG=restored
  elif [ -n "$SS_LOG_LAST" ]; then SS_LOG=offered
  elif grep -qF "$SS_LOG_DISCOVERY" <<<"$lg"; then SS_LOG=discovering
  else SS_LOG=silent; fi
  return 0
}

# ---- The fork detector -----------------------------------------------------------------------------
# A node can be up, peered, and never able to follow this chain. When the binary it was built from
# applies a block to a different result than the network did, CometBFT rejects that block, drops the
# peer, reconnects, and starts over, forever. The height freezes. From the inside this looks like a
# slow disk or a slow link, so a sync wait that reads only height and catching_up cannot tell the two
# apart, and reports the reassuring one.
# A single transaction is enough to cause it: one the chain refuses and a stale binary accepts leaves
# the two sides holding different state from that block onward.
#
# The obvious comparison is a false negative.
# Comparing the block headers this node already holds with the network's would always agree: a node
# stops at the last block it accepted, so every header it owns predates the disagreement. The value that
# differs is the state computed after that block. A CometBFT header for height h carries the application
# hash of the state before h was applied (what height h-1 left behind); the state after h is published
# only in the header of h+1. On this node, the state after its last block is answered by the application
# itself, in /abci_info, and the height it belongs to comes in the same document. So the comparison is
# asymmetric on purpose:
#     local  /abci_info         -> response.last_block_height    h, and
#                                  response.last_block_app_hash  (base64: state after h, as computed here)
#     public /block?height=h+1  -> block.header.app_hash          (hex: state after h, as the network published it)
#
# Not /status. Its `sync_info.latest_app_hash` is the app_hash of the header at latest_block_height, the
# state after h-1, one block earlier than the network side above. Read here, it makes every healthy node
# whose height stays still for one report interval compare two different states and report a fork, with
# the advice not to bond and `down -v` in the report. On the public RPC, at one height,
# /status latest_app_hash equals the header of that height, and /abci_info last_block_app_hash, decoded,
# equals the header of the next one. The fixtures below are those documents.
#
# Three answers, never two. `unknown` is a verdict of its own and is never folded into `agree`, nor into
# `fork`: an unread side costs nothing on a path that is already failing, while a guess costs an operator
# a bond placed on a fork, or a node home destroyed for a disagreement that does not exist.

# _apphash RAW -> the application hash in the header of a /block document, uppercased, or NOHASH.
#                 The network half only. A /status document is not read here, on purpose: its
#                 `latest_app_hash` is a header's hash too, but the header of this node's last block,
#                 the state one block earlier than the one compared (see above). Any document that is
#                 not a block answers NOHASH, and fixture S below holds every branch to it.
_FORK_JSON=""
_apphash(){
  local raw v; raw="$1"
  # Same prologue as `_status_fields`, for the same reason: a probe's stream can carry warnings ahead of
  # the document ("the attribute `version` is obsolete"), and a reader without this line returns NOHASH,
  # i.e. `unknown`, on a good document. Measured: the clean document answered, the same document behind
  # one warning line did not.
  case "$raw" in *"{"*) raw="{${raw#*\{}";; *) printf 'NOHASH\n'; return 0;; esac
  case "$_FORK_JSON" in
    python3)
      printf '%s' "$raw" | python3 -c '
import json,re,sys
raw=sys.stdin.read()
try: d,_=json.JSONDecoder().raw_decode(raw)
except Exception: print("NOHASH"); raise SystemExit(0)
if isinstance(d,dict) and isinstance(d.get("result"),dict): d=d["result"]
v=""
b=d.get("block") if isinstance(d,dict) else None
h=b.get("header") if isinstance(b,dict) else None
if isinstance(h,dict) and isinstance(h.get("app_hash"),str): v=h["app_hash"]
print(v.upper() if re.fullmatch("[0-9A-Fa-f]+",v) else "NOHASH")
' 2>/dev/null
      ;;
    jq)
      { printf '%s' "$raw" | jq -r '
        (if (type=="object" and has("result") and (.result|type)=="object") then .result else . end) as $d
        | ((($d | .block? | .header? | .app_hash?) // "")) as $v
        | if ($v|type)!="string" or ($v|length)==0 then "NOHASH"
          elif ([$v|explode|.[]|select((. < 48 or . > 57) and (. < 65 or . > 70) and (. < 97 or . > 102))]|length)>0 then "NOHASH"
          else ($v|ascii_upcase) end' 2>/dev/null || printf 'NOHASH\n'; } | head -1
      ;;
    *)
      # Read by its key, never by counting occurrences, and the first occurrence, never the last. In a
      # /block document the header comes first; a later "app_hash" can only belong to another header
      # (one carried by evidence), and a greedy match would read that one.
      v="$(printf '%s' "$raw" | grep -oE '"app_hash"[[:space:]]*:[[:space:]]*"[0-9A-Fa-f]+"' | head -1 | cut -d'"' -f4)"
      if [ -n "$v" ]; then printf '%s' "$v" | tr 'a-f' 'A-F'; printf '\n'; else printf 'NOHASH\n'; fi
      ;;
  esac
}

# _abci_pair RAW -> "<height> <HASH>" out of one /abci_info document: the height of the last block the
#                   application committed and the hash of the state that block left, decoded from base64
#                   to uppercase hex; "<height> NOHASH" when the hash is absent or does not decode; NOABCI
#                   when the document is not an /abci_info answer or its height does not read.
#   Zero rule: `last_block_height` is an int64 that proto3 omits at zero, so an absent height inside an
#   answer that parsed reads 0 ("nothing committed", which the verdict refuses), never a height borrowed
#   from elsewhere. An empty hash is omitted the same way and reads NOHASH.
#   Not jq's `@base64d`. It decodes into a UTF-8 string, so every byte that is not valid UTF-8 comes back
#   as U+FFFD: measured with the jq of the chain image, the first three bytes of a real hash read
#   [34, 65533, 65533]. Two different hashes could then read the same, a fork read as an agreement.
#   Every branch decodes the 6-bit groups itself, and the fixtures hold each one to a real answer.
_abci_pair(){
  local raw h v x core pad ok
  raw="$1"
  case "$raw" in *"{"*) raw="{${raw#*\{}";; *) printf 'NOABCI\n'; return 0;; esac
  case "$_FORK_JSON" in
    python3)
      printf '%s' "$raw" | python3 -c '
import base64,binascii,json,re,sys
raw=sys.stdin.read()
try: d,_=json.JSONDecoder().raw_decode(raw)
except Exception: print("NOABCI"); raise SystemExit(0)
if isinstance(d,dict) and isinstance(d.get("result"),dict): d=d["result"]
r=d.get("response") if isinstance(d,dict) else None
if not isinstance(r,dict): print("NOABCI"); raise SystemExit(0)
h=r.get("last_block_height","0")
if isinstance(h,bool) or not isinstance(h,(str,int)) or not re.fullmatch("[0-9]+",str(h)):
    print("NOABCI"); raise SystemExit(0)
v=r.get("last_block_app_hash","")
x="NOHASH"
if isinstance(v,str) and v:
    try: b=base64.b64decode(v+"="*(-len(v)%4),validate=True)
    except (binascii.Error,ValueError): b=b""
    if b: x=b.hex().upper()
print(str(int(str(h)))+" "+x)
' 2>/dev/null
      ;;
    jq)
      { printf '%s' "$raw" | jq -r '
        def b64hex:
          (rtrimstr("=") | rtrimstr("=") | explode
           | map(if . >= 65 and . <= 90 then . - 65
                 elif . >= 97 and . <= 122 then . - 71
                 elif . >= 48 and . <= 57 then . + 4
                 elif . == 43 then 62 elif . == 47 then 63 else -1 end)) as $q
          | if ($q|length) == 0 or ($q|length) % 4 == 1 or ([$q[] | select(. < 0)] | length) > 0 then ""
            else [range(0; $q|length; 4) as $i
                  | $q[$i:$i+4] as $g
                  | (($g + [0,0,0])[0:4]) as $p
                  | ($p[0]*262144 + $p[1]*4096 + $p[2]*64 + $p[3]) as $n
                  | ([($n/65536|floor), (($n/256|floor) % 256), ($n % 256)][0:(($g|length)-1)])[]]
                 | map([(./16|floor), (. % 16)] | map(if . < 10 then 48 + . else 55 + . end) | implode)
                 | join("")
            end;
        (if (type=="object" and has("result") and (.result|type)=="object") then .result else . end) as $d
        | (($d | .response?) // null) as $r
        | if ($r|type)!="object" then "NOABCI"
          else (($r.last_block_height // "0") | if type=="number" then tostring elif type=="string" then . else "x" end) as $h
          | if ($h|length)==0 or ([$h|explode|.[]|select(. < 48 or . > 57)]|length)>0 then "NOABCI"
            else ($r.last_block_app_hash // "") as $v
            | (if ($v|type)=="string" and ($v|length)>0 then ($v|b64hex) else "" end) as $x
            | ($h|tonumber|tostring) + " " + (if $x=="" then "NOHASH" else $x end)
            end
          end' 2>/dev/null || printf 'NOABCI\n'; } | head -1
      ;;
    *)
      # By key, from the text, when neither parser is there. Height and hash come out of the same text,
      # so they still describe one instant. Decoding needs `base64` and `od`: without them this branch
      # answers NOHASH, fails its fixture, and the verdict is `unknown`: reported, never guessed.
      case "$raw" in *'"response"'*) : ;; *) printf 'NOABCI\n'; return 0;; esac
      h=0
      case "$raw" in
        *'"last_block_height"'*)
          h="$(printf '%s' "$raw" | grep -oE '"last_block_height"[[:space:]]*:[[:space:]]*"?[0-9]+"?[[:space:]]*[,}]' | head -1 | tr -dc '0-9')"
          [ -n "$h" ] || { printf 'NOABCI\n'; return 0; }
          h="${h#"${h%%[!0]*}"}"; [ -n "$h" ] || h=0
          ;;
      esac
      v="$(printf '%s' "$raw" | grep -oE '"last_block_app_hash"[[:space:]]*:[[:space:]]*"[^"]*"' | head -1 | cut -d'"' -f4)"
      x=NOHASH
      case $(( ${#v} % 4 )) in 2) v="$v==";; 3) v="$v=";; esac
      core="${v%%=*}"; pad="${v#"$core"}"; ok=1
      [ -n "$core" ] || ok=0
      case "$core" in *[!A-Za-z0-9+/]*) ok=0;; esac
      case "$pad" in ''|=|==) : ;; *) ok=0;; esac
      [ $(( ${#v} % 4 )) -eq 0 ] || ok=0
      { command -v base64 >/dev/null 2>&1 && command -v od >/dev/null 2>&1; } || ok=0
      if [ "$ok" = 1 ]; then
        x="$(printf '%s' "$v" | base64 -d 2>/dev/null | od -A n -v -t x1 | tr -dc '0-9a-f' | tr 'a-f' 'A-F')"
        # The decoded length is derived from the text and checked: a decoder that stopped half-way, and
        # said so on a stream nobody reads, must not hand over a shorter hash as if it were whole.
        { [ -n "$x" ] && [ "${#x}" -eq $(( (${#v} / 4 * 3 - ${#pad}) * 2 )) ]; } || x=NOHASH
      fi
      printf '%s %s\n' "$h" "$x"
      ;;
  esac
}

# The readers are checked before they are trusted. A and S are the answers of one node at one height,
# B the header of the next block, all three read from the public RPC at one height (S and B trimmed to the
# fields that matter; B lowercased on purpose -- nothing guarantees two sources agree on case, and a
# case-sensitive comparison on hex invents forks). What each must answer:
#   A -> its height and its decoded hash, which is B's: a real agreement, read end to end;
#   S -> nothing, from either reader: its hash is the header of its own height, and reading it is the
#        defect described above;
#   N -> nothing: a reader that returned the empty string on a document carrying no hash would make two
#        unreadable sides compare equal -- a fork reported as an agreement, on the reassuring side;
#   E -> its height and NOHASH: an answer whose hash is omitted carries no hash.
_FORK_FIX_A='{"jsonrpc":"2.0","id":-1,"result":{"response":{"data":"dendra","version":"v0.1.7-81-g20e34d4","last_block_height":"25507","last_block_app_hash":"IpSBD5xbhEDUKjDwPpmYyySbPJiJu3P2AgnnwcGAOjI="}}}'
_FORK_FIX_B='{"jsonrpc":"2.0","id":-1,"result":{"block_id":{"hash":"497996439DBE5DB6DF90B89434508FC90CE66FDF7E50B32743EF156F4F0FA73C"},"block":{"header":{"height":"25508","app_hash":"2294810f9c5b8440d42a30f03e9998cb249b3c9889bb73f60209e7c1c1803a32"}}}}'
_FORK_FIX_S='{"jsonrpc":"2.0","id":-1,"result":{"sync_info":{"latest_block_hash":"951CE8AFB5191E357AFE9B56CFAB5BB7DA8CC4E698A97C6B82F5DF3CDD8D3610","latest_app_hash":"96E352E52D4D21F593898302C2ACE6AED2F2D3BE4EE35C4EFE1B386E0DA7936C","latest_block_height":"25507","catching_up":false}}}'
_FORK_FIX_N='{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra"}}}'
_FORK_FIX_E='{"jsonrpc":"2.0","id":-1,"result":{"response":{"data":"dendra","last_block_height":"25507"}}}'
_FORK_FIX_X=2294810F9C5B8440D42A30F03E9998CB249B3C9889BB73F60209E7C1C1803A32
_fork_reader_ok(){
  [ "$(_abci_pair "$_FORK_FIX_A")" = "25507 $_FORK_FIX_X" ] || return 1
  [ "$(_apphash "$_FORK_FIX_B")" = "$_FORK_FIX_X" ] || return 1
  [ "$(_apphash "$_FORK_FIX_S")" = "NOHASH" ] || return 1
  [ "$(_abci_pair "$_FORK_FIX_S")" = "NOABCI" ] || return 1
  [ "$(_apphash "$_FORK_FIX_N")" = "NOHASH" ] || return 1
  [ "$(_abci_pair "$_FORK_FIX_N")" = "NOABCI" ] || return 1
  [ "$(_abci_pair "$_FORK_FIX_E")" = "25507 NOHASH" ] || return 1
}
_FORK_READER_PICKED=0
_FORK_READER_RC=1
_fork_pick_reader(){
  [ "$_FORK_READER_PICKED" = 1 ] && return "$_FORK_READER_RC"
  local c
  _FORK_READER_PICKED=1
  for c in python3 jq __by_key__; do
    case "$c" in
      python3|jq) command -v "$c" >/dev/null 2>&1 || continue; _FORK_JSON="$c";;
      *) _FORK_JSON="";;
    esac
    if _fork_reader_ok; then _FORK_READER_RC=0; return 0; fi
    warn "the '$c' app-hash reader failed its own fixture (a document whose answer is known) -> trying the next reader."
  done
  _FORK_JSON=""; _FORK_READER_RC=1
  warn "no app-hash reader on this host answered its fixtures: a frozen height will be reported as 'unknown', never as 'in agreement'."
  return 1
}

# Same indirection as the sync loop, same reason, same guard: honoured only under DENDRA_SELFTEST=1, and
# none of these names is in the CONFIG_URL allow-list, so no downloaded network-info.txt reaches them.
_fork_probe_block(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ] && [ -n "${DENDRA_SELFTEST_BLOCK:-}" ]; then "$DENDRA_SELFTEST_BLOCK" "$1"; return $?; fi
  local rpc; rpc="${DENDRA_NODE:-}"; [ -n "$rpc" ] || return 1
  rpc="${rpc/tcp:\/\//http://}"
  curl -fsS -m 10 "$rpc/block?height=$1" 2>/dev/null
}
_fork_logs(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ] && [ -n "${DENDRA_SELFTEST_LOGS:-}" ]; then "$DENDRA_SELFTEST_LOGS"; return 0; fi
  docker compose -f "$NODE_KIT/docker-compose.yml" logs --tail 200 node 2>/dev/null
}
# The local half, asked of the application through the node's own RPC, from inside the container: the
# image ships curl (docker/Dockerfile.node) and the RPC listens there whatever the host publishes. stderr
# is captured, as in _probe_node_status: an error text carries no document, so the reader answers NOABCI
# and the verdict stays `unknown` -- an image without curl costs the verdict, it never invents one.
_probe_node_abci(){ docker compose -f "$NODE_KIT/docker-compose.yml" exec -T node curl -fsS -m 10 http://127.0.0.1:26657/abci_info 2>&1; }
# Same indirection as _sync_probe, honoured only under DENDRA_SELFTEST=1, and the name is in no allow-list.
# And like _sync_logs, under DENDRA_SELFTEST=1 without the seam it reads nothing: a bench that forgets the
# seam must not query the real node that happens to share the project name.
_abci_probe(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ]; then
    [ -n "${DENDRA_SELFTEST_ABCI:-}" ] || return 0
    "$DENDRA_SELFTEST_ABCI"; return 0
  fi
  _probe_node_abci
}

FORK_STATE=unknown; FORK_WHY=""; FORK_LOCAL=""; FORK_NET=""; FORK_LOG=""; FORK_H=""; _FORK_SEEN_H=""; _FORK_TRIED_AT=0
# fork_verdict HEIGHT -> sets FORK_STATE to fork | agree | unknown. It always returns 0: it names a
# failure, it does not decide whether one happened.
# FORK_H is the height the comparison is about: the one /abci_info gave in the same answer as
# FORK_LOCAL, never the argument; empty while no such answer was read. Whatever prints FORK_LOCAL next to
# a height prints this one -- a height and a hash taken from two reads describe two instants.
fork_verdict(){
  local h hdoc doc pair next raw a b
  FORK_STATE=unknown; FORK_WHY=""; FORK_LOCAL=""; FORK_NET=""; FORK_LOG=""; FORK_H=""
  h="$1"
  case "$h" in ''|*[!0-9]*) FORK_WHY="the local height is not a number, so there is nothing to compare"; return 0;; esac
  [ "$h" -gt 0 ] || { FORK_WHY="this node has applied no block yet, so there is nothing to compare"; return 0; }
  _fork_pick_reader || { FORK_WHY="no reader on this host answered a document whose answer is known"; return 0; }
  # One read, one height, one hash, and the height comes from the document, never from the caller.
  # The height the loop holds was read on an earlier pass, from another document. Pairing it with a hash
  # read now compares two different instants, and reports a fork with total confidence on a node that is
  # merely making progress. /abci_info carries both in one answer; the argument only refuses height 0.
  doc="$(_abci_probe)"
  pair="$(_abci_pair "$doc")"
  case "$pair" in
    [0-9]*" "?*) : ;;
    *) FORK_WHY="this node's /abci_info could not be read, so the state it computed is unknown"; return 0;;
  esac
  hdoc="${pair%% *}"; a="${pair#* }"
  case "$hdoc" in ''|*[!0-9]*|0?*) FORK_WHY="this node's /abci_info carries an unreadable height, so nothing is concluded"; return 0;; esac
  [ "$hdoc" -gt 0 ] || { FORK_WHY="this node's /abci_info reports no committed block (an absent height is 0), so there is nothing to compare"; return 0; }
  FORK_H="$hdoc"
  case "$a" in ''|NOHASH|*[!0-9A-F]*) FORK_WHY="this node's /abci_info carries no readable application hash for height $hdoc"; return 0;; esac
  h="$hdoc"
  next=$(( hdoc + 1 ))
  raw="$(_fork_probe_block "$next")" || raw=""
  [ -n "$raw" ] || { FORK_WHY="block $next was not served, so the network's answer is unknown -- which is not an agreement"; return 0; }
  b="$(_apphash "$raw")"
  case "$b" in ''|NOHASH) FORK_WHY="block $next as served carries no application hash"; return 0;; esac
  FORK_LOCAL="$a"; FORK_NET="$b"
  if [ "$a" = "$b" ]; then
    FORK_STATE=agree
    FORK_WHY="both sides hold $a after height $h: this node is behind, nothing more"
  else
    FORK_STATE=fork
    FORK_WHY="after height $h this node computes $a while the network published $b"
    # Corroboration, never the measurement: the node usually says it itself, but a phrasing that
    # changes with the CometBFT release must never be what decides.
    FORK_LOG="$(_fork_logs | grep -m1 -F 'wrong Block.Header.AppHash' || true)"
  fi
  return 0
}

# ---- tunables --------------------------------------------------------------------------------------
# Named in the unit each one actually counts, and overridable — because the right value depends on a
# disk, not on an opinion held here.
#   stall (DENDRA_SYNC_STALL_SECS): how long the height may fail to increase before this script stops waiting. It is not a
#           budget for the sync; the sync may take all day as long as it advances.
#   max (DENDRA_SYNC_MAX_SECS): an absolute ceiling so an unattended run cannot loop forever. Deliberately far above any
#           plausible replay (24 h) — it is a stop, not a verdict.
DENDRA_SYNC_STALL_SECS="${DENDRA_SYNC_STALL_SECS:-900}"
DENDRA_SYNC_MAX_SECS="${DENDRA_SYNC_MAX_SECS:-86400}"
DENDRA_SYNC_POLL_SECS="${DENDRA_SYNC_POLL_SECS:-15}"
DENDRA_SYNC_REPORT_SECS="${DENDRA_SYNC_REPORT_SECS:-120}"
#   RESTORE_FAILS : how many state-sync failure lines (a rejected snapshot, a chunk that timed out, a trust
#           point the light client could not verify) the window below may hold, with no advance line after
#           the last one, while the height is 0 (see _ss_log_scan). A healthy restore logs none; CometBFT
#           retries a failed one on its own, and its retries look like progress to the stall clock. An order
#           of magnitude, owned as such: a retry passes, a loop stops.
#   LOG_TAIL : the window: how many of the node's last log lines are read for those lines. Failure lines
#           pushed out of it by a talkative restore are no longer counted; the stall clock still runs.
#   Both must be positive integers: anything else is refused (sync_settings_check), never read as zero.
DENDRA_SYNC_RESTORE_FAILS="${DENDRA_SYNC_RESTORE_FAILS:-3}"
DENDRA_SYNC_LOG_TAIL="${DENDRA_SYNC_LOG_TAIL:-400}"
# sync_settings_check -> 0, or 1 with SYNC_SETTINGS_WHY. Called before the node starts and again by
# wait_for_sync, so a value the loop cannot use is refused before anything is waited on.
sync_settings_check(){
  local k v
  SYNC_SETTINGS_WHY=""
  for k in DENDRA_SYNC_RESTORE_FAILS DENDRA_SYNC_LOG_TAIL; do
    eval "v=\"\${$k:-}\""
    case "$v" in
      ''|*[!0-9]*|0*) SYNC_SETTINGS_WHY="$k='$v' is not a positive integer"; return 1 ;;
    esac
  done
  return 0
}

# Observed rate, carried as hundredths of a block per second so the whole loop stays in integers.
SYNC_H="?"; SYNC_HEAD="?"; SYNC_RATE_CBS=""; SYNC_STALL_FOR=0; SYNC_ELAPSED=0; SYNC_WHY=""; SYNC_CU="?"

_fmt_rate(){
  case "${1:-}" in
    ''|*[!0-9]*) printf 'not measurable yet';;
    *) printf '%d.%02d blocks/s' $(( $1 / 100 )) $(( $1 % 100 ));;
  esac
}

# announce_sync_plan: printed before the wait, because the cost of waiting is only bearable when it was
# announced. The root cause of the wait is named here: the mode node_sync_plan chose, and why.
announce_sync_plan(){
  local head est
  _sync_pick_reader || true
  head="$(_sync_head)"
  say ""
  if [ "${NODE_SYNC_MODE:-}" = kept ]; then
    say "  [i] $NODE_SYNC_WHY."
    say "      The wait below is whatever is left between that home and the head of the network."
  elif [ "${NODE_SYNC_MODE:-}" != statesync ]; then
    say "  [i] This node replays the chain from block 1${NODE_SYNC_WHY:+ ($NODE_SYNC_WHY)}."
    say "      That is the whole of the wait below; it is not a fault of your machine or of your network."
    case "$head" in
      ''|*[!0-9]*)
        say "      The public RPC did not answer, so the size of the replay cannot be stated here." ;;
      *)
        est=$(( head * 100 / 2307 / 60 ))
        say "      Network head right now: $head blocks. At 23.07 blocks applied per second (a rate"
        say "      measured over 90 s on one host, and the only figure that exists before"
        say "      your node has applied anything), that is roughly ${est} min of replay. Your disk and"
        say "      your peers decide the real number; it is printed below, from your own node." ;;
    esac
    # Printed in the replay branch only: it describes a replay ("while it replays"), and printed before a state
    # sync or a kept home it announced a flood of a replay that does not happen.
    say "  [i] Expect a flood of red lines in the node logs while it replays:"
    say "      'ERR ... SECURITY: decentralized VRF seed UNDER-DECENTRALIZED ... LEGACY fallback'."
    say "      That line is emitted by the chain's jobs keeper (decentralized seed) for a block whose"
    say "      committee draw had too few anchored VRF contributors, including the current block: the"
    say "      keeper computes that seed at every EndBlock, so the line does not stop when your replay"
    say "      catches up. It stops when enough validators have anchored a VRF key, not when you sync."
  else
    say "  [i] State sync: the node starts from a snapshot a peer offers, verified against the trust point"
    say "      at block ${STATESYNC_TRUST_HEIGHT:-?} (derived over TLS from docker/STATESYNC_RPC), instead of replaying the chain."
    say "      Its height reads 0 while the snapshot is restored, then jumps to the snapshot's height: the"
    say "      restore lines in the node's log are what this script counts as progress meanwhile."
  fi
  say ""
}

sync_progress_line(){
  local h="$1" head="$2" pct="" eta="" left
  local r; r="$(_fmt_rate "$SYNC_RATE_CBS")"
  case "$head" in
    ''|*[!0-9]*) head="?";;
    *) [ "$head" -gt 0 ] && pct=" ($(( h * 100 / head )) %)";;
  esac
  case "$SYNC_RATE_CBS" in
    ''|*[!0-9]*) : ;;
    0) : ;;
    *) if [ "$head" != "?" ] && [ "$head" -gt "$h" ]; then
         left=$(( head - h ))
         eta=" -> ~$(( left * 100 / SYNC_RATE_CBS / 60 )) min left if this node holds the rate it has held so far"
       fi ;;
  esac
  say "  [..] height $h / network head $head$pct · $r sustained by this node$eta"
}

sync_failure_report(){
  say ""
  say "  ------------------------------------------------------------------"
  if [ "${FORK_STATE:-unknown}" = "fork" ]; then
    say "  Stop: this node is not behind. It disagrees with the chain."
    say ""
    say "  After applying height $FORK_H the two sides do not hold the same application state:"
    say "    this node computed    : $FORK_LOCAL"
    say "    the network published : $FORK_NET"
    [ -n "$FORK_LOG" ] && say "    the node says so itself: $FORK_LOG"
    say ""
    say "  Re-running this command will not help, and neither will waiting. A node that computes a"
    say "  different state rejects the block, drops the peer, reconnects, and starts over, forever."
    say "  Do not bond on this node: a bond placed here is placed on a fork, not on this chain."
    say ""
    say "  What it means in practice: the binary this node runs was not built from the source this chain"
    say "  runs. The two can be out of step in either direction, and the remedy is not the same:"
    say "    · the public mirror is behind the chain -> rebuilding from it changes nothing;"
    say "    · the public mirror is ahead of the chain (a consensus change is published but the"
    say "      operator has not restarted the network on it yet) -> rebuilding from it reproduces"
    say "      this fork, every time."
    say "  A blind 'reset --hard origin/main' is wrong in both cases: on a"
    say "  fresh clone it is a no-op that changes nothing, and on a modified clone it destroys work"
    say "  without fixing anything. It also invites an endless loop: rebuild, fork, wipe, repeat."
    say ""
    say "  Ask the operator which commit the chain is running before rebuilding anything. Until that"
    say "  answer matches your source, no rebuild can help. This node's data must go regardless: it"
    say "  was written by the wrong state machine, and keeping it keeps the disagreement."
    say ""
    say "  Back the keys up before the next line, and read why."
    say "  \`down -v\` deletes the volume, and this volume is not only chain data: it is the node home."
    say "  It holds config/priv_validator_key.json, config/vrf_key, and keyring-test/ -- the operator key"
    say "  that controls any stake this validator has bonded. Chain data can be downloaded again from"
    say "  any peer; that key cannot. Losing it does not merely mean re-registering: an undelegation is"
    say "  a transaction signed by that key, so a bonded stake whose key is gone can never be recovered"
    say "  by anyone, including us. Nothing on this network can undo it."
    say "  Copy them out first -- nothing is printed to the screen, the files land beside you:"
    say "    ssh <this host> \"docker run --rm -v \$(docker volume inspect ${DENDRA_PROJECT:-dendra-node}_node-data -f '{{.Name}}'):/d -w /d busybox tar cz config/priv_validator_key.json config/node_key.json config/vrf_key keyring-test\" > dendra-node-keys.tgz"
    say "    tar tzf dendra-node-keys.tgz     # must list priv_validator_key.json before you continue"
    say ""
    say "  Then, and only then:"
    say "    docker compose -f $NODE_KIT/docker-compose.yml down -v"
    say "  Do not re-run this command until your source has changed. Wiping the volume and rejoining"
    say "  with the same binary reproduces the same fork and destroys the volume again on every pass."
    say "  Once the source matches what the operator names, rebuild, then re-run and restore the keys."
    say "  ------------------------------------------------------------------"
    say ""
    return 0
  fi
  # A home restored from a snapshot this tree's binary refuses (wait_for_sync, SYNC_BELOW_PLAN): neither waiting nor a
  # re-run moves it, and the gesture is a new home.
  if [ "${SYNC_BELOW_PLAN:-0}" = 1 ]; then
    say "  State sync: this node restored a snapshot that this tree's binary refuses to run."
    say "  The snapshot holds a state from before an upgrade plan of this tree: state sync takes the newest snapshot"
    say "  its peers offer and, after one that fails, an older one. The node stops at its next block, and so does every"
    say "  restart. Its log says so:"
    say "    $(printf '%s' "${SS_LOG_REFUSED:-?}" | cut -c1-240)"
    say ""
    say "  Re-running this command changes nothing for this home. Remove it, then join again: the next state sync"
    say "  takes the newest snapshot the peers offer."
    say "    docker compose -f $NODE_KIT/docker-compose.yml down -v"
    say "    bash $REPO/deploy/join.sh   (with the options of this run)"
    say "  Warning: down -v deletes the node home, its keys included. A home this run created holds keys nothing has"
    say "  used yet; if you have used them since (a validator operator key in keyring-test/), copy config/ and"
    say "  keyring-test/ out first."
    say "  ------------------------------------------------------------------"
    say ""
    return 0
  fi
  # A node at height 0 whose log shows a state sync is not a slow replay, and the generic report below --
  # "re-run, it resumes" -- would be wrong for it: a home created for a state sync keeps trying one at every
  # start. So the cause read in the log is named, and the way to a replay is given.
  if [ "${SYNC_H:-?}" = 0 ] && { [ "${SS_LOG:-}" = discovering ] || [ "${SS_LOG:-}" = offered ]; }; then
    if [ "$SS_LOG" = discovering ]; then
      say "  State sync: no snapshot offered."
      say "  The node searched for snapshots ('Discovering snapshots' in its log) and no peer it reached"
      say "  offered one. CometBFT does not fall back to a replay on its own: the node stays at height 0."
      say "  Snapshots are served by nodes that write them (snapshot-interval in their app.toml) and that this"
      say "  node is peered with (SEEDS / PERSISTENT_PEERS in $NODE_KIT/.env)."
      [ -n "${SS_LOG_FAIL:-}" ] && say "    last failure line : $(printf '%s' "$SS_LOG_FAIL" | sed 's/\x1b\[[0-9;]*m//g' | cut -c1-200)"
    else
      say "  State sync: a snapshot was offered, and its restore stopped moving."
      say "    last restore line : $(printf '%s' "${SS_LOG_LAST:-?}" | sed 's/\x1b\[[0-9;]*m//g' | cut -c1-200)"
      [ -n "${SS_LOG_FAIL:-}" ] && say "    last failure line : $(printf '%s' "$SS_LOG_FAIL" | sed 's/\x1b\[[0-9;]*m//g' | cut -c1-200)"
      say "  The node keeps trying on its own; whether a later attempt succeeds depends on the peers and on the"
      say "  trust point (an RPC of docker/STATESYNC_RPC that stopped answering fails the light client)."
    fi
    say ""
    say "    why it stopped       : $SYNC_WHY"
    say "    at height 0 since the last restore progress : $SYNC_STALL_FOR s (DENDRA_SYNC_STALL_SECS)"
    say "    trust point written  : block ${STATESYNC_TRUST_HEIGHT:-<none>} (empty = this run did not configure the state sync)"
    say ""
    say "  To replay from block 1 instead: this home holds no block yet, and it was created for a state sync,"
    say "  which it retries at every start: re-running this command with it changes nothing. Remove it, then"
    say "  join with --replay:"
    say "    docker compose -f $NODE_KIT/docker-compose.yml down -v"
    say "    bash $REPO/deploy/join.sh --replay   (with the other options of this run)"
    say "  Warning: down -v deletes the node home, its keys included. A home this run created holds keys nothing has"
    say "  used yet; if you have used them since (a validator operator key in keyring-test/), copy config/ and"
    say "  keyring-test/ out first."
    say "  ------------------------------------------------------------------"
    say ""
    return 0
  fi
  say "  This script stopped waiting. The node did not stop syncing."
  say "  The container is still up and still working. The chain data already downloaded lives in the"
  say "  Docker volume, so nothing here is lost and a re-run resumes where this left off."
  say ""
  say "  What was observed (a report, not a diagnosis of your network):"
  say "    height reached       : $SYNC_H"
  say "    network head (RPC)   : $SYNC_HEAD   ('?' = the public RPC did not answer, so it is unknown)"
  say "    catching_up field    : $SYNC_CU   ('?' = the status document could not be read at all)"
  say "    rate this node held  : $(_fmt_rate "$SYNC_RATE_CBS")"
  say "    height last moved    : $SYNC_STALL_FOR s ago"
  say "    age of that block    : $SYNC_BLOCK_AGE s   ('?' = the timestamp could not be read; a large"
  say "                           number means the chain itself stopped producing, which is not a"
  say "                           problem with this node and no re-run will fix it)"
  say "    total wait           : $SYNC_ELAPSED s"
  say "    why it stopped       : $SYNC_WHY"
  say "    state comparison     : $FORK_STATE   ($FORK_WHY)"
  say ""
  say "  Look for yourself, in this order:"
  say "    docker compose -f $NODE_KIT/docker-compose.yml exec -T node dendrad status"
  say "    docker compose -f $NODE_KIT/docker-compose.yml logs --tail 80 node"
  say "  Then simply re-run this command: it picks the database up where it is."
  say "  ------------------------------------------------------------------"
  say ""
}

# wait_for_sync — returns 0 when the node has caught up, 1 when this script stopped waiting.
# _set_block_age DOC -- refreshes SYNC_BLOCK_AGE from the status document of this pass.
#
# Recomputed every pass, not only on the happy exit, because the report printed when the script gives
# up needs it just as much: "the height has not moved for 900 s" and "the last block this node holds
# is eight hours old" are the same fact seen twice, and only the second one names a chain that stopped.
#
# And it is deliberately not kept like the height is. An unreadable probe leaves the height, the
# stall clock and the rate untouched, because a height is a monotone fact that stays true. An age is
# not: it is a snapshot, and carrying the previous pass's value forward would print, next to a probe
# that answered nothing, an age that came from somewhere else. So an unreadable document yields `?`.
_set_block_age(){
  local stamp
  stamp="$(_status_block_epoch "$1")"
  case "$stamp" in
    ''|*[!0-9]*) SYNC_BLOCK_AGE="?" ;;
    *)           SYNC_BLOCK_AGE=$(( $(_sync_now) - stamp )) ;;
  esac
}

# _caught_up_line HEIGHT HEAD DOC: the end-of-sync announcement, in one place only.
# It was written twice, at both exits of the `synced` branch. Two copies of a concluding sentence
# is a sentence that gets half-corrected: the second one keeps the older truth.
#
# It carries the age of the last block, and that is its whole purpose. A line reading "caught up at
# height 20583" is true of a node up to date with a chain that has produced nothing for hours, and
# the joiner reading it concludes the network works. Three possible announcements, never two:
#   age readable and short -> the age is given, catching up is good news;
#   age readable and long  -> the age is given and a warning says the chain is not advancing. Nothing
#                             blocks: the node has finished its work, there is nothing more to wait
#                             for, and looping the joiner on a network outage would leave them with
#                             no diagnosis. They are told instead, which is what was missing;
#   age unreadable         -> the age is announced unknown. Never omitted, never shown as fresh.
_caught_up_line(){
  local h="$1" head="$2" doc="$3" age
  # The age was measured by `_set_block_age` on this same pass, from this same document. Measuring it
  # again here would read the clock a second time and print an age that is not the one the loop just
  # judged on -- two numbers for one fact.
  _set_block_age "$doc"
  age="$SYNC_BLOCK_AGE"
  case "$age" in
    '?') say "  [OK] node caught up at height $h (network head ${head}); age of the last block: unknown on this host (no python3, no jq, and a non-GNU date), so the script cannot tell a live chain from a stopped one." ;;
    *)
      # The comparison was bounded from above only, and the other side is the dangerous one.
      # `age` is `now - block_time`, so it goes negative when the block is dated ahead of this
      # machine. Measured on this very loop, with a witness: a clock 24 h behind, on a chain whose last
      # block is from 2020, printed "last block -86400s old." with no warning and rc=0 -- a stopped
      # chain announced as healthy to a joiner. The witness: the same document with a correct clock
      # warns "the chain is not producing". The loop could judge; it was reading one side only.
      # The comment on the threshold above already names the other drift ("a host with a wrong date
      # sees an old block that is not old") -- this is its mirror, and it was the unnamed one.
      # Three states, not two: with a clock this far behind, a live chain and a stopped one are
      # indistinguishable from here, so freshness is not measurable -- it is not "fresh".
      # The bound is the existing threshold, used symmetrically: no second number to keep in step,
      # and a few seconds of ordinary NTP skew still pass without crying wolf.
      if [ "$(( age + DENDRA_STALE_BLOCK_SECS ))" -le 0 ]; then
        say "  [OK] node caught up at height $h (network head ${head})."
        warn "This machine's clock disagrees with the chain: the last block is dated $(( 0 - age ))s in the future of this host. Freshness cannot be judged from here -- with a clock this far behind, a live chain and a stopped one look the same. Fix the date on this machine, then read this line again."
      elif [ "$age" -ge "$DENDRA_STALE_BLOCK_SECS" ]; then
        say "  [OK] node caught up at height $h (network head ${head})."
        warn "The node is up to date but the chain is not producing: the last block is ${age}s old (over ${DENDRA_STALE_BLOCK_SECS}s). Being caught up says this node applied everything offered to it, never that anything is being offered. Check the validators before concluding the network works — or check this machine's clock, which is the other way this number gets large."
      else
        say "  [OK] node caught up at height $h (network head ${head}); last block ${age}s old."
      fi
      ;;
  esac
}

# It never exits on its own: the caller owns the fatal, and the bench can run the real loop.
wait_for_sync(){
  local t0 tnow line state h cu first_h first_t last_h stall_since head_at last_report gap cu_confrontable doc
  _sync_pick_reader || true
  t0="$(_sync_now)"
  first_h=-1; first_t="$t0"; last_h=-1; stall_since="$t0"; head_at=0; last_report="$t0"
  SYNC_H="?"; SYNC_HEAD="?"; SYNC_RATE_CBS=""; SYNC_STALL_FOR=0; SYNC_ELAPSED=0; SYNC_WHY=""; SYNC_CU="?"
  # SYNC_BLOCK_AGE is not reset here, and that is a decision rather than an omission: `_set_block_age`
  # runs on every pass of the loop below, including the very first, so nothing from an earlier call can
  # survive into this one. A reset here would be a line that can never change an outcome — and a guard
  # that cannot fail is a guard that lies about being tested. The protection lives where it bites.
  # Reset with the rest, and for the same reason: a verdict left over from an earlier call would be
  # reported as the outcome of this one. `unknown` is the state to start from, never `agree`.
  FORK_STATE=unknown; FORK_WHY=""; FORK_LOCAL=""; FORK_NET=""; FORK_LOG=""; _FORK_SEEN_H=""; _FORK_TRIED_AT=0
  # The state-sync reading of this call, never one left over from an earlier one.
  SS_LOG=""; SS_LOG_LAST=""; SS_LOG_FAIL=""; SS_LOG_NFAIL=0; SS_LOG_FAIL_OPEN=0; SS_LOG_REFUSED=""; SYNC_BELOW_PLAN=0; local ss_seen=""
  if ! sync_settings_check; then SYNC_WHY="$SYNC_SETTINGS_WHY"; return 1; fi
  say "  [..] waiting for the node to catch up. This script waits as long as the height keeps climbing;"
  say "       it gives up if no new block is applied for $(( DENDRA_SYNC_STALL_SECS / 60 )) min. At height 0 a"
  say "       new restore line of the node's log counts as progress, and a snapshot restore that failed"
  say "       DENDRA_SYNC_RESTORE_FAILS=$DENDRA_SYNC_RESTORE_FAILS times in its last $DENDRA_SYNC_LOG_TAIL log lines, with nothing restored since,"
  say "       stops the wait (the node itself keeps trying)."
  while :; do
    tnow="$(_sync_now)"; SYNC_ELAPSED=$(( tnow - t0 ))
    # The document is kept: the timestamp is read from the same status as the height. Probing the node
    # again would give two snapshots, and an age that does not match the height announced next to it.
    doc="$(_sync_probe)"
    line="$(_sync_state "$doc")"
    state="${line%% *}"; line="${line#* }"; h="${line%% *}"; cu="${line##* }"
    _set_block_age "$doc"
    SYNC_CU="$cu"
    # Re-derived on every pass. A reason left over from an earlier iteration would be reported as the
    # cause of a stop that happened for a different reason two hours later.
    SYNC_WHY=""

    # `unreadable` deliberately does not touch the height, the stall clock or the rate: an unreadable
    # probe is an absence of measurement, so nothing here may move on the strength of it. The stall
    # clock keeps running, which is exactly right — a probe that stays unreadable is a stop.
    if [ "$state" != unreadable ]; then
      SYNC_H="$h"
      [ "$first_h" -lt 0 ] && [ "$h" -gt 0 ] && { first_h="$h"; first_t="$tnow"; }
      if [ "$h" -gt "$last_h" ]; then last_h="$h"; stall_since="$tnow"; fi
    fi
    # Height 0 is where a restore lives: a new restore line in the log is progress (see _ss_log_scan).
    # But a restore that fails and starts over also writes new restore lines: a rejected snapshot is
    # discovered, fetched and applied again -- and would reset the stall clock forever. So the failures
    # are counted: DENDRA_SYNC_RESTORE_FAILS of them in the window read, with no advance line after the
    # last one (a restore that has moved on since is not stopped), and this script stops waiting.
    if [ "$state" != unreadable ] && [ "$h" = 0 ]; then
      _ss_log_scan
      if [ "${SS_LOG_FAIL_OPEN:-0}" = 1 ] && [ "$SS_LOG_NFAIL" -ge "$DENDRA_SYNC_RESTORE_FAILS" ]; then
        SYNC_STALL_FOR=$(( tnow - stall_since ))
        SYNC_WHY="state sync: the snapshot restore failed $SS_LOG_NFAIL times in the node's last $DENDRA_SYNC_LOG_TAIL log lines (DENDRA_SYNC_LOG_TAIL), with nothing restored after the last failure (DENDRA_SYNC_RESTORE_FAILS=$DENDRA_SYNC_RESTORE_FAILS) -- the node keeps retrying on its own"
        return 1
      fi
      if [ -n "$SS_LOG_LAST" ] && [ "$SS_LOG_LAST" != "$ss_seen" ]; then
        ss_seen="$SS_LOG_LAST"; stall_since="$tnow"
      fi
    fi
    SYNC_STALL_FOR=$(( tnow - stall_since ))

    # A home created for a state sync can restore a snapshot this tree's binary refuses: state sync takes the newest
    # snapshot its peers offer and, after one that fails, an older one, which can lie below the height of an upgrade
    # plan of this tree (cometbft@v0.38.21/statesync/syncer.go::SyncAny). The node then never runs its next block and
    # every restart stops on it, so its status reads 0 (no block stored yet) or does not answer. Once it has been still
    # for a report interval, its log is read for the refusal, and the wait stops: waiting longer changes nothing.
    if [ "${NODE_SYNC_MODE:-}" = statesync ] && { [ "$state" = unreadable ] || [ "$h" = 0 ]; } && [ "$SYNC_STALL_FOR" -ge "$DENDRA_SYNC_REPORT_SECS" ]; then
      [ "$state" = unreadable ] && _ss_log_scan
      if [ -n "$SS_LOG_REFUSED" ]; then
        SYNC_BELOW_PLAN=1
        SYNC_WHY="state sync: this node restored a snapshot that this tree's binary refuses to run, a state from before an upgrade plan of this tree (its log: $(printf '%s' "$SS_LOG_REFUSED" | cut -c1-240))"
        return 1
      fi
    fi

    # The only rate this script is entitled to quote: the one this node produced, over this run.
    if [ "$first_h" -ge 0 ] && [ "$last_h" -gt "$first_h" ] && [ $(( tnow - first_t )) -ge 30 ]; then
      SYNC_RATE_CBS=$(( ( last_h - first_h ) * 100 / ( tnow - first_t ) ))
    fi

    if [ $(( tnow - head_at )) -ge "$DENDRA_SYNC_REPORT_SECS" ] || [ "$head_at" = 0 ]; then
      SYNC_HEAD="$(_sync_head)"; head_at="$tnow"
    fi

    if [ "$state" = synced ]; then
      # One ambiguity is left, and it is named. `catching_up` reported as absent is read as false by the
      # proto3 rule, which is correct for an encoder that omits zeros — but it is an inference, not an
      # answer. So in that single case the claim is checked against the head of the network before it is
      # believed. An explicit `false` is the node's own answer and is taken as such.
      # The head is tested for being a number rather than for differing from the sentinel, because an
      # arithmetic expression on anything else prints a bash error and evaluates to 0 — a gap of zero,
      # i.e. the answer this branch exists to question, arrived at by accident.
      # And the comparison is a bonus, not a condition: when the head cannot be read the omission is
      # accepted, because the proto3 reading is correct on its own and because an operator who joins on
      # SEEDS alone has no public RPC to compare anything with. Requiring a head here would hang that
      # operator forever on a check that is only ever a second opinion.
      gap=0
      case "$SYNC_HEAD" in ''|*[!0-9]*) cu_confrontable=0;; *) cu_confrontable=1; gap=$(( SYNC_HEAD - h ));; esac
      if [ "$cu" = absent ] && [ "$cu_confrontable" = 1 ]; then
        if [ "$gap" -gt 100 ]; then
          SYNC_WHY="the node omits catching_up (read as 'not catching up') but sits $gap blocks under the network head — the claim is not believed on its own"
          warn "status says caught up by omission at height $h while the public RPC is at $SYNC_HEAD -> still waiting."
        else
          _caught_up_line "$h" "$SYNC_HEAD" "$doc"
          return 0
        fi
      else
        _caught_up_line "$h" "$SYNC_HEAD" "$doc"
        return 0
      fi
    fi

    # A frozen height is not a diagnosis, and 900 s is a long time to be told nothing.
    # The comparison runs as soon as the height has been still for one report interval: a node that
    # is merely behind pays one /abci_info read (a docker compose exec into the node) and one block read
    # per report interval it rests on, which is nothing, while a node that disagrees is told so in two
    # minutes instead of fifteen. And once
    # the two states differ there is nothing left to wait for, so this stops waiting.
    #
    # What is remembered is an answer, never an attempt. Written before the call, `_FORK_SEEN_H` would
    # compare a height exactly once whatever came back, including `unknown`,
    # which is the state this detector defines as "no answer" everywhere else. One missed read (the
    # public RPC hiccups, the block is not served for a second) would then retire the comparison
    # for the rest of the run: the operator would wait the full stall window and get the generic
    # message, "no new block applied", whose report tells them to re-run, which for a fork
    # is the one thing that cannot help. On the shipped loop with one missed answer this gives
    # FORK_STATE=unknown, one comparison, "no new block applied for 900 s"; with the answer served
    # on the first try, FORK_STATE=fork after 120 s. Same node, same disagreement, opposite verdicts.
    # So `unknown` is retried, and `_FORK_TRIED_AT` keeps the promise made just above: at most one
    # pair of reads per report interval, whatever the reason it did not conclude.
    if [ "$SYNC_STALL_FOR" -ge "$DENDRA_SYNC_REPORT_SECS" ] && [ "$_FORK_SEEN_H" != "$h" ] \
       && [ $(( tnow - _FORK_TRIED_AT )) -ge "$DENDRA_SYNC_REPORT_SECS" ]; then
      # 0 as the starting value is safe rather than lucky: this branch needs SYNC_STALL_FOR to have
      # reached the report interval, and the stall clock starts at t0, so tnow is already at least
      # one interval above zero the first time control gets here.
      _FORK_TRIED_AT="$tnow"
      fork_verdict "$h"
      [ "$FORK_STATE" = unknown ] || _FORK_SEEN_H="$h"
      if [ "$FORK_STATE" = fork ]; then
        SYNC_WHY="Consensus fork -- $FORK_WHY"
        return 1
      fi
    fi

    if [ "$SYNC_STALL_FOR" -ge "$DENDRA_SYNC_STALL_SECS" ]; then
      [ -n "$SYNC_WHY" ] || SYNC_WHY="no new block applied for ${SYNC_STALL_FOR} s (limit ${DENDRA_SYNC_STALL_SECS} s, DENDRA_SYNC_STALL_SECS)"
      if [ "$state" != unreadable ] && [ "$h" = 0 ]; then
        case "$SS_LOG" in
          discovering) SYNC_WHY="state sync: no snapshot offered by the peers this node reached, for ${SYNC_STALL_FOR} s -- the node stays at height 0 and does not fall back to a replay on its own" ;;
          offered)     SYNC_WHY="state sync: a snapshot was offered, and its restore has not moved for ${SYNC_STALL_FOR} s" ;;
        esac
      fi
      [ "$state" = unreadable ] && SYNC_WHY="the status document could not be read for ${SYNC_STALL_FOR} s (limit ${DENDRA_SYNC_STALL_SECS} s) — this is 'no answer', not 'not caught up'"
      return 1
    fi
    if [ "$SYNC_ELAPSED" -ge "$DENDRA_SYNC_MAX_SECS" ]; then
      SYNC_WHY="absolute ceiling reached (${DENDRA_SYNC_MAX_SECS} s, DENDRA_SYNC_MAX_SECS) while the height was still climbing — raise it and re-run, nothing is wrong"
      return 1
    fi

    if [ $(( tnow - last_report )) -ge "$DENDRA_SYNC_REPORT_SECS" ]; then
      last_report="$tnow"
      if [ "$state" = unreadable ]; then
        warn "status unreadable (${SYNC_STALL_FOR} s without a readable answer) — still trying, the container is up."
      elif [ "$h" = 0 ] && [ -n "$SS_LOG_LAST" ]; then
        say "  [..] restoring a snapshot (state sync; the height reads 0 until it is applied). Last restore line:"
        say "       $(printf '%s' "$SS_LOG_LAST" | sed 's/\x1b\[[0-9;]*m//g' | cut -c1-160)"
      elif [ "$h" = 0 ] && [ "$SS_LOG" = discovering ]; then
        say "  [..] state sync: searching for a snapshot among this node's peers (none offered yet, ${SYNC_STALL_FOR} s)."
      else
        sync_progress_line "$h" "$SYNC_HEAD"
      fi
    fi
    _sync_nap "$DENDRA_SYNC_POLL_SECS"
  done
}

# ================================================================ state sync: a trust point anchored in the clone
# A new node either replays every block from the genesis -- a wait that grows with every block the chain
# produces -- or starts from a snapshot a peer offers. A snapshot is only as trustworthy as the light-client
# trust point it is verified against: CometBFT starts from that (height, hash) pair and never looks at the
# genesis again. Read from network-info.txt, over plain HTTP, from the host that serves everything
# else, that pair would let whoever can rewrite the file hand a new node a chain of their own and walk
# around docker/GENESIS_SHA256.
#
# The anchor comes with the clone: docker/STATESYNC_RPC names RPC servers by https URL, and arrives over
# HTTPS git like the genesis pin. At every join the trust point is derived from them:
#   1. each server's /status, over TLS: its network must be CHAIN_ID;
#   2. H = the lowest head among them, minus STATESYNC_TRUST_LAG_BLOCKS;
#   3. each server's /block?height=H: the block must be H, its hash 64 hex digits, and every server must
#      serve the same hash.
# Three outcomes, never two. `agree` -> the node state-syncs from (H, hash). `unknown` (a server that does
# not answer, a document that does not read, a block that is not H, a hash of the wrong shape, no JSON
# parser) -> it replays from the pinned genesis, and says why: an unanswered question is never an
# agreement. `refused` (a server on another network, two servers that disagree, an anchor line that is not
# an https URL) -> join.sh stops, because the anchors contradict each other or the network; --replay, which
# needs no trust point, is the way past. `none` (no anchor in this clone, or a chain shorter than the lag)
# replays as well.
#
# What the agreement is worth. With one server listed, "every server agrees" holds trivially and the anchor
# reduces to the TLS identity of that server's operator: a certificate for that name. It closes a man in the
# middle on the HTTP path; it closes neither a compromised operator nor a compromised certificate authority.
# A second server, run by someone else, is what turns the agreement into a witness -- one URL per line.
#
# STATESYNC_TRUST_LAG_BLOCKS -- how far below the lowest head the trust point sits. An order of magnitude
# owned as such, not a derivation: no joiner can read the snapshot settings of the nodes it will meet. It
# is meant to put the trust point below the newest snapshot a peer offers -- a node started by
# docker/entrypoint-chain.sh writes one every `snapshot-interval` blocks -- so that the light client verifies forward
# from it, while staying far inside the light client's trust period. DENDRA_STATESYNC_TRUST_LAG overrides
# it; anything but a positive integer is refused, never read as zero.
STATESYNC_TRUST_LAG_BLOCKS=1000
SS_RPC_RE='^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~-]+)*/?$'

# _ss_read status|block RAW -> "<network> <height>" | "<height> <HASH or NOHASH>" | NODOC
# A trust point is never read from the text. Unlike the sync watch, this reader has no by-key fallback: in a
# /block document the key `hash` lives in block_id, in last_block_id and in every part-set header, and the
# wrong one would be a trust point for another block. Without a parser that passes its fixtures the trust
# point is not derived, and the node replays.
_SS_JSON=""
_ss_read(){
  local kind="$1" raw="$2"
  case "$raw" in *"{"*) raw="{${raw#*\{}";; *) printf 'NODOC\n'; return 0;; esac
  case "$_SS_JSON" in
    python3)
      printf '%s' "$raw" | python3 -c '
import json,re,sys
kind=sys.argv[1]
def num(v):
    s=str(v)
    return int(s) if re.fullmatch("[0-9]+", s) else None
try: d,_=json.JSONDecoder().raw_decode(sys.stdin.read())
except Exception: print("NODOC"); raise SystemExit(0)
if isinstance(d,dict) and isinstance(d.get("result"),dict): d=d["result"]
if not isinstance(d,dict): print("NODOC"); raise SystemExit(0)
if kind=="status":
    n=d.get("node_info"); s=d.get("sync_info")
    if not isinstance(n,dict) or not isinstance(s,dict): print("NODOC"); raise SystemExit(0)
    net=n.get("network")
    if not isinstance(net,str) or not net or any(c.isspace() for c in net): print("NODOC"); raise SystemExit(0)
    h=num(s.get("latest_block_height",0))
    if h is None: print("NODOC"); raise SystemExit(0)
    print("%s %d" % (net,h))
else:
    b=d.get("block"); bid=d.get("block_id")
    hd=b.get("header") if isinstance(b,dict) else None
    if not isinstance(hd,dict) or not isinstance(bid,dict): print("NODOC"); raise SystemExit(0)
    h=num(hd.get("height",0))
    if h is None: print("NODOC"); raise SystemExit(0)
    v=bid.get("hash")
    v=v.strip().upper() if isinstance(v,str) and v.strip() and not any(c.isspace() for c in v.strip()) else "NOHASH"
    print("%d %s" % (h,v))
' "$kind" 2>/dev/null || printf 'NODOC\n'
      ;;
    jq)
      printf '%s' "$raw" | jq -r --arg k "$kind" '
        def num: (tostring) as $s | if ($s|test("^[0-9]+$")) then ($s|tonumber|tostring) else error("nan") end;
        (if (type=="object" and has("result") and (.result|type)=="object") then .result else . end) as $d
        | if ($d|type)!="object" then "NODOC"
          elif $k=="status" then
            (if (($d.node_info|type)=="object") and (($d.sync_info|type)=="object")
                and (($d.node_info.network|type)=="string") and (($d.node_info.network|length)>0)
                and (($d.node_info.network|contains(" "))|not)
             then (try ($d.node_info.network + " " + (($d.sync_info.latest_block_height // 0)|num)) catch "NODOC")
             else "NODOC" end)
          else
            (if (($d.block|type)=="object") and (($d.block.header|type)=="object") and (($d.block_id|type)=="object")
             then (try ((($d.block.header.height // 0)|num) + " "
                        + (if (($d.block_id.hash|type)=="string") and (($d.block_id.hash|length)>0)
                               and (($d.block_id.hash|contains(" "))|not)
                           then ($d.block_id.hash|ascii_upcase) else "NOHASH" end)) catch "NODOC")
             else "NODOC" end)
          end' 2>/dev/null || printf 'NODOC\n'
      ;;
    *) printf 'NODOC\n' ;;
  esac
}

# The reader is tested before it is trusted, as the sync watch's is. Fixture B carries the trap a
# by-key reader falls into: a `hash` under last_block_id before the one under block_id. Fixture N has no
# block_id at all, and must answer NODOC rather than borrow the other hash.
_SS_FIX_S='{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra-fix"},"sync_info":{"latest_block_height":"24048","catching_up":false}}}'
_SS_FIX_Z='{"node_info":{"network":"dendra-fix"},"sync_info":{"catching_up":true}}'
_SS_FIX_B='{"result":{"block":{"header":{"height":"23048","last_block_id":{"hash":"1111111111111111111111111111111111111111111111111111111111111111"}}},"block_id":{"hash":"d4940b3688aea5934a5bdeb8108620a2cf7d6f95470854cbdc32da0e9a736926"}}}'
_SS_FIX_N='{"result":{"block":{"header":{"height":"23048","last_block_id":{"hash":"1111111111111111111111111111111111111111111111111111111111111111"}}}}}'
_ss_reader_ok(){
  [ "$(_ss_read status "$_SS_FIX_S")" = "dendra-fix 24048" ] || return 1
  [ "$(_ss_read status "$_SS_FIX_Z")" = "dendra-fix 0" ] || return 1
  [ "$(_ss_read block "$_SS_FIX_B")" = "23048 D4940B3688AEA5934A5BDEB8108620A2CF7D6F95470854CBDC32DA0E9A736926" ] || return 1
  [ "$(_ss_read block "$_SS_FIX_N")" = "NODOC" ] || return 1
}
_ss_pick_reader(){
  local c
  for c in python3 jq; do
    command -v "$c" >/dev/null 2>&1 || continue
    _SS_JSON="$c"
    _ss_reader_ok && return 0
    warn "the '$c' trust-point reader failed its own fixtures -> trying the next one."
  done
  _SS_JSON=""
  return 1
}

# _ss_get URL -> the document, over TLS only (`--proto =https`: no plain-HTTP fallback, and no redirect is
# followed). Same indirection as the sync loop, same guard: honoured only under DENDRA_SELFTEST=1, and the
# name is in no allow-list, so no downloaded file reaches it.
_ss_get(){
  if [ "${DENDRA_SELFTEST:-0}" = "1" ] && [ -n "${DENDRA_SELFTEST_SSGET:-}" ]; then "$DENDRA_SELFTEST_SSGET" "$1"; return $?; fi
  curl -fsS --proto =https -m 15 "$1" 2>/dev/null
}

# statesync_rpc_list -> SS_SERVERS (distinct, one per line, no trailing slash), SS_LIST_STATE
# (listed|none|refused), SS_LIST_WHY. A line that is not an https URL refuses the whole list: the anchor is
# the clone, and a clone that names something else was edited or damaged.
statesync_rpc_list(){
  local f="${REPO:-}/docker/STATESYNC_RPC" lines bad
  SS_SERVERS=""; SS_LIST_STATE=none; SS_LIST_WHY=""
  if [ ! -r "$f" ]; then SS_LIST_WHY="docker/STATESYNC_RPC is not in this tree"; return 0; fi
  lines="$(tr -d '\r' < "$f" | grep -vE '^[[:space:]]*(#|$)' || true)"
  if [ -z "$lines" ]; then SS_LIST_WHY="docker/STATESYNC_RPC names no server"; return 0; fi
  bad="$(printf '%s\n' "$lines" | LC_ALL=C grep -vE "$SS_RPC_RE" || true)"
  if [ -n "$bad" ]; then
    SS_LIST_STATE=refused
    SS_LIST_WHY="docker/STATESYNC_RPC holds a line that is not an https URL ('$(printf '%s\n' "$bad" | head -1)')"
    return 0
  fi
  SS_SERVERS="$(printf '%s\n' "$lines" | sed 's#/$##' | awk '!seen[$0]++')"
  SS_LIST_STATE=listed
}

# statesync_trust_point -> STATESYNC_STATE (agree|unknown|refused|none), STATESYNC_WHY, and on agree
# SS_RPC (the servers, comma-separated), SS_HEIGHT, SS_HASH, SS_NSERVERS. It returns 0 in every case: it
# names an outcome, the caller decides what follows.
statesync_trust_point(){
  local lag srv doc line net h head="" hh hash first="" list="" unk="" ref="" n=0
  STATESYNC_STATE=unknown; STATESYNC_WHY=""; SS_RPC=""; SS_HEIGHT=""; SS_HASH=""; SS_NSERVERS=0
  lag="${DENDRA_STATESYNC_TRUST_LAG:-$STATESYNC_TRUST_LAG_BLOCKS}"
  case "$lag" in
    ''|*[!0-9]*|0*) STATESYNC_STATE=refused
                    STATESYNC_WHY="DENDRA_STATESYNC_TRUST_LAG='$lag' is not a positive number of blocks"; return 0 ;;
  esac
  statesync_rpc_list
  case "$SS_LIST_STATE" in
    none)    STATESYNC_STATE=none; STATESYNC_WHY="$SS_LIST_WHY"; return 0 ;;
    refused) STATESYNC_STATE=refused; STATESYNC_WHY="$SS_LIST_WHY"; return 0 ;;
  esac
  if [ -z "${CHAIN_ID:-}" ]; then
    STATESYNC_STATE=refused; STATESYNC_WHY="no CHAIN_ID to check the servers' network against"; return 0
  fi
  if ! _ss_pick_reader; then
    STATESYNC_WHY="neither python3 nor jq on this host passed its fixtures, and a trust point is never read from the text"
    return 0
  fi
  # 1. Every server is asked, even after a bad answer: a refusal anywhere outranks an unknown elsewhere.
  for srv in $SS_SERVERS; do
    n=$((n + 1))
    if ! doc="$(_ss_get "$srv/status")"; then unk="${unk:-$srv/status did not answer over TLS}"; continue; fi
    line="$(_ss_read status "$doc")"
    net="${line%% *}"; h="${line#* }"
    case "$line" in NODOC*|'') unk="${unk:-$srv/status is not a readable status document}"; continue ;; esac
    case "$h" in ''|*[!0-9]*) unk="${unk:-$srv/status carries no readable height}"; continue ;; esac
    if [ "$net" != "$CHAIN_ID" ]; then ref="${ref:-$srv serves the network '$net', not '$CHAIN_ID'}"; continue; fi
    if [ -z "$head" ] || [ "$h" -lt "$head" ]; then head="$h"; fi
    list="${list:+$list,}$srv"
  done
  # shellcheck disable=SC2034  # read by the bench of this function
  SS_NSERVERS="$n"
  if [ -n "$ref" ]; then STATESYNC_STATE=refused; STATESYNC_WHY="$ref"; return 0; fi
  if [ -n "$unk" ]; then STATESYNC_WHY="$unk"; return 0; fi
  # Bounded from below: a head the zero rule turned into 0 (an omitted height) gives no trust point.
  if [ "$head" -le "$lag" ]; then
    STATESYNC_STATE=none
    STATESYNC_WHY="the servers' head ($head) is not above the trust lag ($lag blocks): there is no trust point to take, and the replay is short"
    return 0
  fi
  SS_HEIGHT=$((head - lag))
  # 2. The same block on every server.
  for srv in $SS_SERVERS; do
    if ! doc="$(_ss_get "$srv/block?height=$SS_HEIGHT")"; then unk="${unk:-$srv did not serve block $SS_HEIGHT over TLS}"; continue; fi
    line="$(_ss_read block "$doc")"
    case "$line" in NODOC*|'') unk="${unk:-$srv/block?height=$SS_HEIGHT is not a readable block document}"; continue ;; esac
    hh="${line%% *}"; hash="${line#* }"
    if [ "$hh" != "$SS_HEIGHT" ]; then unk="${unk:-$srv served block $hh when $SS_HEIGHT was asked}"; continue; fi
    case "$hash" in
      *[!0-9A-F]*|'') unk="${unk:-$srv serves no usable hash for block $SS_HEIGHT ($hash)}"; continue ;;
    esac
    if [ "${#hash}" != 64 ]; then unk="${unk:-$srv serves a hash of ${#hash} hex digits for block $SS_HEIGHT, not 64}"; continue; fi
    if [ -z "$first" ]; then first="$hash"
    elif [ "$hash" != "$first" ]; then ref="${ref:-the servers disagree on block $SS_HEIGHT: $first, and $hash from $srv}"; fi
  done
  if [ -n "$ref" ]; then STATESYNC_STATE=refused; STATESYNC_WHY="$ref"; SS_HEIGHT=""; return 0; fi
  if [ -n "$unk" ]; then STATESYNC_WHY="$unk"; SS_HEIGHT=""; return 0; fi
  STATESYNC_STATE=agree; SS_RPC="$list"; SS_HASH="$first"
  if [ "$n" = 1 ]; then
    STATESYNC_WHY="a single server named by docker/STATESYNC_RPC served block $SS_HEIGHT over TLS: the anchor is that server's TLS identity, not an independent witness"
  else
    STATESYNC_WHY="the $n servers named by docker/STATESYNC_RPC served the same block $SS_HEIGHT over TLS"
  fi
}

# _env_file_get FILE KEY -> the last value of that key in that file, CR stripped; empty when absent.
_env_file_get(){ sed -n "s/^$2=//p" "$1" 2>/dev/null | tail -1 | tr -d '\r'; }
# _env_file_set FILE KEY VALUE -- one line of a kit .env, edited in place (the file keeps its mode): replaced
# where it stands, appended when absent; every other line is copied as it is. The status is the write's.
_env_file_set(){
  local t rc
  [ -f "$1" ] || return 0
  t="$(mktemp)" || return 1
  awk -v k="$2" -v v="$3" 'BEGIN { n = length(k) + 1 }
    substr($0, 1, n) == k "=" { if (!s) print k "=" v; s = 1; next }
    { print }
    END { if (!s) print k "=" v }' "$1" > "$t" && cat "$t" > "$1"; rc=$?
  rm -f "$t"
  return "$rc"
}
# _env_file_unset FILE KEY -- removes every KEY= line of a kit .env, in place (the file keeps its mode).
_env_file_unset(){
  local t rc
  [ -f "$1" ] || return 0
  t="$(mktemp)" || return 1
  awk -v k="$2" 'BEGIN { n = length(k) + 1 } substr($0, 1, n) == k "=" { next } { print }' "$1" > "$t" && cat "$t" > "$1"; rc=$?
  rm -f "$t"
  return "$rc"
}

NODE_IMAGE_WATCH_MARK=node_upgrade_watch
NODE_IMAGE_ID_RE='^sha256:[0-9a-f]{64}$'
NODE_GATES_RE='^kit_version=([0-9]+) consensus_epoch=([0-9]+)$'
_env_image_lines_unset(){
  _env_file_unset "$NODE_KIT/.env" DENDRA_NODE_IMAGE
  _env_file_unset "$NODE_KIT/.env" DENDRA_NODE_IMAGE_BUILT_FOR
  _env_file_unset "$NODE_KIT/.env" DENDRA_NODE_IMAGE_SET_BY
}

# node_env_image_reconcile -> NODE_ENV_IMAGE (none|operator|current|adopt|superseded|dropped|upgrade|stale),
# NODE_ENV_IMAGE_WHY; returns 1 on `stale` (the caller stops). Reads the DENDRA_NODE_IMAGE line of the node kit's
# .env, after the rewrite (a value in the shell is the operator's choice for this run and is not judged here).
# An image pinned by the kit carries DENDRA_NODE_IMAGE_BUILT_FOR. Check the recorded
# kit version and consensus epoch before using that image on a later run.
#   · equal gates -> current, or adopt when this tree pins another image of them (node_image_adopt);
#   · new node volume, any other gates or none -> dropped: the lines removed (and reported), and the pin of this tree
#     applies;
#   · the same consensus epoch, another kit_version -> adopt when this tree pins its node image, superseded when it
#     pins none it can use (the lines removed, the node built from the clone). One epoch takes one set of state
#     transitions, so this is the kit update of a node that holds chain state, and it is never refused;
#   · an earlier epoch, under --after-upgrade <plan>, on a node the chain confirms at that plan's halt
#     (node_halt_confirmed) -> upgrade: the lines removed, and the node started on this tree's node image
#     (node_compose_up), then asked whether the plan was applied (after_upgrade_finish);
#   · another epoch, a missing or unreadable gates line, or gates of this tree that could not be read, on a volume
#     that exists or could not be read -> stale. Refuse to change the consensus binary.
# Any other value (a tag, an image ID without the mark, a digest of another repository) is the operator's, and wins.
node_env_image_reconcile(){
  local v bf mark form="by digest" be="" te=""
  NODE_ENV_IMAGE=none; NODE_ENV_IMAGE_WHY=""
  v="$(_env_file_get "$NODE_KIT/.env" DENDRA_NODE_IMAGE)"
  [ -n "$v" ] || return 0
  mark="$(_env_file_get "$NODE_KIT/.env" DENDRA_NODE_IMAGE_SET_BY)"
  if ! grep -qE "$NODE_IMAGE_RE" <<<"$v"; then
    if [ "$mark" = "$NODE_IMAGE_WATCH_MARK" ] && grep -qE "$NODE_IMAGE_ID_RE" <<<"$v"; then
      form="by ID, written by node_upgrade_watch.sh (DENDRA_NODE_IMAGE_SET_BY)"
    else
      NODE_ENV_IMAGE=operator; return 0
    fi
  fi
  bf="$(_env_file_get "$NODE_KIT/.env" DENDRA_NODE_IMAGE_BUILT_FOR)"
  tree_gates
  node_image_pin
  if [ -n "$TREE_GATES" ] && [ "$bf" = "$TREE_GATES" ] && [ "$NODE_IMAGE_STATE" = pinned ] && [ "$v" != "$NODE_IMAGE_PIN" ]; then
    NODE_ENV_IMAGE=adopt
    NODE_ENV_IMAGE_WHY="DENDRA_NODE_IMAGE=$v in $NODE_KIT/.env was pinned for $bf, the gates of this tree, which pins $NODE_IMAGE_PIN for them"
    return 0
  fi
  if [ -n "$TREE_GATES" ] && [ "$bf" = "$TREE_GATES" ]; then NODE_ENV_IMAGE=current; return 0; fi
  if [ -z "$TREE_GATES" ]; then
    NODE_ENV_IMAGE_WHY="DENDRA_NODE_IMAGE=$v in $NODE_KIT/.env names the kit's node image $form, and the gates of this tree (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) could not be read to check it against"
  elif [ -z "$bf" ]; then
    NODE_ENV_IMAGE_WHY="DENDRA_NODE_IMAGE=$v in $NODE_KIT/.env names the kit's node image $form without a DENDRA_NODE_IMAGE_BUILT_FOR line: the gates it was built for are unknown, and this tree is $TREE_GATES"
  else
    NODE_ENV_IMAGE_WHY="DENDRA_NODE_IMAGE=$v in $NODE_KIT/.env was pinned for $bf, and this tree is $TREE_GATES"
  fi
  if [ "${NODE_VOLUME:-unknown}" = new ]; then
    _env_image_lines_unset
    NODE_ENV_IMAGE=dropped
    say "  [i] $NODE_ENV_IMAGE_WHY."
    say "      This node's volume is new: that line and its DENDRA_NODE_IMAGE_BUILT_FOR are removed from the .env,"
    say "      and the node image of this tree applies (docker/NODE_IMAGE, or a build from the clone)."
    return 0
  fi
  [[ $TREE_GATES =~ $NODE_GATES_RE ]] && te="$((10#${BASH_REMATCH[2]}))"
  [[ $bf =~ $NODE_GATES_RE ]] && be="$((10#${BASH_REMATCH[2]}))"
  if [ -n "$te" ] && [ "$be" = "$te" ]; then
    if [ "$NODE_IMAGE_STATE" = pinned ]; then NODE_ENV_IMAGE=adopt; return 0; fi
    _env_image_lines_unset
    NODE_ENV_IMAGE=superseded
    say "  [i] $NODE_ENV_IMAGE_WHY."
    say "      The network rules are the same, and this tree pins no node image it can use: $NODE_IMAGE_WHY."
    say "      That line, its DENDRA_NODE_IMAGE_BUILT_FOR and DENDRA_NODE_IMAGE_SET_BY are removed from the .env, and the"
    say "      node is built from this clone."
    return 0
  fi
  # The join after a governed upgrade, on a node that stands at that plan's halt: the binary before the upgrade
  # cannot pass it, so a pin of an earlier epoch gives way to this tree's node image. Forward only.
  if [ -n "${AFTER_UPGRADE:-}" ] && [ "${OWN_NODE:-1}" = 1 ] && [ -n "$te" ] && [ -n "$be" ] && [ "$te" -gt "$be" ] \
     && { [ "${AFTER_UPGRADE_SWITCH:-0}" = 1 ] || node_halt_confirmed "$AFTER_UPGRADE"; }; then
    _env_image_lines_unset
    AFTER_UPGRADE_SWITCH=1; NODE_ENV_IMAGE=upgrade
    say "  [i] $NODE_ENV_IMAGE_WHY."
    say "      --after-upgrade $AFTER_UPGRADE: ${AFTER_UPGRADE_HALT_WHY:-the halt of that plan is confirmed}. The binary before the upgrade cannot pass it:"
    say "      that line, its DENDRA_NODE_IMAGE_BUILT_FOR and DENDRA_NODE_IMAGE_SET_BY are removed from the .env, and the"
    say "      node starts on this tree's node image."
    return 0
  fi
  NODE_ENV_IMAGE=stale
  return 1
}

# node_plan_wake -- before the image of a node that holds chain state is decided: when this tree registers an upgrade
# plan and this kit's node container is stopped, not at the halt of one of those plans, it is started again on the image
# it was created with (node_wake). That node may stand below a plan's height, which only its own binary can carry it to.
node_plan_wake(){
  local p
  [ "${NODE_VOLUME:-unknown}" = new ] && return 0
  [ "${AFTER_UPGRADE_SWITCH:-0}" = 1 ] && return 0
  tree_plans
  [ "$TREE_PLANS_STATE" = read ] || return 0
  node_container_status
  case "$NODE_CSTATUS" in exited|created) : ;; *) return 0 ;; esac
  for p in $TREE_PLANS; do node_halt_confirmed "$p" && return 0; done
  node_wake "$TREE_PLANS" && AFTER_UPGRADE_WOKEN=1
  return 0
}

# node_plan_gate -> 0 when the upgrade plans of this tree leave this kit's node free to start on this tree's binary; 1
# with NODE_PLAN_WHY otherwise. It covers what verify_consensus_epoch cannot see once network-info.txt declares this
# tree's epoch: a node whose volume holds the chain below the height where the network applied a plan of this tree, on
# the binary before that plan. This tree's binary started on that data stops on it (x/upgrade refuses a binary that
# carries a plan not yet due) or computes other blocks than the network's, and node_env_image_reconcile does not see it
# when the .env pins no image (a node built from its clone). For each plan of the tree (tree_plans), the node is asked
# first (after_upgrade_height):
#   - a height: it applied the plan, nothing to cross;
#   - not applied or no answer, at that plan's halt (node_halt_confirmed): it crosses here, as under --after-upgrade;
#   - not applied, and no block applied yet (a home being created, a snapshot being restored): nothing to cross;
#   - otherwise the chain RPC of the network (DENDRA_NODE) is asked: plan not applied there either -> nothing to cross;
#     applied at a height -> refused, the node left on the image it runs so that it reaches the halt; not read ->
#     refused, since nothing says which side of the plan this node's data lies on.
# A new volume, a node already switched, a tree that registers no plan pass. When the plans cannot be read, the run
# prints that nothing was checked and goes on: a tree of this project carries the reader and the file, and a
# fabricated one carries no binary.
node_plan_gate(){
  local p h net waited bound woke=""
  NODE_PLAN_WHY=""
  [ "${NODE_VOLUME:-unknown}" = new ] && return 0
  [ "${AFTER_UPGRADE_SWITCH:-0}" = 1 ] && return 0
  tree_plans
  case "$TREE_PLANS_STATE" in
    none) return 0 ;;
    read) : ;;
    *) say "  [i] the upgrade plans of this tree were not read (${TREE_PLANS_WHY:-no reason given}): whether this kit's node has crossed them is not checked."
       return 0 ;;
  esac
  bound="${DENDRA_AFTER_UPGRADE_WAIT_S:-300}"; case "$bound" in ""|*[!0-9]*) bound=300 ;; esac
  [ "${AFTER_UPGRADE_WOKEN:-0}" = 1 ] && woke=" It was stopped, and has been started again on that image."
  for p in $TREE_PLANS; do
    waited=0
    while :; do
      h="$(after_upgrade_height "$p")"
      case "$h" in ''|*[!0-9]*) h="?" ;; esac
      # A node this run started again answers once it is up; a node that was running is asked once.
      { [ "$h" = "?" ] && [ "${AFTER_UPGRADE_WOKEN:-0}" = 1 ] && [ "$waited" -lt "$bound" ]; } || break
      sleep 10; waited=$((waited + 10))
    done
    [ "$h" != "?" ] && [ "$h" != 0 ] && continue
    if node_halt_confirmed "$p"; then
      AFTER_UPGRADE="$p"; AFTER_UPGRADE_SWITCH=1
      if [ "$h" = 0 ]; then say "  [i] this kit's node has not applied plan $p of this tree, and $AFTER_UPGRADE_HALT_WHY."
      else say "  [i] this kit's node did not answer whether it applied plan $p of this tree, and $AFTER_UPGRADE_HALT_WHY."; fi
      say "      It starts on this tree's node image, as under --after-upgrade $p, and is asked again before the join goes on."
      return 0
    fi
    if [ "$h" = 0 ] && [ "$(node_last_height)" = 0 ]; then continue; fi
    net="$(applied_height_via_rpc "${DENDRA_NODE:-}" "$p")"
    case "$net" in
      0) continue ;;
      ''|*[!0-9]*)
        if [ "$h" = 0 ]; then NODE_PLAN_WHY="this kit's node answers plan $p of this tree not applied"
        else NODE_PLAN_WHY="this kit's node did not answer whether it applied plan $p of this tree"; fi
        NODE_PLAN_WHY="$NODE_PLAN_WHY, it does not stand at that plan's halt ($AFTER_UPGRADE_HALT_WHY), and whether the network applied that plan was not read (chain RPC: ${DENDRA_NODE:-none named}). Nothing says which side of the plan this node's data lies on, so it is not rebuilt on this tree's binary.$woke Run this same command once the chain RPC answers"
        return 1 ;;
    esac
    if [ "$h" = 0 ]; then NODE_PLAN_WHY="this kit's node runs a binary that has not applied plan $p of this tree"
    else NODE_PLAN_WHY="this kit's node did not answer whether it applied plan $p of this tree"; fi
    NODE_PLAN_WHY="$NODE_PLAN_WHY, which the network applied at height $net, and it does not stand at that plan's halt ($AFTER_UPGRADE_HALT_WHY). This tree's binary refuses data from before that upgrade and would stop at their next block, so the node is not rebuilt. The node is left on the image it runs.$woke Its binary stops by itself at block $((net - 1)), the halt: run this same command then, and the node moves to this tree's node image. A node that cannot get there (its image removed, its container gone) is reset instead: docker compose -f $NODE_KIT/docker-compose.yml down -v, keys copied out first, then this command (a new node of this tree needs a state-sync snapshot taken past the upgrade)"
    return 1
  done
  return 0
}

# node_volume_state -> NODE_VOLUME (new|existing|unknown) and NODE_PROJECT. Read once, before the node
# kit's .env is rewritten, and used by everything that depends on it: the adoption of a home this run
# creates, the trust point (a home applies one only when it is created) and the node image pin (a new
# node only). The project name is the one compose resolves (shell, then this kit's .env, then the file's
# `name:`), read from `docker compose config`, never re-derived here. Three states: an unreadable name or
# volume list is `unknown`, never `new` -- `new` is the state that opens the pin and the trust point.
node_volume_state(){
  local v vols
  NODE_VOLUME=unknown
  NODE_PROJECT="$( cd "$NODE_KIT" 2>/dev/null && docker compose config 2>/dev/null | sed -n 's/^name:[[:space:]]*//p' | head -1 )"
  [ -n "$NODE_PROJECT" ] || return 0
  vols="$(docker volume ls -q 2>/dev/null)" || return 0
  NODE_VOLUME=new
  for v in $vols; do [ "$v" = "${NODE_PROJECT}_node-data" ] && NODE_VOLUME=existing; done
  return 0
}

# node_sync_carry -- the kept branch of node_sync_plan. The four STATESYNC_* lines of the node kit's .env are
# carried over only when all of these hold: the trust height is a positive block number and the trust hash
# 64 uppercase hex digits; every server of STATESYNC_RPC is one that docker/STATESYNC_RPC of this clone lists
# (https only); and STATESYNC_GENESIS_SHA256 is the GENESIS_SHA256 of this run. Anything else empties all
# four, and says why: a trust point that cannot be traced to this clone and this genesis -- one an older
# join.sh copied from network-info.txt over plain HTTP, or one of the network before a reset -- is not kept.
# Four empty lines are carried as they are, silently.
node_sync_carry(){
  local r h x g srv why="" _srvs
  r="$(_env_file_get "$NODE_KIT/.env" STATESYNC_RPC)"
  h="$(_env_file_get "$NODE_KIT/.env" STATESYNC_TRUST_HEIGHT)"
  x="$(_env_file_get "$NODE_KIT/.env" STATESYNC_TRUST_HASH)"
  g="$(_env_file_get "$NODE_KIT/.env" STATESYNC_GENESIS_SHA256)"
  [ -n "$r$h$x$g" ] || return 0
  case "$h" in ''|*[!0-9]*|0*) why="its trust height '$h' is not a positive block number" ;; esac
  if [ -z "$why" ]; then
    case "$x" in
      ''|*[!0-9A-F]*) why="its trust hash is not 64 uppercase hex digits" ;;
      *) [ "${#x}" = 64 ] || why="its trust hash is not 64 uppercase hex digits" ;;
    esac
  fi
  if [ -z "$why" ] && { [ -z "${GENESIS_SHA256:-}" ] || [ "$g" != "$GENESIS_SHA256" ]; }; then
    why="it is bound to genesis '${g:-<none>}', not to this network's GENESIS_SHA256 '${GENESIS_SHA256:-<none>}'"
  fi
  if [ -z "$why" ]; then
    statesync_rpc_list
    if [ "$SS_LIST_STATE" != listed ]; then
      why="docker/STATESYNC_RPC of this clone lists no https server it could be traced to ($SS_LIST_WHY)"
    elif [ -z "$r" ]; then
      why="it names no server"
    else
      IFS=, read -r -a _srvs <<< "$r"
      for srv in "${_srvs[@]}"; do
        grep -qxF -- "$srv" <<<"$SS_SERVERS" || { why="its server '$srv' is not one that docker/STATESYNC_RPC of this clone lists"; break; }
      done
    fi
  fi
  if [ -n "$why" ]; then
    say "  [i] the state-sync trust point of $NODE_KIT/.env is not carried over: $why."
    say "      Its four STATESYNC_* lines are emptied: a home that exists applies none, and a home recreated in"
    say "      this volume (DENDRA_AUTO_RESET_ON_GENESIS_CHANGE=1) then replays from the genesis."
    return 0
  fi
  STATESYNC_RPC="$r"; STATESYNC_TRUST_HEIGHT="$h"; STATESYNC_TRUST_HASH="$x"; STATESYNC_GENESIS_SHA256="$g"
}

# A new node cannot replay pre-upgrade blocks with the rules of the next epoch.
# Ask the network for each registered plan's applied height. An unreadable reply
# leaves the result unknown.
replay_past_upgrade(){
  local p h unk=""
  REPLAY_UPG=clear; REPLAY_UPG_PLAN=""; REPLAY_UPG_HEIGHT=""; REPLAY_UPG_WHY=""
  tree_plans
  case "$TREE_PLANS_STATE" in
    none) REPLAY_UPG_WHY="this tree registers no upgrade plan"; return 0 ;;
    read) : ;;
    *) REPLAY_UPG_WHY="the upgrade plans of this tree were not read (${TREE_PLANS_WHY:-no reason given}), so whether the network applied one is not checked"
       say "  [i] $REPLAY_UPG_WHY."
       return 0 ;;
  esac
  for p in $TREE_PLANS; do
    h="$(applied_height_via_rpc "${DENDRA_NODE:-}" "$p")"
    # shellcheck disable=SC2034
    case "$h" in
      ''|*[!0-9]*) unk="${unk:+$unk }$p" ;;
      0) : ;;
      *) REPLAY_UPG=applied; REPLAY_UPG_PLAN="$p"; REPLAY_UPG_HEIGHT="$h"
         REPLAY_UPG_WHY="the network applied plan $p of this tree at height $h (chain RPC ${DENDRA_NODE:-})"
         return 0 ;;
    esac
  done
  if [ -n "$unk" ]; then
    REPLAY_UPG=unknown
    REPLAY_UPG_WHY="whether the network applied plan $unk of this tree was not read (chain RPC: ${DENDRA_NODE:-none named})"
  else
    REPLAY_UPG_WHY="the network answers no height for plan $TREE_PLANS of this tree: it applied none"
  fi
  return 0
}

# snapshot_past_upgrade <height the plan ran at> -> SNAP_STATE (past|before|none|unread) and SNAP_WHY: whether the
# network publishes a snapshot a new node of this tree can start from. A node restored from a snapshot of block s
# replays from block s+1. This binary refuses a state from before the plan: the consensus epoch guard
# (chain/app/epoch_guard.go) before the plan was scheduled, x/upgrade while it is pending; and a snapshot of the
# block just before it would leave the restored node to run the handler itself, without the halt record
# (data/upgrade-info.json) the store loader reads. So s must be at least the plan's height, whose state holds the
# plan applied. STATESYNC_TRUST_HEIGHT announces a snapshot, but the node can restore another:
# state sync takes the newest snapshot its peers offer and, after one that fails, an older one, which can lie below
# the plan while the network keeps snapshots taken before it; wait_for_sync reads that refusal in the node's log and
# names the gesture. The trust point is still derived over TLS (statesync_trust_point).
snapshot_past_upgrade(){
  local s="${NET_SNAPSHOT_HEIGHT:-}" h="$1"
  if [ "${NET_INFO_LOADED:-0}" != 1 ]; then
    SNAP_STATE=unread; SNAP_WHY="no network-info.txt was read in this run (CONFIG_URL), so whether the network publishes a snapshot at or past block $h is not known"; return 0
  fi
  case "$s" in
    '') SNAP_STATE=none; SNAP_WHY="network-info.txt publishes no snapshot (its STATESYNC_TRUST_HEIGHT is empty or absent)" ;;
    *[!0-9]*) SNAP_STATE=unread; SNAP_WHY="the STATESYNC_TRUST_HEIGHT of network-info.txt is not a block number" ;;
    *) if [ "${#s}" -gt 18 ]; then SNAP_STATE=unread; SNAP_WHY="the STATESYNC_TRUST_HEIGHT of network-info.txt is not a block number this shell can count"
       elif [ "$((10#$s))" -ge "$h" ]; then SNAP_STATE=past; SNAP_WHY="network-info.txt publishes a snapshot at block $((10#$s)), at or past block $h, where the plan ran"
       else SNAP_STATE=before; SNAP_WHY="network-info.txt publishes a snapshot at block $((10#$s)), below block $h, where the plan ran"; fi ;;
  esac
  return 0
}

# sync_rerun -> the re-run of this join (kit_update_hint rerun) without --replay, and with --statesync for a
# validator: the gesture a refusal of node_sync_plan names after a governed upgrade.
sync_rerun(){
  local a out saved=("${JOIN_ARGS_ORIG[@]+"${JOIN_ARGS_ORIG[@]}"}")
  JOIN_ARGS_ORIG=()
  for a in "${saved[@]+"${saved[@]}"}"; do [ "$a" = --replay ] || JOIN_ARGS_ORIG+=("$a"); done
  out="$(kit_update_hint rerun)"
  JOIN_ARGS_ORIG=("${saved[@]+"${saved[@]}"}")
    case " $out " in *" --statesync "*) : ;; *) out="$out --statesync" ;; esac
  printf '%s' "$out"
}

# upgrade_sync_gesture -> after an applied plan (REPLAY_UPG=applied), the way a new node of this tree reaches the
# head: the re-run that state-syncs, now when network-info.txt publishes a snapshot past the plan, else once it does.
upgrade_sync_gesture(){
  snapshot_past_upgrade "$REPLAY_UPG_HEIGHT"
  if [ "$SNAP_STATE" = past ]; then
    printf 'A new node of this tree starts from a state-sync snapshot, and %s: run %s' "$SNAP_WHY" "$(sync_rerun)"
  else
    printf 'A new node of this tree starts from a state-sync snapshot taken past that height, and %s. Once network-info.txt names a snapshot at or past block %s, run %s' "$SNAP_WHY" "$REPLAY_UPG_HEIGHT" "$(sync_rerun)"
  fi
}

# node_sync_plan -> NODE_SYNC_MODE (statesync|replay|kept), NODE_SYNC_WHY, and STATESYNC_RPC,
# STATESYNC_TRUST_HEIGHT, STATESYNC_TRUST_HASH, STATESYNC_GENESIS_SHA256: the four values start_local_node
# writes into the node kit's .env, empty unless a trust point was agreed (or carried over: node_sync_carry).
# Returns 1 when the trust point is refused, 2 when no way this run can take leads a new node of this tree to the
# head (NODE_SYNC_WHY names the gesture); the caller stops on either.
node_sync_plan(){
  STATESYNC_RPC=""; STATESYNC_TRUST_HEIGHT=""; STATESYNC_TRUST_HASH=""; STATESYNC_GENESIS_SHA256=""
  NODE_SYNC_MODE=replay; NODE_SYNC_WHY=""; REPLAY_UPG=""
  if [ "${NODE_VOLUME:-unknown}" != new ]; then
    # A home that exists applies no trust point while it lives: node-join.sh reads one only when it creates
    # the home -- which DENDRA_AUTO_RESET_ON_GENESIS_CHANGE=1 does again inside an existing volume. Lines
    # that are still this clone's and this genesis's are carried over unchanged: rewriting them would change
    # the container's configuration, and compose would recreate it -- restarting a snapshot restore in
    # progress. The others are emptied (node_sync_carry).
    NODE_SYNC_MODE=kept
    node_sync_carry
    if [ "${NODE_VOLUME:-unknown}" = existing ]; then
      NODE_SYNC_WHY="this node's volume already exists: it resumes from what it holds, and no trust point applies to it"
    else
      NODE_SYNC_WHY="whether this node's volume is new could not be read: no trust point is derived for a home that may already exist"
    fi
    return 0
  fi
  case "$SYNC_CHOICE" in
    replay)
      replay_past_upgrade
      case "$REPLAY_UPG" in
        applied)
          NODE_SYNC_WHY="--replay was given, and $REPLAY_UPG_WHY: this tree's binary cannot replay the blocks below that height (it refuses a state from before the plan). $(upgrade_sync_gesture)"
          return 2 ;;
        unknown)
          warn "--replay: $REPLAY_UPG_WHY. A replay does not get past a plan the network applied; it goes on because --replay was given." ;;
      esac
      NODE_SYNC_WHY="--replay was given"; return 0 ;;
    statesync) : ;;
    *)
         replay_past_upgrade
         case "$REPLAY_UPG" in
           clear) NODE_SYNC_WHY="a validator's node replays by default (--statesync asks for a snapshot)"; return 0 ;;
           applied)
             NODE_SYNC_WHY="a validator's node replays by default, and $REPLAY_UPG_WHY: this tree's binary cannot replay the blocks below that height (it refuses a state from before the plan). $(upgrade_sync_gesture)"
             return 2 ;;
           *)
             NODE_SYNC_WHY="a validator's node replays by default, and $REPLAY_UPG_WHY: a replay does not get past a plan the network applied, and nothing says whether it did. Run this same command once the chain RPC answers; or run $(sync_rerun) to start from a state-sync snapshot"
             return 2 ;;
         esac
       ;;
  esac
  [ -n "$REPLAY_UPG" ] || replay_past_upgrade
  warn "--statesync on a validator: this node will hold no block below its snapshot. The kit makes state sync"
  warn "the default for a miner's node only, and a validator opts in with --statesync; deploy/bond_validator.sh"
  warn "refuses to bond a node that holds no block below its snapshot unless --accept-statesynced-node is given."
  if [ "$REPLAY_UPG" = applied ]; then
    snapshot_past_upgrade "$REPLAY_UPG_HEIGHT"
    if [ "$SNAP_STATE" != past ]; then
      NODE_SYNC_WHY="$REPLAY_UPG_WHY. $(upgrade_sync_gesture)"
      return 2
    fi
    say "  [OK] $REPLAY_UPG_WHY, and $SNAP_WHY: this node starts from a snapshot."
  fi
  # Bound to a genesis, or not taken: node-join.sh applies a trust point only to the genesis it was derived
  # under, and without GENESIS_SHA256 there is none to bind it to.
  if [ -z "${GENESIS_SHA256:-}" ]; then
    NODE_SYNC_WHY="no GENESIS_SHA256 to bind a trust point to"
    replay_fallback_refused && return 2
    say "  [i] no state sync for this node: $NODE_SYNC_WHY. It replays from the genesis."
    return 0
  fi
  say "  [..] deriving the state-sync trust point over TLS (docker/STATESYNC_RPC in this clone)"
  statesync_trust_point
  case "$STATESYNC_STATE" in
    agree)
      NODE_SYNC_MODE=statesync; NODE_SYNC_WHY="$STATESYNC_WHY"
      STATESYNC_RPC="$SS_RPC"; STATESYNC_TRUST_HEIGHT="$SS_HEIGHT"; STATESYNC_TRUST_HASH="$SS_HASH"
      STATESYNC_GENESIS_SHA256="$GENESIS_SHA256"
      say "  [OK] state-sync trust point: block $SS_HEIGHT, hash $SS_HASH"
      say "       $STATESYNC_WHY." ;;
    refused)
      NODE_SYNC_WHY="$STATESYNC_WHY"
      return 1 ;;
    *)
      NODE_SYNC_WHY="$STATESYNC_WHY"
      replay_fallback_refused && return 2
      say "  [i] no state sync for this node: $STATESYNC_WHY."
      say "      It replays from the genesis pinned by docker/GENESIS_SHA256: slower, and it needs no trust point." ;;
  esac
  return 0
}

# replay_fallback_refused -> 0 when the replay a node falls back to without a trust point is refused, NODE_SYNC_WHY
# then extended with the reason and the gesture; 1 when the fallback goes on. Refused after an applied plan of this
# tree, and when whether the network applied one was not read (REPLAY_UPG, from replay_past_upgrade).
replay_fallback_refused(){
  case "${REPLAY_UPG:-}" in
    applied)
      NODE_SYNC_WHY="no state sync for this node ($NODE_SYNC_WHY), and $REPLAY_UPG_WHY: this tree's binary cannot replay the blocks below that height (it refuses a state from before the plan). Run this same command once a trust point is derived (the servers of docker/STATESYNC_RPC in this clone answer, GENESIS_SHA256 is published)" ;;
    unknown)
      NODE_SYNC_WHY="no state sync for this node ($NODE_SYNC_WHY), and the replay it would fall back to does not get past a plan the network applied, which is not known: $REPLAY_UPG_WHY. Run this same command once both answer, or add --replay to replay anyway" ;;
    *) return 1 ;;
  esac
  return 0
}

# node_image_adopt <the image the node kit's .env names> -- the adopt branch of node_compose_up: a pin this kit
# wrote, of this tree's consensus epoch, gives way to the pin of this tree (node_env_image_reconcile). The pull is
# judged by its effect and the platform read (image_platform), as for a new node; then the .env names the pin and
# its gates, and the node is recreated on it with --no-build. A pull that fails, or a platform that is another or
# unread, keeps the image the node runs: it is of the same epoch, so it takes the same state transitions, and the
# lines are left for the next join to try again. Returns the status of `docker compose up`.
node_image_adopt(){
  local cur="$1"
  say "  [i] $NODE_ENV_IMAGE_WHY."
  say "      Same network rules: this is a kit update of the node, which moves to the node image this tree pins."
  say "  pulling the prebuilt node image $NODE_IMAGE_PIN (pinned by docker/NODE_IMAGE; started only on an engine of its platform)"
  if ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$NODE_IMAGE_PIN" docker compose pull node ) \
     && docker image inspect "$NODE_IMAGE_PIN" >/dev/null 2>&1; then
    image_platform "$NODE_IMAGE_PIN" node
    if [ "$IMAGE_PLATFORM" = same ]; then
      _env_file_set "$NODE_KIT/.env" DENDRA_NODE_IMAGE "$NODE_IMAGE_PIN"
      _env_file_set "$NODE_KIT/.env" DENDRA_NODE_IMAGE_BUILT_FOR "$NODE_IMAGE_BUILT_FOR"
      _env_file_unset "$NODE_KIT/.env" DENDRA_NODE_IMAGE_SET_BY
      say "  [OK] DENDRA_NODE_IMAGE=$NODE_IMAGE_PIN and DENDRA_NODE_IMAGE_BUILT_FOR=$NODE_IMAGE_BUILT_FOR written to"
      say "       $NODE_KIT/.env: the node is recreated on that image (docker compose up -d --no-build)"
      ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$NODE_IMAGE_PIN" docker compose up -d --no-build ); return $?
    fi
    warn "$IMAGE_WHY: the node keeps the image it runs ($cur), of the same network rules; a later join tries again"
    if [ "$IMAGE_PLATFORM" = different ] && [ "$cur" != "$NODE_IMAGE_PIN" ]; then
      docker image rm "$NODE_IMAGE_PIN" >/dev/null 2>&1 || warn "the pulled image of another platform could not be removed: docker image rm $NODE_IMAGE_PIN"
    fi
  else
    warn "the pinned node image could not be pulled (private package, registry down, no route?): the node keeps the image it runs ($cur), of the same network rules; a later join tries again"
  fi
  ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$cur" docker compose up -d --no-build )
}

# node_compose_up -- starts the node kit, from the pinned image when everything allows it, else built from
# the clone. Returns the status of `docker compose up` (the caller reports a failure).
# The pin applies to a new node, and to a node whose .env names a pin this kit wrote for the same consensus
# epoch (node_image_adopt). Changing the image of a node that holds chain state to another epoch changes its
# consensus binary: that is an upgrade, a separate gesture, refused by node_env_image_reconcile and by the
# recreate guard of start_local_node.
# An image the operator named wins, and this is reported: DENDRA_NODE_IMAGE in the shell or in the kit's .env is how a second
# node keeps off the first one's tag. The kit's own pins pass through node_env_image_reconcile.
# Never `--build` with a digest or an image ID: compose cannot tag a build with a reference by digest, and
# a build tagged with an ID's text (repository "sha256") names another image under the ID's spelling while
# the running node is recreated. A node whose .env names either is started with --no-build, on that image.
node_compose_up(){
  local mine foreign="" vol="${NODE_VOLUME:-unknown}"
  # At the halt of a governed upgrade (AFTER_UPGRADE_SWITCH), the pin of this tree applies to the node that holds
  # chain state as to a new one: its binary has to change, and the halt is confirmed (node_halt_confirmed).
  [ "${AFTER_UPGRADE_SWITCH:-0}" = 1 ] && vol=upgrade
  mine="${DENDRA_NODE_IMAGE:-$(_env_file_get "$NODE_KIT/.env" DENDRA_NODE_IMAGE)}"
  node_image_pin
  if [ -z "${DENDRA_NODE_IMAGE:-}" ] && [ -n "$mine" ] && [ "${NODE_ENV_IMAGE:-}" = adopt ] && [ "$NODE_IMAGE_STATE" = pinned ]; then
    node_image_adopt "$mine"; return $?
  fi
  if [ -n "$mine" ]; then
    case "$mine" in
      *@sha256:*|sha256:*)
        say "  [i] DENDRA_NODE_IMAGE=$mine names an image by digest or by ID: the node starts on it, nothing is built"
        ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$mine" docker compose up -d --no-build ); return $? ;;
      *)
        [ "$NODE_IMAGE_STATE" = pinned ] && \
          say "  [i] DENDRA_NODE_IMAGE=$mine is set: the node image is yours, docker/NODE_IMAGE is not applied"
        ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$mine" docker compose up -d --build ); return $? ;;
    esac
  fi
  case "$NODE_IMAGE_STATE:$vol" in
    pinned:new|pinned:upgrade)
      say "  pulling the prebuilt node image $NODE_IMAGE_PIN (pinned by docker/NODE_IMAGE; started only on an engine of its platform)"

      if ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$NODE_IMAGE_PIN" docker compose pull node ) \
         && docker image inspect "$NODE_IMAGE_PIN" >/dev/null 2>&1; then
        image_platform "$NODE_IMAGE_PIN" node
        case "$IMAGE_PLATFORM" in
          same)
            _env_file_set "$NODE_KIT/.env" DENDRA_NODE_IMAGE "$NODE_IMAGE_PIN"
            _env_file_set "$NODE_KIT/.env" DENDRA_NODE_IMAGE_BUILT_FOR "$NODE_IMAGE_BUILT_FOR"
            say "  [OK] DENDRA_NODE_IMAGE=$NODE_IMAGE_PIN written to $NODE_KIT/.env: a restart keeps this binary"
            say "       (DENDRA_NODE_IMAGE_BUILT_FOR=$NODE_IMAGE_BUILT_FOR beside it: a later join checks it against its tree)"
            ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="$NODE_IMAGE_PIN" docker compose up -d --no-build ); return $? ;;
          different)
            say "  [i] $IMAGE_WHY: the node image is built from this clone${DOCKER_DEFAULT_PLATFORM:+, for DOCKER_DEFAULT_PLATFORM=$DOCKER_DEFAULT_PLATFORM, which compose follows}"
            foreign="$NODE_IMAGE_PIN" ;;
          *)
            warn "$IMAGE_WHY: building the node image from this clone instead" ;;
        esac
      else
        warn "the pinned node image could not be pulled (private package, registry down, no route?): building it from this clone instead"
      fi ;;
    pinned:existing)
      say "  [i] this node's volume already exists: docker/NODE_IMAGE applies to a new node only, so it keeps being built"
      say "      from the clone. Changing the binary of a node that holds chain state is an upgrade, not a join." ;;
    pinned:*)
      say "  [i] whether this node's volume is new could not be read: docker/NODE_IMAGE applies to a new node only, so it is not applied" ;;
    refused:*) warn "$NODE_IMAGE_WHY -- refused: the node image is built from this clone instead" ;;
    *)         say "  [i] $NODE_IMAGE_WHY: the node image is built from this clone" ;;
  esac
  ( cd "$NODE_KIT" && DENDRA_NODE_IMAGE="" docker compose up -d --build )
  local rc=$?
  if [ -n "$foreign" ]; then
    docker image rm "$foreign" >/dev/null 2>&1 || warn "the pulled image of another platform could not be removed: docker image rm $foreign"
  fi
  return "$rc"
}

# node_up_failure_report — what a failed node compose up actually said.
# "docker compose up failed" alone names nothing, and a frequent cause is the preflight
# service, which refuses (exit 78) a chain home already in the volume, one left by an earlier
# network for instance. Its explanation and remedies go to the preflight container's log, which a
# failed up does not show, so the operator would get one line naming nothing. The verdict is replayed here;
# an empty read is reported as such, never passed off as "the guard said nothing".
node_up_failure_report(){
  local lg
  lg="$( cd "$NODE_KIT" && docker compose logs --no-color preflight 2>&1 | tail -n 40 )"
  say "  ---- docker compose logs preflight (the guard that runs before the node) ----"
  if [ -n "$lg" ]; then
    printf '%s\n' "$lg" | sed 's/^/    /'
  else
    say "    (nothing could be read from it)"
  fi
  say "  Read it again with:  docker compose -f $NODE_KIT/docker-compose.yml logs preflight node"
}

# Peers see this name. Keep the operator's choice or a safe saved name, otherwise
# draw a random name unrelated to the host or machine identifier.
node_moniker(){
  local m raw host
  if [ -n "${MONIKER:-}" ]; then printf '%s\n' "$MONIKER"; return 0; fi
  m="$(sed -n 's/^MONIKER=//p' "$NODE_KIT/.env" 2>/dev/null | tail -1 | tr -d '[:space:]')"
  case "$m" in ""|*[!A-Za-z0-9._-]*) m="" ;; esac
  [ "${#m}" -le 64 ] || m=""
  raw="$( { cat "${MACHINE_ID_FILE:-/etc/machine-id}" 2>/dev/null || hostname 2>/dev/null || echo val; } | tr -d '[:space:]' | head -c 64)"
  [ "$m" = "dendra-$(printf '%s' "$raw" | sha256sum | cut -c1-8)" ] && m=""
  host="$(hostname 2>/dev/null)"
  if [ "${#host}" -ge 4 ]; then case "$m" in *"$host"*) m="" ;; esac; fi
  [ -n "$m" ] || m="dendra-$(od -An -N4 -tx1 /dev/urandom | tr -d '[:space:]')"
  printf '%s\n' "$m"
}

# start_local_node — writes the node kit's .env, brings the node up, and waits until it has caught up.
#
start_local_node(){
  migrate_node_settings || die "the node settings could not be copied to $NODE_KIT/.env"
  if [ -f "$NODE_KIT/.env" ]; then
    for _k in CHAIN_ID GENESIS_URL GENESIS_SHA256 SEEDS PERSISTENT_PEERS DENDRA_EXTERNAL_ADDRESS; do
      if [ -z "$(eval printf '%s' "\${$_k:-}")" ]; then
        _v="$(sed -n "s/^$_k=//p" "$NODE_KIT/.env" 2>/dev/null | tail -1 | tr -d '\r')"
        [ -n "$_v" ] && { export "$_k=$_v"; say "  [i] $_k carried over from $NODE_KIT/.env"; }
      fi
    done
  fi
  [ -n "${GENESIS_URL:-}" ] || die "GENESIS_URL required to run a node. Either pass CONFIG_URL=<network-info.txt>, or run with --remote-rpc to read the chain from the operator's public RPC instead of starting one."
  # This .env is rewritten from scratch on every run. Anything a later step added to it would be lost —
  # in particular DENDRA_VRF_KEY_FILE, which bond_validator.sh writes so the node signs its vote
  # extensions. Losing it does not break anything visibly: the node still runs, still syncs, still looks
  # healthy — it just silently stops contributing to the committee seed. So we carry it over.
  # And DENDRA_VRF_KEY_FILE is not the only one. Everything the operator or another script of this
  # kit puts here is a decision, and rewriting the file from scratch silently revokes all of them:
  # DENDRA_ADOPT_EXISTING_HOME (the only way past the preflight guard — erase it and the very next
  # `compose up` exits 78 and this script dies on "docker compose up failed", the empty message its
  # own header condemns), DENDRA_NODE_IMAGE (pinning the image a running node is on), DENDRA_PROJECT
  # and the three port overrides (what keeps a second node off the first one's containers). So the rule
  # is inverted: this template owns the keys it writes, and every other DENDRA_* line already present
  # is carried over verbatim. A key this script does not know about is a decision it must not undo.
  # A validator's signers record is this run's to write (below), so it is not carried as an operator setting.
  # DENDRA_NETWORK is this run's to write: the network resolve_network settled, which a later run reads back
  # (recorded_network) and holds every other network off this clone.
  local _keep="" _own='^DENDRA_(NODE|RELAY|API|FAUCET|NETWORK|MIN_GAS_PRICES|RELEASE_SIGNERS_SHA256)='
  if [ -f "$NODE_KIT/.env" ]; then
    _keep="$(grep -E '^DENDRA_[A-Z0-9_]+=' "$NODE_KIT/.env" 2>/dev/null \
              | grep -vE "$_own" || true)"
  fi
  # The chain id comes from the network. It was written `${CHAIN_ID:-dendra}`: a
  # network-info without the key would have given the node kit the previous chain's name, and the node
  # would have refused the genesis it had just verified. network-info.txt publishes it from the genesis.
  [ -n "${CHAIN_ID:-}" ] || die "network-info.txt carries no CHAIN_ID: the node kit cannot be written without the name of the network it joins"
  # Checked again where the chain id is written: a CHAIN_ID that reached this point from a kit's .env rather than
  # from network-info was not there when the config was read.
  check_network_chain_id
  # The sync wait's own settings are refused here, before anything is started on them.
  sync_settings_check || die "$SYNC_SETTINGS_WHY: the sync wait cannot use it. Unset it, or set a positive integer."
  # How this node reaches the head, decided before the file below is written, since it carries the answer.
  node_volume_state
  # 2: no way this run can take leads a new node of this tree to the head (a governed upgrade the network applied).
  node_sync_plan; _nsp=$?
  [ "$_nsp" = 2 ] && die "$NODE_SYNC_WHY."
  [ "$_nsp" = 0 ] || die "the state-sync trust point is refused: $NODE_SYNC_WHY. A node is not started from a trust point its anchors contradict. Check docker/STATESYNC_RPC in this clone (git status, git diff) and DENDRA_STATESYNC_TRUST_LAG, or join without a trust point: --replay replays from the genesis pinned by docker/GENESIS_SHA256."
  # Read before the file below replaces the one that holds it.
  local _moniker; _moniker="$(node_moniker)"
  # Created closed: the file exists with mode 0600 before the first byte is written to it.
  ( umask 077; : >> "$NODE_KIT/.env" ) && chmod 600 "$NODE_KIT/.env"
  cat > "$NODE_KIT/.env" <<EOF
# Generated by deploy/join.sh $(date -u +%FT%TZ)
# The network of this clone, declared in deploy/networks/<network>.conf: a later run that names another one is refused.
$( [ -z "${NETWORK:-}" ] || printf 'DENDRA_NETWORK=%s' "$NETWORK" )
CHAIN_ID=$JOIN_CHAIN_ID
DENDRA_MIN_GAS_PRICES=$DENDRA_MIN_GAS_PRICES
GENESIS_URL=$GENESIS_URL
GENESIS_SHA256=${GENESIS_SHA256:-}
SEEDS=${SEEDS:-}
PERSISTENT_PEERS=${PERSISTENT_PEERS:-}
# Advertised to peers so they can dial back. Empty = advertise nothing, which is right behind
# NAT. Set it to your public host:port once the P2P port is forwarded; the node refuses a
# private or wildcard value rather than gossiping one to everybody else.
DENDRA_EXTERNAL_ADDRESS=${DENDRA_EXTERNAL_ADDRESS:-}
# Peers see the moniker. The node only reads this setting when it creates its home.
# No backticks and no command substitution in these comments. This heredoc is unquoted (<<EOF) because
# the values below must expand, so bash also expands, inside the comment lines, both a backtick pair
# and a dollar followed by a parenthesis, and runs whatever they contain. Marking an identifier as code
# that way here therefore executes it: the operator gets "command not found" on a join that is
# otherwise fine, and the quoted text is blanked out of the generated file. The delimiter cannot be
# quoted (<<'EOF') without freezing the values, so the rule falls on the text: name the two dangerous
# forms in words, and never write either of them here.
# This paragraph once broke its own rule: it spelled the dollar-parenthesis form out as an example, and
# every joiner saw a "command not found" right after the genesis check passed.
MONIKER=$_moniker
# State-sync trust point: derived over TLS from docker/STATESYNC_RPC by node_sync_plan, never read from
# network-info. Empty = the node replays from the genesis. Applied by node-join.sh when it creates the home,
# and only to the genesis named on the fourth line, the one it was derived under.
STATESYNC_RPC=${STATESYNC_RPC:-}
STATESYNC_TRUST_HEIGHT=${STATESYNC_TRUST_HEIGHT:-}
STATESYNC_TRUST_HASH=${STATESYNC_TRUST_HASH:-}
STATESYNC_GENESIS_SHA256=${STATESYNC_GENESIS_SHA256:-}
EOF
  if [ -n "$_keep" ]; then
    printf '%s\n' "$_keep" >> "$NODE_KIT/.env"
    # Named one by one: a carried-over decision the operator has forgotten about is as surprising as
    # one that was silently dropped. The count is printed so a rewrite that carries nothing is visible.
    say "  [i] $(printf '%s\n' "$_keep" | grep -c .) operator setting(s) carried across the rewrite:"
    printf '%s\n' "$_keep" | sed 's/^/        /'
  fi
  # The compose project of another network's node (resolve_network), written once so that every later reader of
  # this .env (a re-run, deploy/validator_health.sh, bond_validator.sh) finds the same node.
  if [ -n "${NETWORK:-}" ] && [ -n "${DENDRA_PROJECT:-}" ] && ! grep -q '^DENDRA_PROJECT=' "$NODE_KIT/.env" 2>/dev/null; then
    printf 'DENDRA_PROJECT=%s\n' "$DENDRA_PROJECT" >> "$NODE_KIT/.env"
    say "  [i] network $NETWORK: the node runs as compose project $DENDRA_PROJECT (volume ${DENDRA_PROJECT}_node-data)"
  fi
  # The next join checks the signers against this record.
  if [ -n "$SIGNERS_SHA_RECORD" ]; then _env_file_set "$NODE_KIT/.env" DENDRA_RELEASE_SIGNERS_SHA256 "$SIGNERS_SHA_RECORD" \
      || die "the record of docker/RELEASE_SIGNERS could not be written to $NODE_KIT/.env"
  else _env_file_unset "$NODE_KIT/.env" DENDRA_RELEASE_SIGNERS_SHA256; fi
  if ! grep -q '^DENDRA_RPC_BIND=' "$NODE_KIT/.env" 2>/dev/null; then
    printf 'DENDRA_RPC_BIND=%s\n' "${DENDRA_RPC_BIND:-127.0.0.1}" >> "$NODE_KIT/.env"
  fi
  say "  [i] node RPC published on $(sed -n 's/^DENDRA_RPC_BIND=//p' "$NODE_KIT/.env" | tail -1):${DENDRA_RPC_PORT:-26657} (DENDRA_RPC_BIND in $NODE_KIT/.env)."
  say "      Set it to 0.0.0.0 there only for a node that serves a public RPC (an operator's DENDRA_NODE, a"
  say "      state-sync source for joiners): the miner kit does not need it, it reaches the node by its alias."
  # Tighten permissions on settings left by an earlier release.
  chmod 600 "$NODE_KIT/.env" 2>/dev/null || true
  say "  [OK] $NODE_KIT/.env written (SHA256 checked by node-join.sh at boot, fatal on mismatch)"
  # `--build` rebuilds and re-tags the image this compose names, and the node service carries both
  # `build:` and `image:`. On a machine that already runs a Dendra node, that moves the tag its
  # container will restart onto — and `up -d` then recreates it on a binary nobody chose. A different
  # binary computes state differently, so a node producing blocks on a live chain forks or halts.
  # The running container is pinned to an image ID, so it is untouched until something recreates it;
  # this is that something. Refuse rather than warn: at this point the operator is joining, not
  # upgrading, and the two are not the same gesture.
  local _run_img="" _tag_img="" _img_ref _local_image_advice
  # The image a recreate would start is the one compose resolves (shell, then this kit's .env, then the
  # file's default), so compose is asked. Read from the shell alone, it would miss the pin every remedy
  # below tells the operator to write in the .env: that pin would be invisible to this guard, which would
  # then compare the running node with dendra.invalid/node:latest and judge the wrong image.
  _img_ref="$( cd "$NODE_KIT" 2>/dev/null && docker compose config --images node 2>/dev/null | head -1 | tr -d '\r' )"
  _run_img="$(docker inspect "$( ( cd "$NODE_KIT" && docker compose ps -q node ) 2>/dev/null | head -1)" --format '{{.Image}}' 2>/dev/null || true)"
  # An image compose cannot name is not an image anyone checked: with a node running, that is a refusal.
  if [ -n "$_run_img" ] && [ -z "$_img_ref" ]; then
    die "a node is already running here, and the image a recreate would start could not be resolved ('docker compose config --images node' in $NODE_KIT answered nothing). Joining must never recreate a running node on an image nobody has checked: make that command answer, then re-run."
  fi
  [ "$_img_ref" != dendra/node:latest ] || die "the legacy node tag is unsupported. Pin DENDRA_NODE_IMAGE to a digest or image ID."
  _tag_img="$(docker image inspect "$_img_ref" --format '{{.Id}}' 2>/dev/null || true)"
  # Three answers, not two. An empty `_tag_img` does not mean "nothing to refuse", it means
  # "nobody can say what compose would resolve this image to": the image is not present locally, so an
  # `up`/`recreate` will pull it, and that is precisely the case where the consensus binary can change
  # under a running node. Treating that emptiness as a pass reads an unknown as reassurance, on the
  # criterion that decides whether a recreate can fork the node. On a security criterion an unknown is
  # a refusal. (The sibling script takes the same line: `bond_validator.sh` refuses an image it cannot
  # resolve.)
  if [ -n "$_run_img" ] && [ -z "$_tag_img" ]; then
    case "${_img_ref%%/*}" in
      *.invalid|*.invalid:*)
        printf -v _local_image_advice 'export DENDRA_NODE_IMAGE=%q' "$_run_img"
        die "a node is already running here, and the local image $_img_ref is absent.
   To keep its binary, run this command, then re-run the join from the same shell:
     $_local_image_advice" ;;
    esac
    die "a node is already running here, and the image $_img_ref is not present locally, so nothing can
   say what a recreate would resolve it to. Pull or build it first (docker pull $_img_ref), or pin the
   running image with the line DENDRA_NODE_IMAGE=$_run_img in $NODE_KIT/.env (an image ID: started as it
   is, never rebuilt) — joining must never recreate a running node on an image nobody has checked."
  fi
  if [ -n "$_run_img" ] && [ -n "$_tag_img" ] && [ "$_run_img" != "$_tag_img" ]; then
    die "a node is already running here on image ...${_run_img: -12}, while $_img_ref now points at ...${_tag_img: -12}.
   Rebuilding would recreate that node on a different consensus binary and can fork it off the chain.
   Either pin the running image (the line DENDRA_NODE_IMAGE=$_run_img in $NODE_KIT/.env) and re-run, or start a
   separate node: set DENDRA_PROJECT, DENDRA_P2P_PORT, DENDRA_RPC_PORT, DENDRA_REST_PORT and
   DENDRA_NODE_IMAGE to values of your own (a host port left at its default is already taken by the
   running node, and the second one fails to start) — see deploy/node-kit/docker-compose.yml.
   Joining must never recreate a node you did not mean to touch."
  fi
  # A home this run creates belongs to this kit copy. The preflight refuses an existing home unless
  # DENDRA_ADOPT_EXISTING_HOME=1, so a second run of this script on the same network (an install.sh re-run)
  # was refused by the node it had itself created. When the node volume does not exist yet, the home about
  # to be built belongs to this kit copy, and the adoption is written now, once. A volume that already
  # exists stays the operator's decision (the preflight's a/b/c), and an unreadable volume list writes
  # nothing. node-join.sh still refuses a home whose genesis is not this network's.
  # The volume state is node_volume_state's, read once before the .env was rewritten: the project name
  # compose resolves (a DENDRA_PROJECT set in the .env, for a second node, included), and `unknown` when
  # either read fails -- which writes nothing.
  if [ "${NODE_VOLUME:-unknown}" = new ] && ! grep -q '^DENDRA_ADOPT_EXISTING_HOME=' "$NODE_KIT/.env" 2>/dev/null; then
    printf 'DENDRA_ADOPT_EXISTING_HOME=1\n' >> "$NODE_KIT/.env"
    say "  [i] new node volume ${NODE_PROJECT}_node-data: DENDRA_ADOPT_EXISTING_HOME=1 written to $NODE_KIT/.env (this kit copy creates that home, so a re-run reuses it)"
  fi
  # A stopped node that may stand below the height of a plan of this tree is started again on its own image first
  # (node_plan_wake): only that binary can carry it to the halt.
  node_plan_wake
  local _woke_note=""
  [ "${AFTER_UPGRADE_WOKEN:-0}" = 1 ] && _woke_note=" This node was stopped, and has been started again on the image it ran (node_plan_wake): it reaches the plan's halt by itself."
  # A pin an earlier run wrote into the .env is held to this tree's gates first (node_env_image_reconcile).
  node_env_image_reconcile || die "$NODE_ENV_IMAGE_WHY.$_woke_note
   This node's volume already exists (or could not be read), and that image is not known to be of this tree's
   network rules, so it is not replaced here: changing the consensus binary of a node that
   holds chain state is an upgrade, not a join. Run this command again with --after-upgrade <plan>
   once the node stands at that plan's halt: the chain confirms the halt, the node starts on this tree's node image,
   and the join goes on once it answers the plan applied. If the network moved to
   a new genesis, remove the node's volume (docker compose -f $NODE_KIT/docker-compose.yml down -v, keys copied
   out first) and re-run. To keep this node on that image deliberately, name it by its image ID (the line
   DENDRA_NODE_IMAGE=<the ID that docker image inspect --format {{.Id}} prints for it>, an operator's choice that
   join.sh starts as it is) and remove the DENDRA_NODE_IMAGE_BUILT_FOR and DENDRA_NODE_IMAGE_SET_BY lines; to drop
   it, remove all three lines."
  # A node that holds the chain below the height of a plan of this tree is not rebuilt on this tree's binary.
  node_plan_gate || die "$NODE_PLAN_WHY."
  # The prebuilt image for a new node when the clone pins one, else a build from the clone: node_compose_up.
  if ! node_compose_up; then
    node_up_failure_report
    die "docker compose up failed for the node (the preflight verdict, if it refused, is printed above)"
  fi
  if ! after_upgrade_finish; then
    # The node already runs this tree's node image: the clone stays on this tree, and the command to run again is named.
    _au_rerun="$(kit_update_hint rerun)"
    case " $_au_rerun " in *" --after-upgrade "*) : ;; *) _au_rerun="$_au_rerun --after-upgrade $AFTER_UPGRADE" ;; esac
    die "$AFTER_UPGRADE_WHY. Nothing is rolled back: the binary before the upgrade cannot pass the halt.
   Keep the clone on this tree: moving it back (git checkout kit-before-update) leaves the node on this tree's
   node image under the older tree's kit. Run this command again once the node answers the plan applied
   (docker compose -f $NODE_KIT/docker-compose.yml exec node dendrad query upgrade applied $AFTER_UPGRADE); it asks
   the node again: $_au_rerun"
  fi
  announce_sync_plan
  if ! wait_for_sync; then
    sync_failure_report
    # The fatal sentence carries the measurement, not a hypothesis. Whatever a reader keeps from this
    # run, it is this line — so it names the height, the head, the rate and the fact that the node
    # itself is unaffected, and it points at nothing it has not observed.
    if [ "${FORK_STATE:-unknown}" = "fork" ]; then
      _fork_img="$(_env_file_get "$NODE_KIT/.env" DENDRA_NODE_IMAGE)"
      die "Consensus fork at height $FORK_H: this node computes $FORK_LOCAL where the network published $FORK_NET. This is not a slow sync, and re-running will not fix it: the binary is not built from the source this chain runs${_fork_img:+ (the node runs the image that the line DENDRA_NODE_IMAGE=$_fork_img of $NODE_KIT/.env names)}. Do not bond on this node."
    fi
    if [ "${SYNC_BELOW_PLAN:-0}" = 1 ]; then
      die "$SYNC_WHY. Re-running this command changes nothing for this home: remove it (docker compose -f $NODE_KIT/docker-compose.yml down -v, keys copied out first if you have used them, see the report above), then run this command again; the next state sync takes the newest snapshot the peers offer."
    fi
    if [ "${SYNC_H:-?}" = 0 ] && { [ "${SS_LOG:-}" = discovering ] || [ "${SS_LOG:-}" = offered ]; }; then
      die "$SYNC_WHY. The node is still up and still trying; re-running this command changes nothing for a home created for a state sync. To replay from block 1: docker compose -f $NODE_KIT/docker-compose.yml down -v, then this command with --replay (see the report above)."
    fi
    die "stopped waiting for the sync at height $SYNC_H of a network head at $SYNC_HEAD ($(_fmt_rate "$SYNC_RATE_CBS") sustained, height last moved ${SYNC_STALL_FOR} s ago, waited ${SYNC_ELAPSED} s): $SYNC_WHY. The node container is still running and still syncing — see the report above; re-run this command to pick it up."
  fi
}

run_validator(){
  say "== [join] role: validator (sync -> confirmed bond -> VRF anchoring) =="
  # Check the genesis before starting a node that will sign blocks and hold a bond.
  verify_genesis_info
  verify_consensus_epoch
  verify_kit_version
  verify_release_signers
  # What this run costs, stated before anything is spent.
  # The bond instructions and the jail figures both live at the end of this function, i.e. behind the
  # sync wait — which, with no state-sync trust point published, is tens of minutes. An operator who
  # walks away during that wait has been told nothing about the risk they are about to take on. This
  # block is a forward reference, not a second copy: it names the exposure and hands over the chain
  # reads, and the figures themselves are still printed once, at the end, by validator_health_notice.
  say ""
  say "  What this command is about to do, in order:"
  say "    1. start a full node and wait until it has caught up (the long step, see the note below);"
  say "    2. print the bond instructions. join.sh bonds nothing on its own, ever;"
  say "    3. print your jail exposure read from the chain, and schedule an hourly watch."
  say ""
  say "  Read this before step 2 rather than after it:"
  say "  once bonded, unplanned downtime jails your validator and takes a percentage of your"
  say "  stake. Any outage that outlasts the window is enough, and nothing warns you — your node keeps"
  say "  running, it simply stops being in the consensus set. How many blocks you may miss, for how"
  say "  long you stay jailed and what fraction is taken are governed parameters of this chain: no"
  say "  figure for them is written into this script, and none is repeated here. Read them yourself,"
  say "  now or at the end of this run:"
  _jail_params_cmds
  say ""
  start_local_node
  cat <<'EOF'
  Plan a bond of 1 DNDR. This creates local keys and prints your operator address.
      bash deploy/bond_validator.sh --amount 1000000
  Store the key backup offline. Send the requested DNDR to your address and repeat the plan.
  To lock the stake, register the VRF key and restart the node, run
      bash deploy/bond_validator.sh --amount 1000000 --yes-bond
  Use the same amount in both commands. For a snapshot, add --accept-statesynced-node to both.
  Check peer access with bash deploy/node_reachability.sh.
EOF
  validator_health_notice
}

# Benches source the validator functions without starting a node.
case "${DENDRA_JOIN_LIB:-0}" in 1) return 0 2>/dev/null || exit 0;; esac

check_prereqs
run_validator
