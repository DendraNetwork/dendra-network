#!/usr/bin/env bash
# uninstall.sh -- remove what the Dendra kit set up on this host. Plan first, nothing without --yes.
#
# What it measures, then prints as a plan (nothing is assumed: what is not there is not in the plan):
#   - the compose projects started from this clone's kits (deploy/testnet-miner, deploy/testnet-node),
#     found by the labels compose puts on their containers: every container, whatever its profile;
#   - one identity per card (deploy/join.sh --gpus): the project of every slot the miner kit's machine files
#     name (deploy/testnet-miner/gpu/<k>/.env), with or without a container, since a slot whose containers
#     are gone still holds a staked key in its own miner-keys volume;
#   - their volumes: the miner's keys (miner-keys), the model weights, the node's chain data (node-data);
#   - the `dendra-chain` network the node kit owns, and the `dendra-rig` network of a shared CPU judge;
#   - the crontab lines that run a file of this clone (the capacity re-publication, the validator watch,
#     the miner self-test, anything else pointing into it); other lines are never touched;
#   - the miner self-test's files next to the miner kit (miner-health.ALERT, miner-health.last.json, miner-health.EXITED);
#   - the desktop application's files, when they point at this clone, and its settings (app.json);
#   - whether each miner identity of this host is still registered on the chain, read through the miner kit's
#     exit tool (deploy/testnet-miner/exit-miner.sh --status), in three states: registered, not registered,
#     unknown (a registration that could not be read is never "not registered"). One reading per miner key
#     volume of this clone: a volume no reading covers is unknown, and a reading of a volume this clone does
#     not hold (another clone's project) is set aside. The reading builds and pulls nothing: without the
#     miner image on this host it is unknown.
#
# A registered miner is not uninstalled. Removing the kit does not take a miner off the network: its stake
#   stays locked under its identity, a judge declaration it holds can keep it drawn onto audit juries it no longer answers, until its missed draws
#   reach judge_missed_draws_max or neither its last verdict nor its declaration is within judge_verdict_window_blocks, and a job of
#   its own under audit waits for a reveal it no longer files. Leaving is exit-miner.sh's job (it gives the
#   stake back), and --yes is refused while an identity of this host is registered (exit 2), or while that
#   cannot be read (exit 3). --keep-registration removes the kit anyway and keeps the keys, so that the
#   identity can still leave from a kit installed again on them; never with --delete-keys, which is refused
#   until every identity reads as not registered.
#
# What --yes does, in this order:
#   1. backs up the miner's keys and the node's keys (everything in node-data except the chain data) into
#      $HOME/dendra-backup-<UTC>, readable by you only, outside the clone, encrypted with a passphrase you
#      type once (or give on --passphrase-fd), never unencrypted: one archive of deploy/testnet-miner/
#      backup-keys.sh per miner key volume, holding the volume and its keyring passphrase file, read back and
#      opened before it is reported (backup-keys.sh restore puts it back), and one archive of the node keys
#      encrypted the same way, opened and listed. A backup that cannot be made or verified, or no passphrase
#      to encrypt with, stops the run: nothing is removed;
#   2. stops and removes the containers and their images: docker compose -p <project> down --rmi all.
#      Never `down -v`: volumes are removed one by one, by name, below. The slots k go first, highest first,
#      without --rmi (they run the images slot 0 runs), then slot 0 with --rmi all;
#   3. removes the model-weight volumes, and node-data only for a node measured as not a validator;
#   4. removes this clone's crontab lines, keeping every other line byte for byte, and reads the table
#      back to check it; then the miner self-test's files, which no scheduled run can write again;
#   5. removes the application's launcher, menu entry, icon and settings.
#
# What it always keeps (and prints the commands that would remove each):
#   - the miner's keys (Docker volume dendra-miner_miner-keys, and dendra-miner-g<k>_miner-keys for each card's
#     identity): its address holds the stake and the Final Testnet Season payments. --delete-keys removes it
#     too, and only after the verified backup of the same run; that backup cannot be skipped;
#   - the slots' machine files (deploy/testnet-miner/gpu/): the table that binds each kept key to its card.
#     --delete-keys removes them, after the same verified backup;
#   - the keyring's passphrase (the file keyring-passphrase in the directory DENDRA_SECRETS_DIR names in the
#     miner kit's .env, by default ~/.config/dendra/miner-secrets): an encrypted keyring does not open
#     without it. The verified backup includes that file, inside the encrypted archive of its volume, and --delete-keys
#     removes that file with the volume, never alone, then the directory only if nothing else is left in
#     it. --delete-keys is refused when that directory is not one of its own (deploy/testnet-miner/
#     passphrase-dir.sh: $HOME, a directory above it, one that holds other files), so nothing of the
#     user's is removed;
#   - this clone; Docker, the NVIDIA container toolkit, the docker group, the apt repositories.
#
# A validator is not uninstalled. Stopping a bonded node jails it and slashes its stake. The voting power
#   of every running node of this clone is read (a second node project, DENDRA_PROJECT, is a node too):
#   above 0 on any of them, this script refuses; unreadable on any running one, it refuses too (unknown is
#   not "not a validator"). node-data is removed only for a project whose node was measured at 0; a stopped
#   node's is kept. A jailed validator also reads 0: its keys are in the backup. --keep-node leaves the node
#   kit entirely as it is.
#
# Mainnet uninstall checks all installed card projects before stopping any service. It keeps every
# key, passphrase, state volume and card binding. Each signer must be deregistered unless the operator
# chooses --keep-registration. The kit removes its daily update schedule and leaves hand-written lines.
# The application goes only when nothing of this clone's testnet kit is left on the host.
#
# Usage:
#   bash deploy/uninstall.sh                 # measure and print the plan, change nothing
#   bash deploy/uninstall.sh --yes           # do it (keys kept)
#   bash deploy/uninstall.sh --yes --delete-keys
#   bash deploy/uninstall.sh --yes --keep-node   # remove the miner side only
#   bash deploy/uninstall.sh --yes --keep-registration   # a miner still registered: remove the kit, keep its keys
#   --passphrase-fd <n>   the backup's passphrase from file descriptor <n> (its first line) instead of the terminal
#   bash deploy/uninstall.sh --network mainnet [--yes] [--keep-registration]   # the Go miner
#   --network <name>   testnet (the default: the testnet kit) or mainnet (the Go miner of deploy/mainnet-miner)
#   --dir <path>       with --network mainnet: where its install.sh wrote (default $HOME/dendra-miner)
#
# Under Windows: install.ps1 -Uninstall runs this file inside the distribution, then removes the logon
# task. Neither file unregisters the distribution (`wsl --unregister` deletes its volumes, keys included).
#
# Exit codes -- three answers, never two:
#   0  done, or nothing of the kit on this host
#   1  a step was attempted and failed (backup, removal, crontab write-back)
#   2  refused: changes needed and no --yes; a validator; a miner identity still registered on the chain; no
#      passphrase to encrypt the key backup with (no terminal and no --passphrase-fd, two entries that differ,
#      or one shorter than BK_MIN_PASSPHRASE of backup-keys.sh);
#      --delete-keys with no miner keys to back up, or with a passphrase that does not live in a directory of
#      its own
#   3  not measurable: Docker present but unreadable from this account, a running node whose voting power
#      cannot be read, a miner registration that cannot be read, a crontab that cannot be read -- an unknown
#      is never "nothing to remove"
set -u

# Older installs can still have keys and settings in the original kit layout.
YES=0; DELETE_KEYS=0; KEEP_NODE=0; KEEP_REG=0; PP_FD=""; NETWORK=testnet; GDIR=""
while [ $# -gt 0 ]; do case "$1" in
  --network) NETWORK="${2:-}"; case "$NETWORK" in mainnet|testnet) : ;; *) echo "[uninstall] --network takes mainnet or testnet"; exit 2;; esac; shift 2;;
  --dir) GDIR="${2:-}"; [ -n "$GDIR" ] || { echo "[uninstall] --dir takes the directory deploy/mainnet-miner/install.sh wrote into"; exit 2; }; shift 2;;
  --yes) YES=1; shift;;
  --delete-keys) DELETE_KEYS=1; shift;;
  --keep-node) KEEP_NODE=1; shift;;
  --keep-registration) KEEP_REG=1; shift;;
  --passphrase-fd) PP_FD="${2:-}"; case "$PP_FD" in ""|*[!0-9]*) echo "[uninstall] --passphrase-fd takes a file descriptor number"; exit 2;; esac; shift 2;;
  -h|--help) awk 'NR>1{ if ($0 !~ /^#/) exit; print }' "$0"; exit 0;;
  *) echo "[uninstall] unknown argument: $1 (see --help)"; exit 2;;
esac; done
[ -z "$GDIR" ] || [ "$NETWORK" = mainnet ] || { echo "[uninstall] --dir belongs to --network mainnet"; exit 2; }

say(){ printf '%s\n' "$*"; }
warn(){ printf '  [!] %s\n' "$*"; }
refuse(){ printf '  [refused] %s\n' "$*" >&2; }
unmeasurable(){ printf '  [?] %s\n' "$*" >&2; exit 3; }
fail(){ printf '  [FAILED] %s\n' "$*" >&2; exit 1; }

REPO="$(cd "$(dirname "$0")/.." 2>/dev/null && pwd)"
[ -n "$REPO" ] && [ -f "$REPO/deploy/join.sh" ] || { echo "[uninstall] the repository is not around this file (no deploy/join.sh)."; exit 3; }
REPO_P="$(cd "$REPO" && pwd -P)"
MINER_KIT="$REPO/deploy/testnet-miner"; LEGACY_NODE_KIT="$REPO/deploy/testnet-node"
NODE_KIT="$LEGACY_NODE_KIT"
if [ -r "$REPO/deploy/node-kit/docker-compose.yml" ] &&
   { [ ! -L "$NODE_KIT/docker-compose.yml" ] || [ ! -r "$NODE_KIT/docker-compose.yml" ]; }; then
  NODE_KIT="$REPO/deploy/node-kit"
fi
SECRETS_CHECK="$REPO/deploy/shared/passphrase-dir.sh"

node_kit_containers(){
  printf '%s\n' "$CTRS" | awk -F'|' -v legacy="$LEGACY_NODE_KIT" -v current="$REPO/deploy/node-kit" \
    -v legacy_p="$REPO_P/deploy/testnet-node" -v current_p="$REPO_P/deploy/node-kit" -v foreign="${1:-}" '
      { owned = ($2 == legacy || $2 == current || $2 == legacy_p || $2 == current_p) }
      foreign == "" ? owned : !owned && $1 == foreign'
}
CONFIG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/dendra"
APP_BIN="$HOME/.local/bin/dendra"
APP_DESK="$HOME/.local/share/applications/dendra.desktop"
APP_ICON="$HOME/.local/share/icons/hicolor/scalable/apps/dendra.svg"

# ---------------------------------------------------------------- 1. measure
say "== [uninstall] reading this host (clone: $REPO) =="

# Docker, three states: absent (nothing of the kit can be running), readable, unreadable. Unreadable is
# not "nothing to remove": a user not yet in the docker group gets "permission denied" from a daemon that
# runs the whole kit.
DOCKER=absent
if command -v docker >/dev/null 2>&1; then
  if docker info >/dev/null 2>&1; then DOCKER=up
  else
    unmeasurable "docker is installed but its daemon does not answer this account ('docker info' fails). Nothing can be said about the kit's containers and volumes. If you were just added to the docker group, log out and back in; or start the daemon. Nothing was changed."
  fi
fi

# Shared by both branches: the readers, the application's files and the backup passphrase.
# The validator guard. Each running node's own `dendrad status` carries validator_info.voting_power. It is
# parsed (python3, else jq), never matched as text, and it has no default: this is a safety criterion, and
# `dendrad status` is CometBFT's JSON, not proto3 -- it writes voting_power on every answer, zero included
# (cometbft rpc/core/types ValidatorInfo, no omitempty). So an absent, null, empty or non-integer value is
# a status this file does not recognise: unread, never 0. A missing validator_info, or no parser, too.
_vp_parse(){ # stdin: the status document -> prints the voting power, or nothing
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import json,sys
t=sys.stdin.read(); i=t.find("{")
try: d=json.loads(t[i:]) if i>=0 else None
except ValueError: d=None
if isinstance(d,dict) and isinstance(d.get("result"),dict): d=d["result"]
v=None
if isinstance(d,dict):
    for k in ("validator_info","ValidatorInfo"):
        if isinstance(d.get(k),dict): v=d[k]; break
p=v.get("voting_power", v.get("VotingPower")) if v is not None else None
if isinstance(p,int) and not isinstance(p,bool) and p>=0: print(p)
elif isinstance(p,str) and p.isascii() and p.isdigit(): print(int(p))' 2>/dev/null
  elif command -v jq >/dev/null 2>&1; then
    jq -r '(.result // .) | (.validator_info // .ValidatorInfo) | select(type=="object") | (.voting_power // .VotingPower) | select(type=="string" or type=="number") | tostring | select(test("^[0-9]+$"))' 2>/dev/null
  fi
}
# The application: its launcher is ours only when it runs this clone's dendra_app.py.
APP_FILES=()
if [ -f "$APP_BIN" ] && grep -qF -- "$REPO/deploy/app/dendra_app.py" "$APP_BIN" 2>/dev/null; then
  APP_FILES+=("$APP_BIN")
  [ -f "$APP_DESK" ] && APP_FILES+=("$APP_DESK")
  [ -f "$APP_ICON" ] && APP_FILES+=("$APP_ICON")
fi
[ -f "$CONFIG_DIR/app.json" ] && APP_FILES+=("$CONFIG_DIR/app.json")
_list(){ local f o=""; for f in "$@"; do o="${o:+$o }$(printf '%q' "$f")"; done; printf '%s' "$o"; }

step(){ printf '\n== [uninstall] %s ==\n' "$*"; }
# _pp_get -> the archive passphrase in DKB_PP, asked once for every archive of this run: from --passphrase-fd,
# else twice on the terminal without echo. Never an argument, never a file, never printed.
# Returns 0, 1 none given, 2 no terminal, 3 the two entries differ, 4 shorter than BK_MIN_PASSPHRASE.
DKB_PP=""
_pp_get(){
  local again=""
  if [ -n "$PP_FD" ]; then
    IFS= read -r -u "$PP_FD" DKB_PP || [ -n "$DKB_PP" ] || return 1
  else
    { : < /dev/tty; } 2>/dev/null || return 2
    printf '  Archive passphrase for the key backup (at least %s characters, never shown): ' "$BK_MIN" > /dev/tty
    IFS= read -rs DKB_PP < /dev/tty || { echo > /dev/tty; return 1; }
    echo > /dev/tty
    printf '  The same passphrase again: ' > /dev/tty
    IFS= read -rs again < /dev/tty || { echo > /dev/tty; return 1; }
    echo > /dev/tty
    [ "$again" = "$DKB_PP" ] || { DKB_PP=""; return 3; }
  fi
  [ -n "$DKB_PP" ] || return 1
  [ "${#DKB_PP}" -ge "$BK_MIN" ] || { DKB_PP=""; return 4; }
  return 0
}

# ---------------------------------------------------------------- the Go miner of one network (--network mainnet)
# Its own project, volumes and files (see the header). Everything of it is measured, decided and removed here, and
# this block always exits: nothing of the testnet kit below runs.
if [ "$NETWORK" = mainnet ]; then
  GP="dendra-miner-$NETWORK"; GV="dendra-$NETWORK"; GKIT="$REPO/deploy/mainnet-miner"
  [ "$DELETE_KEYS" = 0 ] || { refuse "Mainnet uninstall keeps every key. Omit --delete-keys."; exit 2; }
  KEYTOOL="$REPO/deploy/shared/backup-keys.sh"
  [ "$KEEP_NODE" = 0 ] || { refuse "--keep-node belongs to the testnet node kit: the $NETWORK miner is one project. Nothing was changed."; exit 2; }
  [ -n "$GDIR" ] || GDIR="$HOME/dendra-miner"
  case "$GDIR" in /*) : ;; *) GDIR="$PWD/$GDIR" ;; esac
  say "== [uninstall] reading this host for the $NETWORK miner (clone: $REPO) =="
  # The directories the installer wrote for this network, one per chain id.
  GCHAINS=""
  for _e in "$GDIR"/*/.env; do
    [ -f "$_e" ] || continue
    [ "$(sed -n 's/^DENDRA_NETWORK=//p' "$_e" 2>/dev/null | head -1 | tr -d '\r[:space:]')" = "$NETWORK" ] || continue
    GCHAINS="${GCHAINS:+$GCHAINS
}${_e%/.env}"
  done
  GN="$(printf '%s\n' "$GCHAINS" | grep -c .)"
  GCHAIN=""; [ "$GN" = 1 ] && GCHAIN="$GCHAINS"
  GOWNER=""
  if [ "$YES" = 1 ] && [ -n "$GCHAIN" ]; then
    exec 9>>"$GCHAIN/.kit-update.lock" && flock -xn 9 || { refuse "The kit update lock is busy or unavailable."; exit 2; }
  fi
  CTRS=""; VOLS=""
  if [ "$DOCKER" = up ]; then
    CTRS="$(docker ps -a --format '{{.Label "com.docker.compose.project"}}|{{.Label "com.docker.compose.project.working_dir"}}|{{.Label "com.docker.compose.service"}}|{{.State}}|{{.Names}}' 2>/dev/null)" \
      || unmeasurable "docker ps failed: the containers cannot be listed."
    VOLS="$(docker volume ls -q 2>/dev/null)" || unmeasurable "docker volume ls failed: the volumes cannot be listed."
  fi
  slots="$(printf '%s\n' "$CTRS" | sed -nE 's/^dendra-miner-mainnet-g([1-9][0-9]?)[|].*/\1/p'
    printf '%s\n' "$VOLS" | sed -nE 's/^dendra-mainnet-g([1-9][0-9]?)-.*/\1/p')"
  projects=(); model_volumes=(); search_volumes=(); kept_volumes=(); keys=(); key_dirs=()
  GCTRS=""; blocked=""; blocked_project=""; blocked_miner=""; blocked_why=""
  for slot in $(printf '%s\n' 0 "$slots" | sort -run); do
    [[ $slot =~ ^(0|[1-9][0-9]?)$ ]] && [ "$slot" -le 63 ] || continue
    suffix=""; slot_dir="$GCHAIN"
    if [ "$slot" != 0 ]; then suffix="-g$slot"; slot_dir="${GCHAIN:+$GCHAIN/gpu/$slot}"; fi
    GP="dendra-miner-mainnet$suffix"; GV="dendra-mainnet$suffix"
    rows="$(printf '%s\n' "$CTRS" | awk -F'|' -v p="$GP" '$1 == p')"
    GOTHER="$(printf '%s\n' "$rows" | awk -F'|' -v a="$GKIT" -v b="$REPO_P/deploy/mainnet-miner" 'NF && $2 != a && $2 != b { print $2 }' | sort -u | head -1)"
    if [ -n "$GOTHER" ]; then
      say "  other clone  : $GP was started from $GOTHER. Its containers and volumes are kept."
      continue
    fi
    [ -z "$rows" ] || { projects+=("$GP"); GCTRS+="$rows"$'\n'; }
    GHAS_KEYS=0
    while IFS= read -r v; do
      case "$v" in
        "$GV-miner-keys") GHAS_KEYS=1; keys+=("$v"); key_dirs+=("$slot_dir") ;;
        "$GV-ollama-models"|"$GV-ollama-judge-models") model_volumes+=("$v") ;;
        dendra-mainnet-search-*) [ "$slot" != 0 ] || search_volumes+=("$v") ;;
        "$GV-"*) [[ $v =~ ^dendra-mainnet-g[0-9]+- ]] && [ "$slot" = 0 ] || kept_volumes+=("$v") ;;
      esac
    done <<< "$VOLS"
    GMINER="$(printf '%s\n' "$rows" | awk -F'|' '$3 == "miner" && $4 == "running" { print $5; exit }')"
    if [ "$GHAS_KEYS" = 0 ] && [ -z "$GMINER" ]; then continue; fi
    GREG=unknown; GWHY="the miner is stopped or its registration could not be read"
    if [ -n "$GMINER" ] && reading="$(docker exec "$GMINER" /usr/local/bin/dendra-miner reading registration 2>/dev/null)"; then
      case "$reading" in
        registered) GREG=registered ;;
        refused|deferred:*|mismatch) GREG=no ;;
        pending|unread) GWHY="the miner answers '$reading'" ;;
      esac
    fi
    say "  registration : $GP $GREG"
    if [ "$GREG" = registered ] || { [ "$GREG" = unknown ] && [ -z "$blocked" ]; }; then
      blocked="$GREG"; blocked_project="$GP"; blocked_miner="$GMINER"; blocked_why="$GWHY"
      GOWNER=""
      if [ -n "$slot_dir" ] && [ -f "$slot_dir/dendra-miner.conf" ]; then
        GOWNER="$(sed -n 's/^[[:space:]]*owner[[:space:]]*=[[:space:]]*//p' "$slot_dir/dendra-miner.conf" | head -1 | tr -d '\r[:space:]')"
        [[ $GOWNER =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] || GOWNER=""
      fi
    fi
  done
  # A node of this project that runs is a node like any other: stopping a bonded validator jails and slashes it.
  while IFS='|' read -r _ _ _s _st _c; do
    [ "$_s" = node ] && [ "$_st" = running ] || continue
    _v="$(docker exec "$_c" dendrad status 2>&1 | _vp_parse | tail -1)"
    case "$_v" in
      0) : ;;
      ''|*[!0-9]*) unmeasurable "the node $_c runs and its voting power cannot be read (dendrad status, or no python3/jq to parse it): an unread voting power is not a zero, and stopping a bonded validator slashes it. Nothing was changed." ;;
      *) refuse "the node $_c is a validator (voting power $_v): stopping it jails it and slashes its stake. Unbond first, wait until its voting power reads 0, then run this again. Nothing was changed."; exit 2 ;;
    esac
  done <<EOF
$GCTRS
EOF
  # The application is shared with the testnet kit of this clone: it goes only when nothing of that kit is left.
  GTESTNET=0
  [ -z "$(node_kit_containers)" ] || GTESTNET=1
  printf '%s\n' "$CTRS" | awk -F'|' -v a="$MINER_KIT" -v b="$REPO_P/deploy/testnet-miner" '$2 == a || $2 == b { f = 1 } END { exit f ? 0 : 1 }' && GTESTNET=1
  printf '%s\n' "$VOLS" | grep -E '^dendra-miner(-g[0-9]+)?_miner-keys$' >/dev/null && GTESTNET=1

  say "  docker       : $DOCKER"
  say "  projects     : ${projects[*]:-none}"
  say "  settings     : ${GCHAINS:-none under $GDIR}"
  [ "${#APP_FILES[@]}" -gt 0 ] && [ "$GTESTNET" = 1 ] && { say "  application  : kept, the testnet kit of this clone is still on this host"; APP_FILES=(); }
  if [ -n "$GCHAIN" ] && grep -Fxq "root='$GCHAIN'" "$APP_BIN" 2>/dev/null && grep -Fxq '# Dendra mainnet browser launcher' "$APP_BIN"; then
    APP_FILES+=("$APP_BIN" "$APP_DESK" "$APP_ICON")
  fi
  # Hand-written schedule entries are reported for manual removal.
  GCRON=none; GCRON_LINES=""
  if command -v crontab >/dev/null 2>&1; then
    _ce="$(mktemp)"
    if _t="$(crontab -l 2>"$_ce")"; then
      GCRON_LINES="$(printf '%s\n' "$_t" | grep -v '^[[:space:]]*#' | grep -F 'mainnet-miner/kit_update.sh' || true)"
      [ -z "$GCRON_LINES" ] || GCRON=found
    elif ! grep -qi 'no crontab' "$_ce" 2>/dev/null; then
      GCRON=unread
    fi
    rm -f "$_ce"
  fi
  _scheduled(){
    case "$GCRON" in
      found)
        say "  In your crontab, left as it is: it can install the miner again at a later release. Remove it (crontab -e):"
        printf '%s\n' "$GCRON_LINES" | sed 's/^/    /' ;;
      unread)
        say "  The crontab could not be read: check it (crontab -l) for a line that runs mainnet-miner/kit_update.sh,"
        say "  which can install the miner again at a later release." ;;
    esac
  }

  # A miner kit that asks the router to open its node's port takes that opening back itself: `upnp.sh remove`,
  # which can be run twice and exits 0 when there is nothing to take back. It is run when something of this clone's
  # miner is being removed and the installed kit carries the file; a kit without it has nothing to call. It is told
  # the miner's directory, where it keeps the record of what it opened: in its default one it would find nothing.
  GUPNP=""; GUPNP_ARGS=(remove --dir "$GDIR" --network "$NETWORK")
  if [[ " ${projects[*]} " == *" dendra-miner-mainnet "* || " ${model_volumes[*]} " == *" dendra-mainnet-ollama-"* ]] && [ -f "$GKIT/upnp.sh" ]; then GUPNP="$GKIT/upnp.sh"; fi
  GUPNP_CMD="bash$(printf ' %q' "$GUPNP" "${GUPNP_ARGS[@]}")"

  PLAN=""
  add(){ PLAN="${PLAN}  - $1
"; }
  [ -n "$GUPNP" ] && add "$GUPNP_CMD   (closes the node's port on the router, if it was opened, before the containers go; the removal goes on if this fails)"
  down_args(){
    down=(docker compose -p "$1" down)
    # All cards share images. Remove them after the last project releases them.
    [ "$1" != "${projects[-1]}" ] || down+=(--rmi all)
  }
  for GP in "${projects[@]}"; do
    down_args "$GP"
    add "${down[*]}   (keeping volumes)"
  done
  for v in "${model_volumes[@]}"; do add "docker volume rm $v   (model weights)"; done
  # The web engine goes only when this kit downloaded it and no other container is made from it.
  GSEARCH="$GKIT/search.sh"; search_images=()
  if [ -n "$GCHAIN" ] && [ -f "$GSEARCH" ] && [ "$DOCKER" = up ] && [[ " ${projects[*]} ${search_volumes[*]}" == *" dendra-"* ]]; then
    mapfile -t search_images < <(bash "$GSEARCH" "$GCHAIN" images)
  else GSEARCH=""; fi
  for v in "${search_volumes[@]}"; do add "docker volume rm $v   (web search)"; done
  for v in "${search_images[@]}"; do add "docker image rm $v   (web engine, kept if another container uses it)"; done
  managed_cron=0
  cron_id="$(printf '%s' "$(realpath -m -- "$GDIR")" | sha256sum | cut -c1-32)"
  if [ -n "$GCHAIN" ] && [ -r "$GKIT/update-cron.sh" ] &&
     grep -Eq " # dendra-(kit-update|node-watch|memory):$NETWORK:$cron_id$" <<< "${_t:-}"; then
    managed_cron=1
    add "Remove the kit schedule for $GDIR"
  fi
  # The systemd timer or the background process that makes the visits where no cron runs (update-schedule.sh).
  # Its units can outlive the file they run: an update without sudo may leave them when it moves the visits to cron.
  managed_schedule=0
  # shellcheck disable=SC2034,SC2030,SC2031  # timer_files, from update-schedule.sh, reads DIR
  if [ -n "$GCHAIN" ] && [ -r "$GKIT/update-schedule.sh" ] &&
     { [ -f "$GCHAIN/schedule-tick.sh" ] || ( source "$GKIT/update-schedule.sh"; DIR="$GDIR"; timer_files ); }; then
    managed_schedule=1
    add "Remove the kit's own schedule for $GDIR (systemd timer or background process)"
  fi
  [ "${#APP_FILES[@]}" -gt 0 ] && add "remove the application files: $(_list "${APP_FILES[@]}")"
  GWORK="$PLAN"

  _kept(){
    say "  Retained on this host:"
    for i in "${!keys[@]}"; do
      say "    miner keys : ${keys[i]}"
      if [ -n "${key_dirs[i]}" ]; then
        say "    back it up : sudo bash $(printf '%q' "$KEYTOOL") backup --network $NETWORK --volume ${keys[i]} --secrets-dir $(printf '%q' "${key_dirs[i]}/secrets") --to $(printf '%q' "$HOME/dendra-backup")"
        say "    passphrase : $(printf '%q' "${key_dirs[i]}/secrets/keyring-passphrase")"
      fi
    done
    for v in "${kept_volumes[@]}"; do
      case "$v" in
        *-miner-state|*-hw-detail|*-node-data) say "    volume     : docker volume rm $v   (after backing up any needed data)" ;;
        *) say "    volume     : $v (contents unknown)" ;;
      esac
    done
    [ -z "$GCHAINS" ] || say "    settings   : $GCHAINS (including card bindings and secrets)"
    say "    this clone, Docker and the apt repositories"
  }

  say ""
  say "== [uninstall] plan =="
  if [ -z "$GWORK" ]; then
    say "  nothing of the $NETWORK miner to remove on this host (from this clone). Nothing to do."
    _kept
    _scheduled
    exit 0
  fi
  if [ -n "$blocked" ] && [ "$KEEP_REG" = 0 ]; then
    say "  - $blocked_project: registration is $blocked. Resolve it first, or pass --keep-registration."
  fi
  printf '%s' "$PLAN"
  say ""
  _kept
  _scheduled
  if [ "$YES" != 1 ]; then
    say ""
    say "  Nothing was done. Re-run with --yes to apply the plan above."
    exit 2
  fi
  if [ "$KEEP_REG" = 0 ]; then
    case "$blocked" in
      registered)
        refuse "$blocked_project is still registered on the chain. Delete it with its owner wallet${GOWNER:+ ($GOWNER)}, then read its registration again (docker restart $blocked_miner), or use --keep-registration."
        exit 2 ;;
      unknown) unmeasurable "The registration of $blocked_project could not be read ($blocked_why). Read it again or pass --keep-registration." ;;
    esac
  fi
  if [ -n "$GCHAIN" ]; then
    : >> "$GCHAIN/.kit-removed" || fail "cannot record the removal. Check write access to $GCHAIN and retry."
  fi
  remove_app=0
  if [ -n "$GCHAIN" ] && [ -f /etc/systemd/system/dendra-miner-app.service ] &&
     grep -Fxq "ExecStart=$GCHAIN/app/dendra-miner app --installation $GCHAIN" /etc/systemd/system/dendra-miner-app.service; then
    elevate=(); [ "$(id -u)" = 0 ] || elevate=(sudo)
    "${elevate[@]}" systemctl disable --now dendra-miner-app.service || fail "cannot stop the miner app"
    if [ -f /etc/systemd/system/dendra-miner-judge.service ] &&
       grep -Fxq "ExecStart=$GCHAIN/app/dendra-miner app --installation $GCHAIN --judge-worker" /etc/systemd/system/dendra-miner-judge.service; then
      "${elevate[@]}" systemctl disable --now dendra-miner-judge.path || fail "cannot stop the judge request watcher"
      "${elevate[@]}" systemctl stop dendra-miner-judge.service || fail "cannot stop the judge switch worker"
      "${elevate[@]}" rm -f /etc/systemd/system/dendra-miner-judge.{path,service} || fail "cannot remove the judge worker units"
    fi
    "${elevate[@]}" rm -f /etc/systemd/system/dendra-miner-app.service || fail "cannot remove the miner app unit"
    "${elevate[@]}" systemctl daemon-reload || fail "cannot reload systemd"
    if [ -f "$GCHAIN/app/judge-cron-managed" ]; then
      source "$REPO/deploy/mainnet-miner/app-cron.sh" || fail "cannot read the app schedule helper"
      app_cron_entry "$GCHAIN" remove || fail "cannot remove the judge worker schedule"
    fi
    remove_app=1
  elif [ -n "$GCHAIN" ] && [ -f "$GCHAIN/app/cron-managed" ]; then
    source "$REPO/deploy/mainnet-miner/app-cron.sh" || fail "cannot read the app schedule helper"
    app_cron_entry "$GCHAIN" remove || fail "cannot remove the miner app schedule"
    remove_app=1
  elif [ -n "$GCHAIN" ] && [ -f "$GCHAIN/app/session-only" ]; then
    remove_app=1
  fi
  if [ "$remove_app" = 1 ]; then
    rm -f -- "$GCHAIN/app/session-only" "$GCHAIN/app/vote-alert-state.json" || fail "cannot remove the app session and vote alert records. Check access to $GCHAIN/app."
    # The app's alert setting goes below. The .env line it replaced must not send alerts again after a reinstall.
    alert_line='^(# Refused alert address: |[ \t]*(export[ \t]+)?DENDRA_MINER_ALERT_URL[ \t]*=)'
    if [ -e "$GCHAIN/app/alerts.env" ] && [ -n "$(sed -nE "/$alert_line/p" "$GCHAIN/.env")" ]; then
      sed -i -E "/$alert_line/d" "$GCHAIN/.env" || fail "cannot remove the old alert address from $GCHAIN/.env"
      say "  [OK] the alert address the app had replaced is removed from $GCHAIN/.env"
    fi
    rm -f -- "$GCHAIN/app/judge-cron-managed" "$GCHAIN/app/judge-request.json" "$GCHAIN/app/judge-result" || fail "cannot remove judge switch files"
    rm -f -- "$GCHAIN/app/cron-managed" "$GCHAIN/app/run.lock" "$GCHAIN/app-public/url" "$GCHAIN/app-public/local-url" "$GCHAIN/app/access-token" "$GCHAIN/app/https.pem" "$GCHAIN/app/fingerprint" "$GCHAIN/app/started" "$GCHAIN/app/kit-clone" "$GCHAIN/app/alerts.env" "$GCHAIN/app/alert-state.json" "$GCHAIN/app/install_app.sh" "$GCHAIN/app/dendra.svg" "$GCHAIN/app/dendra-miner" || fail "cannot remove the miner app files"
  fi
  if [ "$managed_cron" = 1 ]; then
    source "$GKIT/update-cron.sh" || fail "cannot read the kit's schedule helper"
    # shellcheck disable=SC2034  # install_kit_update_cron, from the sourced update-cron.sh, reads these three
    { DIR="$GDIR"; KITDIR="$GKIT"; AUTO_UPDATE=0; }
    install_kit_update_cron || fail "cannot remove the update schedule. Check crontab -l."
    GCRON_LINES="$(crontab -l | grep -v '^[[:space:]]*#' | grep -F 'mainnet-miner/kit_update.sh' || true)"
    [ -n "$GCRON_LINES" ] || GCRON=none
  fi
  if [ "$managed_schedule" = 1 ]; then
    source "$GKIT/update-schedule.sh" || fail "cannot read the kit's update schedule helper"
    # shellcheck disable=SC2034  # update-schedule.sh reads these two
    { DIR="$GDIR"; CHAINDIR="$GCHAIN"; }
    # shellcheck disable=SC2329  # schedule_timer, from update-schedule.sh, calls it
    priv(){ if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi; }
    # The background process ends by itself once its file is gone.
    rm -f -- "$GCHAIN/schedule-tick.sh" "$GCHAIN/.kit-update.probe" || fail "cannot remove the kit's schedule file"
    schedule_timer off || fail "cannot remove the kit's systemd timer $(timer_unit).timer"
  fi

  # Before the containers go, since the script may need the miner's image. It is bounded, reads nothing from the
  # terminal, and its failure does not keep the miner installed.
  GUPNP_RC=0
  if [ -n "$GUPNP" ]; then
    step "taking back the router port opening of the node (upnp.sh remove)"
    _bound=(); command -v timeout >/dev/null 2>&1 && _bound=(timeout -k 10 120)
    ( cd / && "${_bound[@]}" bash "$GUPNP" "${GUPNP_ARGS[@]}" </dev/null ) || GUPNP_RC=$?
    [ "$GUPNP_RC" = 0 ] || warn "upnp.sh remove exited $GUPNP_RC (see above): the removal goes on."
  fi
  # Before the projects, whose removal takes the images of their containers with it.
  [ -z "$GSEARCH" ] || bash "$GSEARCH" "$GCHAIN" remove || warn "the containers of the web search are left to the removal of the project."
  for GP in "${projects[@]}"; do
    step "removing the miner project $GP"
    down_args "$GP"
    ( cd / && "${down[@]}" ) || fail "docker compose -p $GP down failed."
  done
  for v in "${model_volumes[@]}"; do
    docker volume rm "$v" >/dev/null 2>&1 || fail "docker volume rm $v failed (still used by a container?)."
    say "  [OK] volume $v removed"
  done
  for v in "${search_volumes[@]}"; do
    if docker volume rm "$v" >/dev/null 2>&1; then say "  [OK] volume $v removed"; else warn "docker volume rm $v failed. Check docker ps -a, then run it again."; fi
  done
  for v in "${search_images[@]}"; do
    if docker image rm "$v" >/dev/null 2>&1; then say "  [OK] image $v removed"; else say "  image $v kept: another container uses it"; fi
  done
  # The choice of the miner stays with the settings: a search that was turned off stays off at the next installation.
  [ -z "$GSEARCH" ] || rm -f -- "$GCHAIN/web-search.last" "$GCHAIN/web-search.images" "$GCHAIN/web-search.yml" "$GCHAIN/web-search.refused"
  if [ "${#APP_FILES[@]}" -gt 0 ]; then
    rm -f -- "${APP_FILES[@]}"
    rmdir "$CONFIG_DIR" 2>/dev/null || true
    say "  [OK] application files removed"
  fi
  say ""
  say "  Done."
  if [ "$GUPNP_RC" != 0 ]; then
    say "  The router's port opening was not confirmed removed: remove it on the router, or run"
    say "    $GUPNP_CMD"
  fi
  _scheduled
  exit 0
fi

# Containers of this clone's kits, by the labels compose writes (project, working directory, service,
# state). The working directory is what ties a project to this clone: two clones share the miner's
# fixed project name, and only the one that started it owns it.
CTRS=""; NODE_CTRS=""; MINER_PROJ=""; NODE_PROJ=""; NODE_RUNNING=""
if [ "$DOCKER" = up ]; then
  CTRS="$(docker ps -a --format '{{.Label "com.docker.compose.project"}}|{{.Label "com.docker.compose.project.working_dir"}}|{{.Label "com.docker.compose.service"}}|{{.State}}|{{.Names}}' 2>/dev/null)" \
    || unmeasurable "docker ps failed: the containers cannot be listed."
  _proj_of(){ # _proj_of <kit dir> -> distinct project names whose containers were started from it
    printf '%s\n' "$CTRS" | awk -F'|' -v a="$1" -v b="$2" '$1!="" && ($2==a || $2==b) {print $1}' | sort -u
  }
  MINER_PROJ="$(_proj_of "$MINER_KIT" "$REPO_P/deploy/testnet-miner")"
  NODE_CTRS="$(node_kit_containers)"
  NODE_PROJ="$(printf '%s\n' "$NODE_CTRS" | awk -F'|' '$1 != "" { print $1 }' | sort -u)"
  # Every running node container of this clone, one "<project>|<container>" per line. Not the first one:
  # docker ps lists the newest first, and a second node project started from the same kit (a try-out next
  # to a validator) would hide the validator behind it.
  NODE_RUNNING="$(printf '%s\n' "$NODE_CTRS" | awk -F'|' '$3=="node" && $4=="running" {print $1 "|" $5}')"
fi
# Volumes are not labelled with a directory: they are named <project>_<volume>. The miner's project name
# is fixed by its compose file; the node's comes from the node kit (DENDRA_PROJECT), read the way compose
# resolves it. A project with no container left still has its volumes found this way.
NODE_COMPOSE=(docker compose)
if [ ! -e "$NODE_KIT/.env" ] && [ -f "$LEGACY_NODE_KIT/.env" ]; then
  NODE_COMPOSE+=(--env-file "$LEGACY_NODE_KIT/.env")
fi
NODE_NAME_CFG="$( cd "$NODE_KIT" 2>/dev/null && "${NODE_COMPOSE[@]}" config 2>/dev/null | sed -n 's/^name:[[:space:]]*//p' | head -1 | tr -d '[:space:]"' )"
VOLS=""
if [ "$DOCKER" = up ]; then
  VOLS="$(docker volume ls -q 2>/dev/null)" || unmeasurable "docker volume ls failed: the volumes cannot be listed."
fi
has_vol(){ printf '%s\n' "$VOLS" | grep -xF -- "$1" >/dev/null; }
# A project name whose containers were started from another directory belongs to another clone: its
# volumes are not this clone's to back up or remove, even though the names match.
_foreign(){ # _foreign <project> <kit> <kit, physical path> -> 0 when another directory started it
  printf '%s\n' "$CTRS" | awk -F'|' -v p="$1" -v a="$2" -v b="$3" '$1==p && $2!=a && $2!=b {f=1} END{exit f?0:1}'
}
NODE_DEFAULT="${NODE_NAME_CFG:-dendra-node}"; MINER_DEFAULT=dendra-miner; FOREIGN=""
if [ -n "$(node_kit_containers "$NODE_DEFAULT")" ]; then FOREIGN="$NODE_DEFAULT"; NODE_DEFAULT=""; fi
if _foreign "$MINER_DEFAULT" "$MINER_KIT" "$REPO_P/deploy/testnet-miner"; then FOREIGN="${FOREIGN:+$FOREIGN }$MINER_DEFAULT"; MINER_DEFAULT=""; fi
# One identity per card: the project of every slot k the miner kit's machine files name, read through the kit's
# slot library, with or without a container: a slot whose containers are gone still has its miner-keys
# volume, and without this union its staked key would be neither backed up nor listed. A slot whose project
# was started from another directory is another clone's, like any project. Slots that cannot be read stop
# the run: a key that may be missed is not "nothing to back up".
SLOT_NAMES=""
if [ -e "$MINER_KIT/gpu" ] || [ -r "$MINER_KIT/slots.sh" ]; then
  { [ -r "$MINER_KIT/slots.sh" ] && . "$MINER_KIT/slots.sh" && declare -F slot_ids >/dev/null 2>&1; } \
    || unmeasurable "the slot library of the miner kit ($MINER_KIT/slots.sh) cannot be loaded: a card's identity and its staked key could be missed. Nothing was changed."
  _sids="$(slot_ids --all)" \
    || unmeasurable "the slots of the miner kit ($MINER_KIT/gpu) cannot be read: a card's identity and its staked key could be missed. Nothing was changed."
  for _k in $_sids; do
    [ "$_k" = 0 ] && continue
    _sp="$(slot_project "$_k")"
    if _foreign "$_sp" "$MINER_KIT" "$REPO_P/deploy/testnet-miner"; then FOREIGN="${FOREIGN:+$FOREIGN }$_sp"; MINER_PROJ="$(printf '%s\n' "$MINER_PROJ" | grep -vxF -- "$_sp")"; continue; fi
    SLOT_NAMES="${SLOT_NAMES:+$SLOT_NAMES }$_sp"
  done
fi
NODE_NAMES="$(printf '%s\n%s\n' "$NODE_PROJ" "$NODE_DEFAULT" | grep -v '^$' | sort -u)"
# shellcheck disable=SC2086  # a list of names, one per word
MINER_NAMES="$(printf '%s\n%s\n%s\n' "$MINER_PROJ" "$MINER_DEFAULT" "$(printf '%s\n' $SLOT_NAMES)" | grep -v '^$' | sort -u)"
# The order of the miner projects' removal: the slots k first, the highest first, then any other project of the
# kit, then slot 0 last, alone with --rmi all, since the slots run the images slot 0 runs.
# shellcheck disable=SC2086  # a list of names, one per word
MINER_DOWN="$(printf '%s\n' $MINER_PROJ | awk '/^dendra-miner-g[0-9]+$/ { k = substr($0, 15); print "1 " k " " $0; next }
  $0 == "dendra-miner" { print "3 0 " $0; next } NF { print "2 0 " $0 }' | sort -k1,1n -k2,2nr | awk '{ print $3 }')"
KEYS_VOL=""; MODEL_VOLS=""; NODE_VOLS=""
for p in $MINER_NAMES; do
  has_vol "${p}_miner-keys" && KEYS_VOL="${KEYS_VOL:+$KEYS_VOL }${p}_miner-keys"
  for v in ollama-models ollama-judge-models; do has_vol "${p}_$v" && MODEL_VOLS="${MODEL_VOLS:+$MODEL_VOLS }${p}_$v"; done
done
for p in $NODE_NAMES; do has_vol "${p}_node-data" && NODE_VOLS="${NODE_VOLS:+$NODE_VOLS }${p}_node-data"; done
NET=absent
if [ "$DOCKER" = up ] && docker network inspect dendra-chain >/dev/null 2>&1; then NET=present; fi
# The Go miner of the mainnet (deploy/mainnet-miner) is another project: said here, removed only with --network
# mainnet. While it is on this host, the application of this clone stays.
MAINNET_HERE=0
if has_vol dendra-mainnet-miner-keys || printf '%s\n' "$CTRS" | awk -F'|' -v a="$REPO/deploy/mainnet-miner" -v b="$REPO_P/deploy/mainnet-miner" '$2 == a || $2 == b { f = 1 } END { exit f ? 0 : 1 }'; then
  MAINNET_HERE=1
fi
# The network of the shared CPU judge (deploy/join.sh --gpus --judge): it belongs to no project, so no `down`
# removes it -- this file does, once every miner project is down.
NET_RIG=absent
if [ "$DOCKER" = up ] && docker network inspect dendra-rig >/dev/null 2>&1; then NET_RIG=present; fi

# One reading per running node container. VP_POS: validators found; VP_UNREAD: running nodes whose power
# was not read; VP_ZERO: the projects whose node was measured at 0 -- the only ones whose chain data goes.
VP_POS=""; VP_UNREAD=""; VP_ZERO=""; VP_TEXT=""
while IFS='|' read -r _np _nc; do
  [ -n "$_nc" ] || continue
  _st="$(docker exec "$_nc" dendrad status 2>&1)"
  _v="$(printf '%s' "$_st" | _vp_parse | tail -1)"
  case "$_v" in
    ''|*[!0-9]*) _v="?"; VP_UNREAD="${VP_UNREAD:+$VP_UNREAD }$_nc" ;;
    0) VP_ZERO="${VP_ZERO:+$VP_ZERO }$_np" ;;
    *) VP_POS="${VP_POS:+$VP_POS, }$_nc (voting power $_v)" ;;
  esac
  VP_TEXT="${VP_TEXT:+$VP_TEXT, }$_nc: voting power $_v"
done <<EOF
$NODE_RUNNING
EOF
_measured_zero(){ case " $VP_ZERO " in *" $1 "*) return 0;; esac; return 1; }

# Crontab, three states: a table (possibly empty), no table ("no crontab for <user>" is a reading), or
# unread. An unread table is never written back: `crontab <file>` replaces the whole table.
kit_cron_lines(){
  awk -v mode="$1" -v root="$REPO" -v physical="$REPO_P" -v keep_node="$KEEP_NODE" '
    function kit_job(cmd, path,   sh, arg) {
      sh = "bash " path "/deploy/"
      arg = cmd
      sub(/^DENDRA_NODE=[^ ]+ /, "", arg)
      if (arg == sh "validator_health.sh --cron " path "/deploy/testnet-node/validator-health.ALERT\047" ||
          arg == sh "validator_health.sh --cron " path "/deploy/node-kit/validator-health.ALERT\047")
        return keep_node != 1
      return cmd == sh "testnet-miner/miner_health.sh --cron " path "/deploy/testnet-miner/miner-health.ALERT\047" ||
             cmd == sh "testnet-miner/kit_update.sh --cron\047" ||
             cmd == sh "testnet-miner/node_upgrade_watch.sh --cron\047" ||
             index(cmd, sh "testnet-miner/publish-capacity.sh\047 >> ") == 1
    }
    {
      cmd = $0
      owned = $0 !~ /^[[:space:]]*#/ &&
              sub(/^[[:space:]]*([^[:space:]]+[[:space:]]+){5}bash -lc \047/, "", cmd) &&
              (kit_job(cmd, root) || kit_job(cmd, physical))
      if ((mode == "owned" && owned) || (mode == "keep" && !owned)) print $0
    }'
}
CRON=absent; CRON_ALL=""; CRON_MINE=""
if command -v crontab >/dev/null 2>&1; then
  _ce="$(mktemp)"
  if CRON_ALL="$(crontab -l 2>"$_ce")"; then CRON="read"
  elif grep -qi 'no crontab' "$_ce" 2>/dev/null; then CRON="read"; CRON_ALL=""
  else CRON=unread; fi
  rm -f "$_ce"
  [ "$CRON" = read ] && CRON_MINE="$(printf '%s\n' "$CRON_ALL" | kit_cron_lines owned)"
fi

# The miner self-test's files, next to the miner kit (deploy/testnet-miner/miner_health.sh --cron, and the
# exit marker exit-miner.sh writes): state of this machine, removed with the crontab line that writes them.
# Arrays, not words: a clone under a path with a space ("My Projects") would otherwise be split, and `rm`
# would remove the pieces -- a file of the user's that merely shares the first word.
HEALTH_FILES=()
for _hf in miner-health.ALERT miner-health.last.json miner-health.EXITED; do
  [ -e "$MINER_KIT/$_hf" ] && HEALTH_FILES+=("$MINER_KIT/$_hf")
done
# ... and each slot k's, in its own directory (gpu/<k>/): the hourly run writes one result per identity.
for _hf in "$MINER_KIT"/gpu/*/miner-health.last.json "$MINER_KIT"/gpu/*/miner-health.EXITED; do
  [ -e "$_hf" ] && HEALTH_FILES+=("$_hf")
done
# The slots' machine files: kept, as the keys are -- they bind each kept key to its card.
GPU_DIR=""; [ -d "$MINER_KIT/gpu" ] && GPU_DIR="$MINER_KIT/gpu"

# The keyring's passphrase: the directory the miner kit's .env names (DENDRA_SECRETS_DIR), else the kit's
# default. An empty line in that .env is the choice of unencrypted keys (deploy/join.sh --plain-keys): then
# only the default place is looked at. A relative value is the kit's own ./secrets, which holds nothing.
SECRETS_DIR="$(sed -n 's/^DENDRA_SECRETS_DIR=//p' "$MINER_KIT/.env" 2>/dev/null | head -1 | tr -d '\r')"
case "$SECRETS_DIR" in /*) : ;; *) SECRETS_DIR="$CONFIG_DIR/miner-secrets" ;; esac
SECRETS_PRESENT=0
[ -e "$SECRETS_DIR/keyring-passphrase" ] && SECRETS_PRESENT=1
# deploy/join.sh --gpus writes one passphrase file per machine into every slot. A slot whose env names
# another directory holding a passphrase (edited by hand) still has a keyring that opens only with it: that
# file is backed up too, and --delete-keys is refused rather than guess which one goes with which key.
# One directory per line (a path may hold a space).
SECRETS_OTHERS=""
for _se in "$MINER_KIT"/gpu/*/.env; do
  [ -f "$_se" ] || continue
  _sd="$(sed -n 's/^DENDRA_SECRETS_DIR=//p' "$_se" 2>/dev/null | head -1 | tr -d '\r')"
  case "$_sd" in /*) : ;; *) continue ;; esac
  [ "$_sd" != "$SECRETS_DIR" ] && [ -e "$_sd/keyring-passphrase" ] || continue
  printf '%s\n' "$SECRETS_OTHERS" | grep -xF -- "$_sd" >/dev/null || SECRETS_OTHERS="${SECRETS_OTHERS:+$SECRETS_OTHERS
}$_sd"
done
# Is that directory one of its own? The same check join.sh and encrypt-keys.sh source. Only --delete-keys
# depends on it (the backup takes the passphrase file alone, whatever the directory): a removal under $HOME,
# or in a directory that holds other files, is refused. A check that cannot be loaded decides nothing.
SECRETS_WHY=""
if [ "$SECRETS_PRESENT" = 1 ]; then
  if [ -r "$SECRETS_CHECK" ] && . "$SECRETS_CHECK" && declare -F dendra_secrets_dir_check >/dev/null 2>&1; then
    if SECRETS_WHY="$(dendra_secrets_dir_check "$SECRETS_DIR" "$REPO")"; then SECRETS_WHY=""
    else SECRETS_WHY="${SECRETS_WHY:-refused by the directory check}"; fi
  else
    SECRETS_WHY="?"
  fi
fi

# The registration on the chain, one identity per line, read through the miner kit's own exit tool: it reads the
# identity in the key volume and the record on the chain the way it would leave with it (one-off containers of
# the miner's image: nothing starts, nothing is sent). Read only when this clone holds a miner key volume:
# without one, no identity of this host can be registered. Three states, never two: a line that is not a
# reading, a missing line, a missing tool or an exit code other than 0 makes the registration unknown, never
# "not registered".
# _reg_field <name> <line> -> the value of name= in one `registration ...` line; `why` is the rest of the line.
_reg_field(){
  printf '%s\n' "$2" | awk -v k="$1" '{
    if (k == "why") { i = index($0, " why="); if (i) print substr($0, i + 5); exit }
    for (i = 2; i <= NF; i++) { n = $i; sub(/=.*/, "", n); if (n == "why") exit
      if (n == k) { v = $i; sub(/^[^=]*=/, "", v); print v; exit } } }'
}
# _reg_vol <slot> -> the miner-keys volume of that slot's project (slots.sh names a slot's project; slot 0 is the
# kit's fixed name when the library is not loaded). Empty when it cannot be named.
_reg_vol(){
  if declare -F slot_project >/dev/null 2>&1; then
    local p; p="$(slot_project "$1" 2>/dev/null)" && [ -n "$p" ] && printf '%s_miner-keys\n' "$p"
  elif [ "$1" = 0 ]; then printf 'dendra-miner_miner-keys\n'; fi
  return 0
}
# One reading per key volume, and only for them. The lines are matched to the volumes this clone holds (KEYS_VOL):
#   - a line whose slot's volume is not among them reads an identity this clone does not hold (a project
#     started from another directory, i.e. another clone whose volumes this script leaves alone, or a slot
#     with no key volume) and decides nothing here: it is set aside and reported;
#   - a line whose slot cannot be named is unknown, never set aside;
#   - a key volume of this clone that no line reads (a project of this kit that no slot names any more) is
#     unknown: "read for every identity" is printed only when every key volume has its line.
REG_READ=none; REG_LINES=""; REG_ALL=""; REG_WHY=""; REG_ASIDE=""; HAS_REG=0; HAS_UNREAD=0
if [ -n "$KEYS_VOL" ]; then
  REG_READ=unread
  if [ ! -r "$MINER_KIT/exit-miner.sh" ]; then
    REG_WHY="$MINER_KIT/exit-miner.sh is missing: the registration is read through it"
  else
    _ro="$(bash "$MINER_KIT/exit-miner.sh" --status 2>&1)"; _rrc=$?
    _all="$(printf '%s\n' "$_ro" | grep '^registration slot=')"; REG_ALL="$_all"
    if [ -z "$_all" ]; then
      REG_WHY="exit-miner.sh --status printed no registration (exit $_rrc): $(printf '%s\n' "$_ro" | grep . | tail -1)"
    else
      REG_READ="read"; _aside_unread=0
      while IFS= read -r _l; do
        [ -n "$_l" ] || continue
        _v="$(_reg_vol "$(_reg_field slot "$_l")")"
        if [ -z "$_v" ]; then
          HAS_UNREAD=1; REG_WHY="${REG_WHY:+$REG_WHY; }slot $(_reg_field slot "$_l"): its key volume cannot be named"
          continue
        fi
        case " $KEYS_VOL " in
          *" $_v "*) REG_LINES="${REG_LINES:+$REG_LINES
}$_l" ;;
          # Said when it would have decided something here (registered, or unread); an absent one says nothing.
          *) case "$(_reg_field state "$_l")" in
               absent) : ;;
               registered) REG_ASIDE="${REG_ASIDE:+$REG_ASIDE, }slot $(_reg_field slot "$_l") ($_v, registered)" ;;
               *) _aside_unread=1; REG_ASIDE="${REG_ASIDE:+$REG_ASIDE, }slot $(_reg_field slot "$_l") ($_v, unread)" ;;
             esac
             continue ;;
        esac
        case "$(_reg_field state "$_l")" in
          registered) HAS_REG=1 ;;
          absent) : ;;
          *) HAS_UNREAD=1 ;;
        esac
      done <<EOF
$_all
EOF
      for _v in $KEYS_VOL; do
        _seen=0
        while IFS= read -r _l; do
          [ -n "$_l" ] && [ "$(_reg_vol "$(_reg_field slot "$_l")")" = "$_v" ] && _seen=1
        done <<EOF
$REG_LINES
EOF
        [ "$_seen" = 1 ] || { HAS_UNREAD=1; REG_WHY="${REG_WHY:+$REG_WHY; }$_v: no registration was read for it (no slot of this kit names its project)"; }
      done
      # A tool that exits on an error has not read every identity -- unless what it could not read is one of the
      # identities set aside above, whose own line says so.
      if [ "$_rrc" != 0 ] && [ "$HAS_UNREAD" = 0 ] && { [ "$_rrc" != 3 ] || [ "$_aside_unread" = 0 ]; }; then
        HAS_UNREAD=1; REG_WHY="exit-miner.sh --status exited $_rrc: $(printf '%s\n' "$_ro" | grep . | tail -1)"
      fi
    fi
  fi
  [ "$REG_READ" = unread ] && HAS_UNREAD=1
fi
# _reg_list <state> -> "<id> (slot k, stake X udndr)" for each identity read in that state, one per line.
_reg_list(){
  local l
  while IFS= read -r l; do
    [ -n "$l" ] || continue
    if [ "$1" = unread ]; then
      case "$(_reg_field state "$l")" in registered|absent) continue ;; esac
      printf '%s (slot %s): %s\n' "$(_reg_field id "$l")" "$(_reg_field slot "$l")" "$(_reg_field why "$l")"
    else
      [ "$(_reg_field state "$l")" = "$1" ] || continue
      printf '%s (slot %s, stake %s udndr)\n' "$(_reg_field id "$l")" "$(_reg_field slot "$l")" "$(_reg_field stake "$l")"
    fi
  done <<EOF
$REG_LINES
EOF
}
# _leave_cmd -> the exit command for the registered identities (with --slot on a machine of several: counted on
# every line the tool printed, the ones set aside included -- exit-miner.sh refuses --yes without --slot there).
_leave_cmd(){
  local l s n=0
  n="$(printf '%s\n' "$REG_ALL" | grep -c '^registration ')"
  while IFS= read -r l; do
    [ -n "$l" ] && [ "$(_reg_field state "$l")" = registered ] || continue
    s="$(_reg_field slot "$l")"
    if [ "$n" -ge 2 ]; then printf 'bash %s --slot %s --yes --wait\n' "$(printf '%q' "$MINER_KIT/exit-miner.sh")" "$s"
    else printf 'bash %s --yes --wait\n' "$(printf '%q' "$MINER_KIT/exit-miner.sh")"; fi
  done <<EOF
$REG_LINES
EOF
}

# ---------------------------------------------------------------- 2. decide, and the refusals
NODE_PRESENT=0; [ -n "$NODE_PROJ$NODE_VOLS" ] && NODE_PRESENT=1
# node-data goes only for a project whose node was measured at 0; every other one is kept.
DROP_VOLS=""; KEEP_VOLS=""
if [ "$NODE_PRESENT" = 1 ] && [ "$KEEP_NODE" = 0 ]; then
  if [ -n "$VP_POS" ]; then
    refuse "a node of this clone is a validator: $VP_POS. Uninstalling would stop it, and a stopped validator"
    say "         is jailed and slashed. Unbond first (the stake returns after the unbonding period), wait until"
    say "         the voting power reads 0, then run this again. To remove only the miner side: --keep-node."
    exit 2
  fi
  if [ -n "$VP_UNREAD" ]; then
    refuse "the node(s) $VP_UNREAD run and their voting power cannot be read (dendrad status, or no python3/jq to parse it)."
    say "         Stopping a bonded validator jails it and slashes its stake, and an unread voting power is not a"
    say "         zero. Read it yourself: docker exec <container> dendrad status   (validator_info.voting_power)."
    say "         To remove only the miner side: --keep-node."
    exit 3
  fi
  for v in $NODE_VOLS; do
    if _measured_zero "${v%_node-data}"; then DROP_VOLS="${DROP_VOLS:+$DROP_VOLS }$v"
    else KEEP_VOLS="${KEEP_VOLS:+$KEEP_VOLS }$v"; fi
  done
fi
DROP_NODE_DATA=0; [ -n "$DROP_VOLS" ] && DROP_NODE_DATA=1
if [ "$DELETE_KEYS" = 1 ] && [ -z "$KEYS_VOL" ]; then
  refuse "--delete-keys, but no miner-keys volume exists here: there is nothing to back up, so nothing to delete."
  exit 2
fi
if [ "$DELETE_KEYS" = 1 ] && [ "$SECRETS_WHY" = "?" ]; then
  unmeasurable "--delete-keys, and the check of the passphrase directory ($SECRETS_CHECK) cannot be loaded: whether $SECRETS_DIR is a directory of its own is not known. Nothing was changed."
fi
if [ "$DELETE_KEYS" = 1 ] && [ -n "$SECRETS_OTHERS" ]; then
  refuse "--delete-keys, and the slots of this machine name more than one passphrase directory ($SECRETS_DIR, and:"
  printf '%s\n' "$SECRETS_OTHERS" | sed 's/^/           /' >&2
  say "         ). Which file opens which key is not this file's to guess: align DENDRA_SECRETS_DIR in every env of"
  say "         $MINER_KIT (gpu/<k>/.env included), or remove the files yourself. Nothing was changed."
  exit 2
fi
if [ "$DELETE_KEYS" = 1 ] && [ -n "$SECRETS_WHY" ]; then
  refuse "--delete-keys, and the keyring passphrase lives in $SECRETS_DIR, which cannot be treated as its own"
  say "         directory: $SECRETS_WHY. Nothing was changed. Move keyring-passphrase into a directory of its own,"
  say "         name it as DENDRA_SECRETS_DIR in $MINER_KIT/.env, and run this again -- or remove the file yourself."
  exit 2
fi
# --delete-keys on a registered identity: its stake would then come back only from the archive, through a kit
# installed again on it. Refused whatever else is asked -- --keep-registration included -- and on an unknown.
if [ "$DELETE_KEYS" = 1 ] && [ "$HAS_REG" = 1 ]; then
  refuse "--delete-keys, and a miner identity of this host is still registered on the chain:"
  _reg_list registered | sed 's/^/           /' >&2
  say "         Its keys are what takes it off the network and gives its stake back. Leave first, then run this again:"
  _leave_cmd | sed 's/^/           /'
  say "         Nothing was changed."
  exit 2
fi
if [ "$DELETE_KEYS" = 1 ] && [ "$HAS_UNREAD" = 1 ]; then
  unmeasurable "--delete-keys, and whether every miner identity of this host is registered could not be read ($(_reg_list unread | tr '\n' ' ')${REG_WHY}): keys that may still hold a stake are not deleted on an unknown. Nothing was changed."
fi

# ---------------------------------------------------------------- 3. the plan
say "  docker       : $DOCKER"
say "  miner        : $( [ -n "$MINER_PROJ" ] && printf '%s' "$MINER_PROJ" | tr '\n' ' ' || printf 'no container from this clone' )"
[ -n "$SLOT_NAMES" ] && say "  card slots   : $SLOT_NAMES (one identity per card, from $MINER_KIT/gpu)"
say "  node         : ${NODE_PROJ:-no container from this clone}${VP_TEXT:+ (running: $VP_TEXT)}"
say "  volumes      : keys ${KEYS_VOL:-none} | models ${MODEL_VOLS:-none} | node ${NODE_VOLS:-none}"
say "  passphrase   : $( [ "$SECRETS_PRESENT" = 1 ] && printf '%s' "$(printf '%q' "$SECRETS_DIR/keyring-passphrase") (the keyring passphrase)" || printf 'none' )"
[ -n "$SECRETS_OTHERS" ] && say "                 and, named by a slot's env: $(printf '%s\n' "$SECRETS_OTHERS" | tr '\n' ' ')"
say "  network      : dendra-chain $NET | dendra-rig $NET_RIG"
say "  crontab      : $CRON$( [ "$CRON" = read ] && printf ', %s line(s) of this clone' "$(printf '%s\n' "$CRON_MINE" | grep -c .)" )"
say "  application  : $( [ "${#APP_FILES[@]}" -gt 0 ] && _list "${APP_FILES[@]}" || printf none)"
[ -n "$FOREIGN" ] && say "  other clone  : $FOREIGN was started from another directory: its containers and volumes are left alone"
if [ "$MAINNET_HERE" = 1 ]; then
  say "  mainnet miner: on this host too, not part of this run: bash $(printf '%q' "$REPO/deploy/uninstall.sh") --network mainnet"
  [ "${#APP_FILES[@]}" -gt 0 ] && say "  application  : kept while the mainnet miner is on this host"
  APP_FILES=()
fi
case "$REG_READ" in
  none) say "  registration : no miner key volume from this clone, so no identity of this host to read" ;;
  *)
    if [ "$HAS_REG" = 1 ]; then
      say "  registration : still registered on the chain -- uninstalling does not take a miner off the network:"
      _reg_list registered | sed 's/^/                 /'
    fi
    if [ "$HAS_UNREAD" = 1 ]; then
      say "  registration : unknown -- it could not be read, and that is never 'not registered':"
      { _reg_list unread; [ -n "$REG_WHY" ] && printf '%s\n' "$REG_WHY"; } | sed 's/^/                 /'
    fi
    [ "$HAS_REG$HAS_UNREAD" = 00 ] && say "  registration : not registered on the chain (read for each miner key volume of this clone: $KEYS_VOL)"
    [ -n "$REG_ASIDE" ] && say "  registration : set aside, its key volume is not this clone's to remove: $REG_ASIDE" ;;
esac

PLAN=""
add(){ PLAN="${PLAN}  - $1
"; }
# The registration comes first in the plan, because it is the one step this script does not take.
if [ "$HAS_REG" = 1 ] && [ "$KEEP_REG" = 0 ]; then
  add "First, leave the network with the miner kit's exit tool -- it gives the stake back; --yes is refused here while an identity is registered: $(_leave_cmd | tr '\n' ';' | sed 's/;$//; s/;/ ; /g')"
elif [ "$HAS_UNREAD" = 1 ] && [ "$KEEP_REG" = 0 ]; then
  add "First, read the registration again once the node and the miner image answer (bash $(printf '%q' "$MINER_KIT/exit-miner.sh") --status) -- --yes is refused while it is unknown"
fi
if [ "$KEEP_REG" = 1 ] && [ "$HAS_REG$HAS_UNREAD" != 00 ]; then
  add "Keep the registration (--keep-registration): the identity stays on the chain with its stake, and its keys are kept -- it leaves later from a kit installed again on them (exit-miner.sh --yes)"
fi
BACKUP_NEEDED=0
[ -n "$KEYS_VOL" ] && BACKUP_NEEDED=1
[ "$DROP_NODE_DATA" = 1 ] && BACKUP_NEEDED=1
_sx=""; [ "$SECRETS_PRESENT" = 1 ] && [ -n "$KEYS_VOL" ] && _sx="; the keyring passphrase, inside its volume's archive"
[ -n "$SECRETS_OTHERS" ] && [ -n "$KEYS_VOL" ] && _sx="$_sx; the passphrase file(s) a slot names, each inside its slot's archive"
[ "$BACKUP_NEEDED" = 1 ] && add "back up the keys (${KEYS_VOL:+miner: $KEYS_VOL}${KEYS_VOL:+${DROP_VOLS:+; }}${DROP_VOLS:+node: config/ and keyrings of $DROP_VOLS}$_sx), encrypted with a passphrase asked once, never unencrypted, into the folder dendra-backup-<UTC> of your home, mode 0600, and open each archive again"
for p in $MINER_DOWN; do
  if [ "$p" = dendra-miner ]; then add "docker compose -p $p down --rmi all   (containers and their images; volumes are not removed by it)"
  else add "docker compose -p $p down   (containers only: its images are the ones slot 0 runs; volumes are not removed by it)"; fi
done
[ "$NET_RIG" = present ] && add "docker network rm dendra-rig   (the shared judge's network, once every miner project is down)"
if [ "$KEEP_NODE" = 0 ]; then
  for p in $NODE_PROJ; do add "docker compose -p $p down --rmi all"; done
  [ -z "$NODE_PROJ" ] || add "docker image rm dendra.invalid/node:latest   (the node image tag of this kit, when no container uses it)"
fi
[ -n "$MODEL_VOLS" ] && add "docker volume rm $MODEL_VOLS   (model weights: downloaded again on a next install)"
if [ "$KEEP_NODE" = 0 ]; then
  [ -n "$DROP_VOLS" ] && add "docker volume rm $DROP_VOLS   (chain data of a node measured with voting power 0; its keys are in the backup)"
  [ -n "$KEEP_VOLS" ] && add "Keep $KEEP_VOLS: no running node of that project was read (a stopped node's voting power cannot be), so its data is not removed"
fi
[ "$KEEP_NODE" = 1 ] && [ "$NODE_PRESENT" = 1 ] && add "Keep the node kit as it is (--keep-node): ${NODE_PROJ:-no container}, ${NODE_VOLS:-no volume}, and its crontab line"
[ "$DELETE_KEYS" = 1 ] && add "docker volume rm $KEYS_VOL   (--delete-keys: only after the backup above is verified)"
[ "$DELETE_KEYS" = 1 ] && [ "$SECRETS_PRESENT" = 1 ] && add "remove the keyring passphrase $(printf '%q' "$SECRETS_DIR/keyring-passphrase"), then its directory if nothing else is in it   (--delete-keys: with the volume, after the backup above is verified)"
[ "$DELETE_KEYS" = 1 ] && [ -n "$GPU_DIR" ] && add "remove the slots' machine files $(printf '%q' "$GPU_DIR")   (--delete-keys: with the keys they bind to the cards, after the backup above is verified)"
[ "$CRON" = read ] && [ -n "$CRON_MINE" ] && add "remove $(printf '%s\n' "$CRON_MINE" | grep -c .) crontab line(s) that run a file of this clone; every other line is kept as it is"
[ "$CRON" = unread ] && add "crontab not read: it is left untouched -- check it yourself for lines naming $REPO/ (crontab -l)"
[ "${#HEALTH_FILES[@]}" -gt 0 ] && add "remove the miner self-test's files: $(_list "${HEALTH_FILES[@]}")"
if grep -qF "$REPO/deploy/testnet-app/dendra_app.py" "$HOME/.local/bin/dendra-testnet" 2>/dev/null; then
  APP_FILES+=("$HOME/.local/bin/dendra-testnet" "$HOME/.local/share/applications/dendra-testnet.desktop" "$HOME/.local/share/icons/hicolor/scalable/apps/dendra-testnet.svg")
fi
[ "${#APP_FILES[@]}" -gt 0 ] && add "remove the application files: $(_list "${APP_FILES[@]}")"

say ""
say "== [uninstall] plan =="
if [ -z "$PLAN" ]; then
  if [ "$MAINNET_HERE" = 1 ]; then say "  nothing of the testnet kit on this host (from this clone). Nothing to do here: see the mainnet miner above."
  else say "  nothing of the Dendra kit on this host (from this clone). Nothing to do."; fi
  [ "$CRON" = unread ] && { say "  (the crontab could not be read: see above)"; exit 3; }
  exit 0
fi
printf '%s' "$PLAN"
say ""
say "  Kept, always -- remove them yourself if you mean to:"
[ "$DELETE_KEYS" = 1 ] || say "    miner keys : docker volume rm ${KEYS_VOL:-dendra-miner_miner-keys}   (only once the backup is copied somewhere safe)"
[ "$DELETE_KEYS" = 1 ] || [ "$SECRETS_PRESENT" = 0 ] || say "    passphrase : rm -- $(printf '%q' "$SECRETS_DIR/keyring-passphrase")   (the keyring does not open without it: only with the volume, after its backup)"
[ "$DELETE_KEYS" = 1 ] || [ -z "$GPU_DIR" ] || say "    card slots : rm -r -- $(printf '%q' "$GPU_DIR")   (it says which kept key is which card's identity: only with the keys)"
if [ -n "$KEYS_VOL" ] || [ "$SECRETS_PRESENT" = 1 ]; then
  say "  [!] The miner-keys volume and the passphrase file together make up this miner's account: losing the volume, or the"
  say "    passphrase while the keyring is encrypted, loses the account and its rewards -- unless its 24-word recovery"
  say "    phrase was written down. The backup holds both, encrypted with the passphrase you give it: without that passphrase it opens for nobody."
fi
say "    this clone : rm -rf -- $(printf '%q' "$REPO")"
say "    Docker, the NVIDIA toolkit, the apt repositories and the docker group were installed for the whole"
say "    system and may serve other things: sudo apt-get remove docker-ce docker-ce-cli containerd.io"
say "    docker-buildx-plugin docker-compose-plugin nvidia-container-toolkit ; sudo rm /etc/apt/sources.list.d/docker.list"
say "    /etc/apt/sources.list.d/nvidia-container-toolkit.list ; sudo gpasswd -d $(id -un 2>/dev/null || echo "\$USER") docker"
say "  [!] Once its containers are gone, the miner-keys volume is referenced by nothing: a routine"
say "    'docker volume prune' would delete it without asking. Keep the backup."

if [ "$YES" != 1 ]; then
  say ""
  say "  Nothing was done. Re-run with --yes to apply the plan above."
  exit 2
fi
# A registered identity, or one not read: nothing is applied. Uninstalling would leave it on the chain with its
# stake, drawn onto juries it no longer answers while a judge declaration it holds is not yet excluded, and unknown is not "not registered".
if [ "$HAS_REG" = 1 ] && [ "$KEEP_REG" = 0 ]; then
  refuse "a miner identity of this host is still registered on the chain: uninstalling does not take it off the network."
  _reg_list registered | sed 's/^/           /' >&2
  say "         Leave first -- the exit tool drains the miner, waits until the chain accepts, and gives the stake back:"
  _leave_cmd | sed 's/^/           /'
  say "         then run this again. To remove the kit anyway and keep the keys: --yes --keep-registration. Nothing was done."
  exit 2
fi
if [ "$HAS_UNREAD" = 1 ] && [ "$KEEP_REG" = 0 ]; then
  unmeasurable "whether every miner identity of this host is registered could not be read ($(_reg_list unread | tr '\n' ' ')${REG_WHY}). An unknown is not 'not registered': read it again once the node and the miner image answer (bash $MINER_KIT/exit-miner.sh --status), or remove the kit anyway and keep the keys: --yes --keep-registration. Nothing was done."
fi

# ---------------------------------------------------------------- 4. apply
# 4.1 The backup, verified, before anything is removed. Written in the home of this account and never in
# the clone: deploy/ is published as a whole, and a key archive must never sit in a published tree.
# Always encrypted. Each miner key volume goes into one archive of the miner kit's backup-keys.sh: the
# volume and the keyring passphrase file of its slot together, encrypted with a passphrase the operator types
# (or gives on --passphrase-fd), read back and opened before it is reported, and restored by the same tool.
# The node keys go into an archive encrypted the same way. A plaintext copy of the keys next to the
# passphrase that opens them would hand the key to anyone who reads the disk: without a passphrase to
# encrypt with, nothing is removed.
BACKUP=""; SECRETS_IN_BACKUP=0
KEYTOOL="$REPO/deploy/shared/backup-keys.sh"
# The image that reads the keys is the kit's own. It runs with the miner-keys volume mounted, and the
# archive it writes is all that stands before --delete-keys, so it is taken from the containers of this
# clone's kits only, never from another project on the host, and nothing is pulled.
_tar_image(){ # an image already present here that carries tar: never a pull during an uninstall
  local i ref
  for i in $({ printf '%s\n' "$NODE_CTRS"; printf '%s\n' "$CTRS" |
               awk -F'|' -v m1="$MINER_KIT" -v m2="$REPO_P/deploy/testnet-miner" '$2==m1 || $2==m2'; } | cut -d'|' -f5); do
    ref="$(docker inspect --format '{{.Image}}' "$i" 2>/dev/null)" || continue
    [[ "$ref" =~ ^sha256:[0-9a-f]{64}$ ]] || continue
    printf '%s\n' "$ref"
  done | sort -u | while read -r i; do [ -n "$i" ] && docker image inspect "$i" >/dev/null 2>&1 && { echo "$i"; break; }; done
}
# _slot_secrets <keys volume> -> the keyring passphrase directory of that volume's slot: the absolute
# DENDRA_SECRETS_DIR of gpu/<k>/.env for a slot k, else the miner kit's own (SECRETS_DIR, read above by the
# same rule: an empty or relative value names no directory of its own).
_slot_secrets(){
  local p="${1%_miner-keys}" d=""
  case "$p" in
    dendra-miner-g[0-9]*) d="$(sed -n 's/^DENDRA_SECRETS_DIR=//p' "$MINER_KIT/gpu/${p#dendra-miner-g}/.env" 2>/dev/null | head -1 | tr -d '[:cntrl:]')" ;;
  esac
  case "$d" in /*) printf '%s\n' "$d" ;; *) printf '%s\n' "$SECRETS_DIR" ;; esac
}
if [ "$BACKUP_NEEDED" = 1 ]; then
  step "backing up the keys, encrypted"
  TARIMG="$(_tar_image)"
  if [ -z "$TARIMG" ]; then
    # Then the images the kit's compose files name -- still the kit's, never a stranger's.
    for i in dendra/miner:latest dendra.invalid/node:latest ollama/ollama:latest; do
      docker image inspect "$i" >/dev/null 2>&1 && { TARIMG="$i"; break; }
    done
  fi
  [ -n "$TARIMG" ] || fail "no image of this clone's kit is present on this host, and this file pulls nothing and borrows no other project's image: the keys cannot be backed up, so nothing was removed. Start the kit once (cd $(printf '%q' "$MINER_KIT") && docker compose up -d), then run this again."
  [ -r "$KEYTOOL" ] || fail "$KEYTOOL is missing: the keys are backed up only through it, encrypted, and never unencrypted. Nothing was removed."
  # The passphrase floor and the key derivation rounds are the ones backup-keys.sh applies (BK_MIN_PASSPHRASE,
  # BK_KDF_ITER), read from it: the node keys' archive is held to the same.
  BK_MIN="$(awk -F= '$1 == "BK_MIN_PASSPHRASE" { print $2; exit }' "$KEYTOOL")"
  BK_ITER="$(awk -F= '$1 == "BK_KDF_ITER" { print $2; exit }' "$KEYTOOL")"
  case "$BK_MIN" in ""|*[!0-9]*) fail "BK_MIN_PASSPHRASE cannot be read from $KEYTOOL. Nothing was removed." ;; esac
  case "$BK_ITER" in ""|*[!0-9]*) fail "BK_KDF_ITER cannot be read from $KEYTOOL. Nothing was removed." ;; esac
  for _t in python3 openssl; do
    command -v "$_t" >/dev/null 2>&1 || unmeasurable "$_t is not on this machine, and the keys are backed up only encrypted (backup-keys.sh needs python3 and openssl). Nothing was removed."
  done
  _pp_get; _prc=$?
  case "$_prc" in
    0) : ;;
    2) refuse "the keys are backed up only encrypted, and there is no terminal here to ask the archive passphrase on: run this from a terminal, or give --passphrase-fd <n>. An unencrypted copy of the keys is never written. Nothing was removed."; exit 2 ;;
    3) refuse "the two passphrases differ. Nothing was removed."; exit 2 ;;
    4) refuse "the archive passphrase needs at least $BK_MIN characters (BK_MIN_PASSPHRASE of backup-keys.sh): whoever holds a copy of the archive can try passphrases offline. Nothing was removed."; exit 2 ;;
    *) refuse "no archive passphrase was given, and an unencrypted copy of the keys is never written. Nothing was removed."; exit 2 ;;
  esac
  BACKUP="$HOME/dendra-backup-$(date -u +%Y%m%dT%H%M%SZ)"
  case "$BACKUP/" in "$REPO/"*|"$REPO_P/"*) fail "the backup would land inside the clone ($BACKUP), which is published: nothing was removed.";; esac
  ( umask 077; mkdir -p "$BACKUP" ) || fail "cannot create $BACKUP: nothing was removed."
  chmod 700 "$BACKUP"
  for v in $KEYS_VOL; do
    _sd="$(_slot_secrets "$v")"
    _bo="$(bash "$KEYTOOL" backup --volume "$v" --via-image "$TARIMG" --to "$BACKUP" --secrets-dir "$_sd" --passphrase-fd 3 3< <(printf '%s\n' "$DKB_PP") 2>&1)"; _brc=$?
    printf '%s\n' "$_bo" | sed 's/^/  /'
    [ "$_brc" = 0 ] || fail "the encrypted backup of $v failed (backup-keys.sh exited $_brc, see above): nothing was removed."
    # The kit's passphrase file is in the backup only when an archive of this run says it carries it.
    if [ "$_sd" = "$SECRETS_DIR" ] && [ "$SECRETS_PRESENT" = 1 ] && printf '%s\n' "$_bo" | grep 'with the keyring passphrase file' >/dev/null; then
      SECRETS_IN_BACKUP=1
    fi
  done
  if [ "$DROP_NODE_DATA" = 1 ]; then
    for v in $DROP_VOLS; do
      _a="$BACKUP/$v.keys.tar.enc"
      ( set -o pipefail; umask 077; docker run --rm --network none -v "$v:/k:ro" --entrypoint tar "$TARIMG" -C /k --exclude=./data -cf - . | openssl enc -e -aes-256-cbc -salt -pbkdf2 -iter "$BK_ITER" -md sha256 -pass fd:3 -out "$_a" 3< <(printf '%s\n' "$DKB_PP") ) 2>/dev/null || fail "the encrypted backup of the node keys in $v failed: nothing was removed."
      chmod 600 "$_a"
      openssl enc -d -aes-256-cbc -pbkdf2 -iter "$BK_ITER" -md sha256 -pass fd:3 -in "$_a" 3< <(printf '%s\n' "$DKB_PP") 2>/dev/null | tar -tf - 2>/dev/null | grep -xF ./config/priv_validator_key.json >/dev/null || fail "the encrypted archive of $v does not open to a config/priv_validator_key.json: nothing was removed."
      say "  [OK] $_a  (config/ and keyrings, chain data excluded; encrypted with the same passphrase, read back and opened)"
    done
  fi
  DKB_PP=""
  [ -n "${WSL_DISTRO_NAME:-}" ] && say "  from Windows, that folder is inside the distribution $WSL_DISTRO_NAME (Explorer: Linux > $WSL_DISTRO_NAME > ${BACKUP#/})"
fi

# 4.2 Containers and images, by project name: the -p form resolves the project by its labels, so every
# container is taken whatever profile started it -- a per-directory `down` misses the judge's. Run from
# a directory with no compose file, so that nothing but the label decides. Never -v.
# The slots k first, highest first, without --rmi: they run slot 0's images, which go with slot 0, last.
for p in $MINER_DOWN; do
  step "removing the miner project $p"
  if [ "$p" = dendra-miner ]; then
    ( cd / && docker compose -p "$p" down --rmi all ) || fail "docker compose -p $p down --rmi all failed (see above)."
  else
    ( cd / && docker compose -p "$p" down ) || fail "docker compose -p $p down failed (see above)."
  fi
done
# The shared judge's network belongs to no project: removed here, once every miner project is down.
if [ "$NET_RIG" = present ]; then
  if docker network rm dendra-rig >/dev/null 2>&1; then say "  [OK] network dendra-rig removed"
  else warn "the dendra-rig network is still there: a container outside this clone's kits is attached to it."; fi
fi
if [ "$KEEP_NODE" = 0 ] && [ -n "$NODE_PROJ" ]; then
  for p in $NODE_PROJ; do
    step "removing the node project $p"
    ( cd / && docker compose -p "$p" down --rmi all ) || fail "docker compose -p $p down --rmi all failed (see above)."
  done
  # Compose removes the images its containers ran. A node pinned to another image can leave this kit's own tag behind.
  i=dendra.invalid/node:latest
  if docker image inspect "$i" >/dev/null 2>&1 && users="$(docker ps -a -q --filter "ancestor=$i")" && [ -z "$users" ]; then
    docker image rm "$i" >/dev/null || warn "the local node image tag $i is still present"
  fi
fi

# 4.3 Volumes, by name. The keys only under --delete-keys, and only here, after the verified backup.
RM_VOLS="$MODEL_VOLS"
[ "$DROP_NODE_DATA" = 1 ] && RM_VOLS="$RM_VOLS $DROP_VOLS"
[ "$DELETE_KEYS" = 1 ] && [ -n "$BACKUP" ] && RM_VOLS="$RM_VOLS $KEYS_VOL"
for v in $RM_VOLS; do
  docker volume rm "$v" >/dev/null 2>&1 || fail "docker volume rm $v failed (still used by a container?)."
  say "  [OK] volume $v removed"
done
# The passphrase goes with the keys, never before them and never alone: only under --delete-keys, only
# once the volume is removed and the backup above, which holds both, is verified. The file first, then the
# directory only if it is empty (rmdir refuses otherwise): `rm -rf` on the directory would take whatever
# else it holds, including, with DENDRA_SECRETS_DIR=$HOME, the verified backup written under $HOME above.
if [ "$DELETE_KEYS" = 1 ] && [ -n "$BACKUP" ] && [ "$SECRETS_PRESENT" = 1 ] && [ -z "$SECRETS_WHY" ] && [ "$SECRETS_IN_BACKUP" = 1 ]; then
  rm -f -- "$SECRETS_DIR/keyring-passphrase" || fail "the keyring passphrase could not be removed: $SECRETS_DIR/keyring-passphrase"
  rmdir -- "$SECRETS_DIR" 2>/dev/null || say "  [i] $SECRETS_DIR is kept: something else is in it"
  say "  [OK] keyring passphrase removed ($SECRETS_DIR/keyring-passphrase); its copy is in the encrypted backup of its volume"
fi
# The slots' machine files go with the keys they bind to the cards: only under --delete-keys, after the backup.
if [ "$DELETE_KEYS" = 1 ] && [ -n "$BACKUP" ] && [ -n "$GPU_DIR" ]; then
  rm -rf -- "$GPU_DIR" || fail "the slots' machine files could not be removed: $GPU_DIR"
  say "  [OK] slots' machine files removed ($GPU_DIR)"
fi
if [ "$KEEP_NODE" = 0 ] && docker network inspect dendra-chain >/dev/null 2>&1; then
  warn "the dendra-chain network is still there: a container outside this clone's kits is attached to it."
fi

# 4.4 The crontab. `crontab <file>` replaces the whole table, so the table written back is the one read above
# minus this clone's lines, and it is read again afterwards and compared, byte for byte.
if [ "$CRON" = read ] && [ -n "$CRON_MINE" ]; then
  step "removing this clone's crontab lines"
  _cdir="$(mktemp -d)"
  # Read again, into a file: the lines that stay are copied from the table itself, byte for byte, and a
  # read that fails now stops here rather than writing back a table that was never read.
  crontab -l > "$_cdir/before" 2>/dev/null || { rm -rf "$_cdir"; fail "the crontab could not be read again: it was not changed."; }
  kit_cron_lines keep < "$_cdir/before" > "$_cdir/after" || { rm -rf "$_cdir"; fail "the crontab could not be filtered: it was not changed."; }
  crontab "$_cdir/after" || { rm -rf "$_cdir"; fail "crontab could not be written; the table was not changed by this file."; }
  crontab -l > "$_cdir/check" 2>/dev/null
  if ! cmp -s "$_cdir/after" "$_cdir/check"; then
    rm -rf "$_cdir"; fail "the crontab read back differs from what was written: check it with crontab -l."
  fi
  rm -rf "$_cdir"
  say "  [OK] $(printf '%s\n' "$CRON_MINE" | grep -c .) line(s) removed, the others kept"
fi

# 4.5 The miner self-test's files, after the crontab line that writes them is gone.
if [ "${#HEALTH_FILES[@]}" -gt 0 ]; then
  rm -f -- "${HEALTH_FILES[@]}" || fail "the miner self-test's files could not be removed: $(_list "${HEALTH_FILES[@]}")"
  say "  [OK] miner self-test files removed"
fi

# 4.6 The application.
if [ "${#APP_FILES[@]}" -gt 0 ]; then
  rm -f -- "${APP_FILES[@]}"
  rmdir "$CONFIG_DIR" 2>/dev/null || true
  say "  [OK] application files removed"
fi

say ""
say "  Done."
if [ -n "$BACKUP" ]; then
  say "  The keys are backed up in $BACKUP, encrypted with your passphrase (readable by you only). Copy them somewhere safe."
  say "  A miner key goes back with: bash $(printf '%q' "$KEYTOOL") restore <archive> --volume <the volume it names>"
  [ "$DROP_NODE_DATA" = 1 ] && say "  The node keys open with: openssl enc -d -aes-256-cbc -pbkdf2 -iter $BK_ITER -md sha256 -in <archive> | tar -x"
fi
[ "$DELETE_KEYS" = 1 ] || [ -z "$KEYS_VOL" ] || say "  The miner's keys are kept in the volume ${KEYS_VOL}."
[ "$DELETE_KEYS" = 1 ] || [ "$SECRETS_PRESENT" = 0 ] || say "  The keyring passphrase is kept in $SECRETS_DIR: the keys do not open without it."
[ "$CRON" = unread ] && { say "  The crontab could not be read and was left untouched: check it (crontab -l)."; exit 3; }
exit 0
