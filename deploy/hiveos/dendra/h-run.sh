#!/usr/bin/env bash
# h-run.sh -- HiveOS starts it to run the miner, and stops it (TERM, or HUP when its screen session closes).
#
# Nothing happens without consent. The flight sheet's Extra config must carry YES=1 (h-config.sh). Without it
# this script runs the installer's plan only (lib/install.sh --check, which changes nothing), prints it, and
# waits. With it, it runs lib/install.sh --yes for the mainnet (--network mainnet), with the role from h-config.sh
# (--miner or --judge when requested) and the tag this package was built for (DENDRA_REF in h-manifest.conf),
# with the flight sheet's wallet (--owner), optional offline owner registration (OWNER_SIGNS=1: --owner-signs),
# per-card slots, and --no-node when the rig reads the chain from the
# network's public RPC (LIGHT=1). The Go miner's installer takes no other option from this package: it refuses
# --payout-address, --payout-lock, --light, --after-upgrade and --miner-image-file (deploy/install.sh).
# Then it follows the miner's logs in the foreground, which is what HiveOS shows.
#
# Stopping the miner in HiveOS stops what this package started. The containers are started with
# `restart: unless-stopped`, so killing this script alone would leave them running, out of sight. The trap
# below stops, in this order:
#   1. an installation still running: install.sh runs in a process group of its own (setsid), and the whole
#      group is signalled (install.sh, the installer it runs, and the docker commands that one runs), then
#      waited on until none of its processes is left. Signalling install.sh alone would leave the rest running,
#      and it would start the containers after they were stopped;
#   2. the mainnet miner's Compose projects, including any card slots. The primary project also holds the node.
# Starting again resumes them without re-installing, while the settings and the release tag are those of
# the last install.
#
# A failure waits instead of exiting: HiveOS restarts a miner that exits, and an installer started again every
# minute would retry the same failure in a loop. The reason is printed; fix it, then restart the miner.
# A restart after an installation that did not end applied installs again, and never resumes: the mark of the last
# applied installation is removed before an installation starts, since install.sh moves the clone to the package's
# tag before the mainnet installer decides anything. Returning to the previous package installs its release again.
#
# The manifest can name an upgrade plan. The mainnet kit handles upgrades through kit_update.sh.
# Exit 3 is not a failure, and it covers two cases. install.sh writes the word of its last action into
# DENDRA_INSTALL_RESULT_FILE: `join_unmeasured` is the installer's 3 (the containers run, and the miner had neither
# registered nor failed within the installer's bound and keeps registering), so the install is applied and its logs
# are followed; any other word, or none, is a 3 before anything was started (the host or its role could not be
# read), which waits like a failure and is reported as "not decided", not as "failed".
#
# lib/ holds, from the release this package was built from: install.sh, the hardware probe it reads, the
# address check h-config.sh uses. The package carries no miner image: the Go miner's installer takes the image its
# release signs (miner-go-image.txt).
#
# State and keys. What this file remembers between starts (the settings last applied, the installer's last
# word) lives in STATE, outside the package directory, which a package update replaces. The miner's key lives
# in a Docker volume for each slot, with the passphrase in that slot's secrets directory. A reflash erases
# both, so backup-keys.sh writes one encrypted archive per volume to keep off the rig. The package carries
# the tool for restoring before the clone is installed. While a restore is pending, this file
# installs nothing: a miner started on an empty volume would create a new key, and so a new identity.
# The configuration home is resolved as backup-keys.sh resolves it (XDG_CONFIG_HOME, else root's home from the
# password database, else HOME), and a pending restore is looked for there and under HOME: a restore run with a
# sudo that kept the caller's HOME, or without sudo, is seen all the same.
set -u
HERE="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd)"
PROJECT=dendra-miner-mainnet
if [ -n "${XDG_CONFIG_HOME:-}" ]; then CONF_HOME="$XDG_CONFIG_HOME/dendra"
elif [ "$EUID" = 0 ]; then CONF_HOME="$(getent passwd 0 2>/dev/null | cut -d: -f6)"; case "$CONF_HOME" in /*) CONF_HOME="$CONF_HOME/.config/dendra" ;; *) CONF_HOME="" ;; esac
else CONF_HOME="$HOME/.config/dendra"; fi
STATE="${DENDRA_HIVE_STATE:-$CONF_HOME/hiveos}"
PENDINGS=("$CONF_HOME/restore-pending")
[ "$HOME/.config/dendra" != "$CONF_HOME" ] && PENDINGS+=("$HOME/.config/dendra/restore-pending")
# The key tool: the package's own copy (build.sh packs it).
KEYTOOL="$HERE/lib/backup-keys.sh"
LOGS_PID=""; NAP_PID=""; INSTALL_PID=""; LIGHT=""
RUN_ACTIVE=0
# Print the package update instructions when the hook starts.
HR_UPDATE_HINT="run kit_update.sh while the rig is mining, then select its release in the flight sheet Installation URL"

hr_say(){ printf '[dendra] %s\n' "$*"; }

hr_group_alive(){ # hr_group_alive <pgid> -> 0 while a process of that group lives (a zombie is not one)
  local f line rest st pp pg more
  for f in /proc/[0-9]*/stat; do
    IFS= read -r line 2>/dev/null < "$f" || continue
    rest="${line##*) }"
    read -r st pp pg more <<< "$rest"
    [ "$pg" = "$1" ] && [ "$st" != Z ] && return 0
  done
  return 1
}

# The web search runs beside the miners and never holds them back: it comes once they run and their logs are on the screen.
# The flight sheet decides only when its value has changed, so that `control.sh search off` typed on the rig is not undone. What was
# applied is kept beside the miner's choice, in the installed folder: both go together when the folder is made again.
hr_search(){ # hr_search installed|visit (deploy/mainnet-miner/search.sh)
  local root record applied="" repo="${DENDRA_DIR:-$HOME/dendra-network-mainnet}" word="$1"
  local INSTALL="$repo/deploy/mainnet-miner/search.sh"
  [ -z "$SEARCH_REFUSED" ] || hr_say "The web search does not start: $SEARCH_REFUSED. Then restart the miner. The cards work without it."
  root="$(hive_mainnet_dir)" && [ -n "$root" ] || return 0
  record="$root/web-search.flight-sheet"
  # Whatever is typed on the rig reads this too, an update of the kit for example.
  if [ -n "$SEARCH_REFUSED" ]; then printf '%s\n' "$SEARCH_REFUSED" > "$root/web-search.refused"; else rm -f -- "$root/web-search.refused"; fi
  [ -r "$INSTALL" ] && hr_same_release "$repo" || return 0
  read -r applied 2>/dev/null < "$record"
  if [ -n "$SEARCH_REFUSED" ]; then
    # The other line can still say off.
    [ "$SEARCH" = 0 ] && [ "${applied%%|*}" != 0 ] || return 0
    hr_install "$root" off
    [ "$_rc" != 0 ] || printf '0|%s\n' "${applied#*|}" > "$record"
    return 0
  fi
  if [ -n "$SEARCH_MACHINES" ] && [ "${applied#*|}" != "$SEARCH_MACHINES" ]; then
    hr_install "$root" machines "$SEARCH_MACHINES"
    [ "$_rc" = 0 ] || return 0
  fi
  if [ -n "$SEARCH" ] && [ "${applied%%|*}" != "$SEARCH" ]; then
    if [ "$SEARCH" = 0 ]; then word=off; else word=on; fi
  fi
  hr_install "$root" "$word"
  # A choice that was not applied is tried again at the next visit.
  [ "$_rc" != 0 ] || printf '%s|%s\n' "$SEARCH" "$SEARCH_MACHINES" > "$record"
}
# Its containers are removed after each stop, when no miner is left to start them again, and before each start: `start` brings back
# every container of the project, and one of the search that could not start would be taken for a miner that did not.
hr_search_remove(){
  local root script="${DENDRA_DIR:-$HOME/dendra-network-mainnet}/deploy/mainnet-miner/search.sh"
  [ -r "$script" ] && root="$(hive_mainnet_dir)" && [ -n "$root" ] || return 0
  bash "$script" "$root" remove || :
}

hr_compose_cards(){
  local action="$1" rows project status=0
  [ "$action" = stop ] || hr_search_remove
  local -a projects=("$PROJECT")
  if rows="$(docker ps -a --filter label=com.docker.compose.project --format '{{.Label "com.docker.compose.project"}}')"; then
    while IFS= read -r project; do
      [[ $project =~ ^$PROJECT-g([1-9]|[1-5][0-9]|6[0-3])$ ]] && projects+=("$project")
    done < <(printf '%s\n' "$rows" | sort -u)
  elif [ "$action" = start ]; then
    return 1
  else
    status=1
  fi
  for project in "${projects[@]}"; do
    if [ "$#" -ge 2 ] && ! grep -Fxq "$project" <<< "$2"; then
      # Slot zero also owns the node and CPU engine. Restart the installed services that can run without its card.
      if [ "$project" = "$PROJECT" ]; then
        local services service id
        services="$(docker ps -a --filter "label=com.docker.compose.project=$PROJECT" --filter label=com.docker.compose.oneoff=False --format '{{.ID}} {{.Label "com.docker.compose.service"}}')" || return 2
        for service in node-net node upnp node-observer ollama-cpu miner; do
          [ "$service" != miner ] || [ ! -e "$3/app/stopped-0" ] || continue
          id="$(awk -v service="$service" '$2 == service {print $1}' <<< "$services")"
          [ -n "$id" ] || continue
          [[ $id =~ ^[0-9a-f]{12}$ ]] && docker start "$id" || status=2
        done
      fi
      continue
    fi
    if ! docker compose -p "$project" "$action"; then
      if [ "$action" = start ] && [ "${#projects[@]}" -gt 1 ]; then
        hr_say "could not start $project."
        [ "$status" = 1 ] || status=2
      else
        status=1
      fi
    fi
  done
  [ "$action" != stop ] || hr_search_remove
  return "$status"
}

hr_stop(){
  local i status=0
  hr_say "stop requested."
  [ -n "$NAP_PID" ] && kill "$NAP_PID" 2>/dev/null
  [ -n "$LOGS_PID" ] && kill "$LOGS_PID" 2>/dev/null
  if [ -n "$INSTALL_PID" ]; then
    hr_say "stopping the installer and its subprocesses."
    kill -TERM -- "-$INSTALL_PID" 2>/dev/null || {
      kill -TERM "$INSTALL_PID" 2>/dev/null
      kill -TERM -- "-$INSTALL_PID" 2>/dev/null
    }
    for i in $(seq 1 30); do hr_group_alive "$INSTALL_PID" || break; sleep 1; done
    if hr_group_alive "$INSTALL_PID"; then
      hr_say "the installation did not stop within 30 s: killed."
      kill -KILL -- "-$INSTALL_PID" 2>/dev/null; sleep 1
    fi
  fi
  if [ "${YES:-0}" = 1 ] && command -v docker >/dev/null 2>&1; then
    if [ "$RUN_ACTIVE" = 1 ] && { ! flock -n 9 || [ "$(cat "$RUN_LOCK")" != "$$" ]; }; then
      hr_say "leaving the Compose projects to another HiveOS run."
      exit 0
    fi
    hr_say "stopping the mainnet miner's Compose projects."
    hr_compose_cards stop || status=1
    if [ -n "$INSTALL_PID" ]; then
      # A container start the installation asked for before it was stopped may still be completing in the
      # Docker daemon: stopped again once that has had time to land.
      sleep 2
      hr_compose_cards stop || status=1
    fi
  fi
  [ "$status" = 0 ] || hr_say "Docker could not confirm that all miner projects stopped."
  exit "$status"
}
trap hr_stop TERM HUP INT

hr_wait(){ # hr_wait <message> -- stays alive, doing nothing, until HiveOS stops the miner
  hr_say "$*"
  [ "$RUN_ACTIVE" = 0 ] || flock -u 9
  while :; do
    sleep 3600 &
    NAP_PID=$!
    wait "$NAP_PID"
    NAP_PID=""
  done
}

hr_leads_group(){ # hr_leads_group <pid> -> 0 when <pid> leads its own process group
  local line rest st pp pg more
  IFS= read -r line 2>/dev/null < "/proc/$1/stat" || return 1
  rest="${line##*) }"
  read -r st pp pg more <<< "$rest"
  [ "$pg" = "$1" ]
}

hr_install(){ # hr_install <install.sh arguments...> -- in a process group of its own; the exit code in _rc
  local i
  setsid env "${ENVV[@]}" bash "$INSTALL" "$@" 9>&- &
  INSTALL_PID=$!
  for i in $(seq 1 50); do
    hr_leads_group "$INSTALL_PID" && break
    kill -0 "$INSTALL_PID" 2>/dev/null || break
    sleep 0.1
  done
  # A helper that exited before the group read has a status for wait to collect.
  if ! hr_leads_group "$INSTALL_PID" && kill -0 "$INSTALL_PID" 2>/dev/null; then
    kill -TERM "$INSTALL_PID" 2>/dev/null; wait "$INSTALL_PID" 2>/dev/null; INSTALL_PID=""
    hr_wait "refused: install.sh did not start in a process group of its own, so a stop could not reach what it starts. Nothing more was done."
  fi
  wait "$INSTALL_PID"
  _rc=$?
  INSTALL_PID=""
}

CUSTOM_VERSION=""; DENDRA_REF=""; CUSTOM_CONFIG_FILENAME=""
[ -r "$HERE/h-manifest.conf" ] && . "$HERE/h-manifest.conf"
CONF="${DENDRA_HIVE_CONF:-${CUSTOM_CONFIG_FILENAME:-$HERE/dendra.conf}}"
hr_say "Dendra package ${CUSTOM_VERSION:-?}, release tag ${DENDRA_REF:-none}"
# The tag form of the release workflow (publish_release.sh, .github/release_notes.sh): no leading zero.
if ! printf '%s\n' "$DENDRA_REF" | grep -Eqx 'v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)'; then
  hr_wait "refused: this package names no release tag vMAJOR.MINOR.PATCH (h-manifest.conf): install the archive a release publishes, not the source folder. Nothing was started."
fi
[ -r "$CONF" ] || hr_wait "refused: no configuration at $CONF -- h-config.sh writes it from the flight sheet. Nothing was started."
# setsid (util-linux) is what lets a stop reach everything the installation started.
command -v setsid >/dev/null 2>&1 || hr_wait "refused: setsid (util-linux) is not on this rig: an installation could not be stopped as a whole. Nothing was started."

# Read the refusal and the settings from the same file opening. h-config replaces the file on each write.
CONF_DATA="$(awk '
  (eq = index($0, "=")) {
    key = substr($0, 1, eq - 1)
    if (key == "REFUSED" || !(key in seen)) print
    seen[key] = 1
  }
' "$CONF")" || hr_wait "refused: could not read the configuration at $CONF. Nothing was started."
WALLET=""; URL=""; YES=""; ROLE=""; LIGHT=""; OWNER_SIGNS=0; MODEL=""; GPUS=""; IGNORED=""
SEARCH=""; SEARCH_MACHINES=""; SEARCH_REFUSED=""
DENDRA_WAN_PORT=""; DENDRA_EXTERNAL_ADDRESS=""
REFUSALS=()
while IFS= read -r line; do
  value="${line#*=}"
  case "${line%%=*}" in
    WALLET) WALLET="$value" ;;
    CONFIG_URL) URL="$value" ;;
    YES) YES="$value" ;;
    ROLE) ROLE="$value" ;;
    LIGHT) LIGHT="$value" ;;
    WAN_PORT) DENDRA_WAN_PORT="$value" ;;
    EXTERNAL_ADDRESS) DENDRA_EXTERNAL_ADDRESS="$value" ;;
    OWNER_SIGNS) OWNER_SIGNS="$value" ;;
    MODEL) MODEL="$value" ;;
    GPUS) GPUS="$value" ;;
    IGNORED) IGNORED="$value" ;;
    SEARCH) SEARCH="$value" ;;
    SEARCH_MACHINES) SEARCH_MACHINES="$value" ;;
    SEARCH_REFUSED) SEARCH_REFUSED="$value" ;;
    REFUSED) REFUSALS+=("$value") ;;
  esac
done <<< "$CONF_DATA"
if [ "${#REFUSALS[@]}" -ne 0 ]; then
  for reason in "${REFUSALS[@]}"; do hr_say "refused: $reason"; done
  hr_wait "Fix the flight sheet, then restart the miner. Nothing was started."
fi
export DENDRA_WAN_PORT DENDRA_EXTERNAL_ADDRESS
# h-config.sh wrote these; they are checked again here, because this file is what acts on them.
case "$YES" in 0|1) : ;; *) hr_wait "refused: the configuration's YES is neither 0 nor 1. Nothing was started." ;; esac
case "$ROLE" in auto|miner|judge) : ;; *) hr_wait "refused: the configuration's ROLE is not auto, miner or judge. Nothing was started." ;; esac
case "$LIGHT" in 0|1) : ;; *) hr_wait "refused: the configuration's LIGHT is neither 0 nor 1. Nothing was started." ;; esac
case "$OWNER_SIGNS" in 0|1) : ;; *) hr_wait "refused: the configuration's OWNER_SIGNS is neither 0 nor 1. Nothing was started." ;; esac
case "$WALLET" in dendra1*) : ;; *) hr_wait "refused: the configuration names no owner address. Nothing was started." ;; esac
# The package records card readings for the next restart. The signed kit checks them again.
card_reading='GPU-[0-9a-f-]+:(text-8gb|text-12gb|text-24gb|text-32gb|text-48gb|unsupported|unread)'
if [ "$MODEL" = auto ] || ! [[ $MODEL =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ || $MODEL =~ ^$card_reading(,$card_reading)+$ ]]; then
  hr_wait "refused: the configuration names no usable model. Apply the flight sheet to read the cards again."
fi
. "$HERE/lib/hive-slots.sh" || hr_wait "refused: the package's slot reader is missing. Nothing was started."
case "$GPUS" in ""|all) : ;; *) hr_wait "refused: GPUS takes all or is left unset. Nothing was started." ;; esac
if [ "$GPUS" = all ] && [ "$OWNER_SIGNS" = 1 ]; then
  root="$(hive_mainnet_dir)" && installed_projects="$(hive_slot_projects "$root")" || hr_wait "The installed card bindings could not be read."
  [[ $installed_projects != *$'\n'* ]] || hr_wait "refused: GPUS=all requires machine registration. Set OWNER_SIGNS=0 to use all cards. Nothing was started."
fi
case "$WALLET$URL" in *[!A-Za-z0-9._:/@,=?%+~-]*) hr_wait "refused: the configuration carries a character this package does not pass on. Nothing was started." ;; esac
[ -n "$IGNORED" ] && hr_say "Extra config keys ignored (not in the allow-list YES, ROLE, LIGHT, OWNER_SIGNS, MODEL, GPUS, WAN_PORT, EXTERNAL_ADDRESS, SEARCH_MACHINES, SEARCH=0|1): $IGNORED"

INSTALL="$HERE/lib/install.sh"
[ -r "$INSTALL" ] || hr_wait "refused: $INSTALL is not in this package. Nothing was started."
# With owner signing the wallet owns the miner and receives its pay. The rig holds the operator key.
ARGS=(--network mainnet)
[ "$ROLE" = auto ] || ARGS+=("--$ROLE")
ARGS+=(--ref "$DENDRA_REF" --owner "$WALLET")
[ -z "$GPUS" ] || ARGS+=(--gpus "$GPUS")
[ "$LIGHT" = 1 ] && ARGS+=(--no-node)
# DENDRA_AUTO_UPDATE=0: a rig stays on the tree its package was built from, and updates by the package of a newer
# release (HR_UPDATE_HINT), never by moving the clone under the package. deploy/install.sh passes the switch
# to the mainnet installer, which leaves the visits to this package on a rig (hr_look) and turns them on everywhere else.
# DENDRA_RENTED_HOST=1: a rig is not the miner's own computer (it is rented or shared). The kit then
# makes and reads no wallet words here (deploy/mainnet-miner/install.sh refuses --wallet new; dendra-miner wallet
# refuses, wallet/terminal.go::RentedHost): the wallet is made on the owner's computer and named by its address.
ENVV=(DENDRA_HIVEOS=1 DENDRA_REF="$DENDRA_REF" DENDRA_UPDATE_HINT="$HR_UPDATE_HINT" DENDRA_AUTO_UPDATE=0 DENDRA_RENTED_HOST=1)
# GPUS=all in the flight sheet is the owner's yes to one miner per card, for the kit's updates and card checks too.
[ "$GPUS" != all ] || ENVV+=(DENDRA_CARDS_AGREED=all)
if [ "$OWNER_SIGNS" = 1 ]; then
  ARGS+=(--owner-signs)
  ENVV+=(DENDRA_PAYOUT_ADDRESS="$WALLET")
fi
[ -n "$URL" ] && ENVV+=(CONFIG_URL="$URL")
hr_result(){ # the word install.sh wrote for its last action, or nothing: one line, lower-case letters and _ only
  local w
  w="$(head -n 1 "$RESULT" 2>/dev/null)"
  case "$w" in ""|*[!a-z_]*) printf '' ;; *) printf '%s' "$w" ;; esac
}
hr_say "automatic update: by this package. HiveOS keeps the release of the flight sheet, so nothing updates by itself on a rig. Each day this log says whether a newer release is out. To update, $HR_UPDATE_HINT."
# Older packages can restart an existing rig without the display table.
# Only the signed installer selects the model and authorizes a pull.
shown="see the installer for the model"
if [ -r "$HERE/lib/hardware-policy.sh" ]; then
  # shellcheck source=deploy/mainnet-miner/hardware-policy.sh
  shown="$(source "$HERE/lib/hardware-policy.sh" && kit_card_names "$MODEL")" || shown="unrecognized"
fi
hr_say "role $ROLE, light $LIGHT, owner address $WALLET, card reading $shown, network mainnet (network-info: ${URL:-the public one})"
if [ "$OWNER_SIGNS" = 1 ]; then
  hr_say "owner registration: sign offline on your own computer. After installation, follow the commands in the miner's log."
fi

if [ "$YES" != 1 ]; then
  hr_say "Plan only: the flight sheet's Extra config has no YES=1, so nothing is installed or started."
  hr_install --check "${ARGS[@]}"
  hr_wait "That was the plan (install.sh --check exited $_rc); nothing was changed. To apply it, add a line YES=1 to the Extra config, then restart the miner."
fi

[ -n "$CONF_HOME" ] || hr_wait "refused: the home directory of root cannot be read (getent passwd 0), and the package keeps its state and looks for a pending restore of the keys there: set XDG_CONFIG_HOME in the miner's environment. Nothing was started."
if ! { [ ! -L "$STATE" ] && ( umask 077; mkdir -p "$STATE" ) && [ -O "$STATE" ] && chmod 0700 "$STATE" && [ -w "$STATE" ]; } 2>/dev/null; then
  hr_wait "refused: the package's state directory $STATE could not be made private and writable. Nothing was started."
fi
RESULT="$STATE/install-result"
# The flag also stays on the rig as /etc/dendra/rented-host, read by the installer and the kit alike, so that a run by
# hand from the rig's shell or web terminal, without this environment, still makes and reads no words.
hr_rented_host(){
  local marker=/etc/dendra/rented-host
  [ ! -L "${marker%/*}" ] && [ ! -L "$marker" ] || return 1
  if [ -e "$marker" ]; then
    [ -f "$marker" ] && [ -O "$marker" ]
    return
  fi
( umask 022; mkdir -p /etc/dendra && : > /etc/dendra/rented-host && chmod 0444 /etc/dendra/rented-host )
}
hr_rented_host 2>/dev/null || hr_wait "refused: /etc/dendra/rented-host could not be written safely. Nothing was started."
ENVV+=(DENDRA_INSTALL_RESULT_FILE="$RESULT")

for PENDING in "${PENDINGS[@]}"; do
  [ -e "$PENDING" ] || continue
  hr_wait "refused: a restore of the miner's keys is pending ($PENDING, written by backup-keys.sh restore when Docker was missing). Installing now would start the miner on an empty volume, and it would create a new key: a new identity. Install Docker Engine and Compose v2 by hand (https://docs.docker.com/engine/install/), then finish the restore as root: bash $KEYTOOL restore <archive> --network mainnet --volume <original volume>. To give up the old identity and start a new one instead, remove $PENDING. Then restart the miner. Nothing was started."
done

command -v flock >/dev/null 2>&1 || hr_wait "refused: flock (util-linux) is needed to coordinate HiveOS restarts. Nothing was started."
RUN_LOCK="$STATE/runner.lock"
if [ -L "$RUN_LOCK" ] || { [ -e "$RUN_LOCK" ] && [ ! -f "$RUN_LOCK" ]; } || ! exec 9<> "$RUN_LOCK"; then
  hr_wait "refused: could not open the HiveOS restart lock at $RUN_LOCK. Nothing was started."
fi
if ! flock -w 45 9; then
  hr_say "could not acquire the HiveOS restart lock within 45 s. HiveOS will retry."
  exit 1
fi
# A superseded runner can receive its stop signal after the new start has released the lock.
if ! printf '%s\n' "$$" > "$RUN_LOCK"; then
  exec 9>&-
  hr_wait "refused: could not record the owner of the HiveOS restart lock. Nothing was started."
fi
RUN_ACTIVE=1

# Keep the existing mark for machine registration. Owner signing changes the settings the installer must apply.
KEY="$DENDRA_REF|$ROLE|$LIGHT|$WALLET|$URL|$MODEL"
KEY+="${GPUS:+|gpus=$GPUS}"
KEY+="${DENDRA_WAN_PORT:+|wan=$DENDRA_WAN_PORT}${DENDRA_EXTERNAL_ADDRESS:+|address=$DENDRA_EXTERNAL_ADDRESS}"
[ "$OWNER_SIGNS" = 0 ] || KEY+="|owner-signs"
MARK="$STATE/applied"
# A package from before the state moved out of its directory kept the mark there: it is moved once.
if [ -e "$HERE/.applied" ] && [ ! -e "$MARK" ]; then mv -f "$HERE/.applied" "$MARK" 2>/dev/null; fi
hr_resume(){
  local status=0 root expected project running
  if ! root="$(hive_mainnet_dir)" || { [ "$GPUS" = all ] && [ -z "$root" ]; } ||
      ! expected="$(hive_slot_projects "$root" active)"; then
    hr_say "degraded: the installed card slots could not be read."
    return 2
  fi
  if [ -n "$root" ]; then hr_compose_cards start "$expected" "$root" || status=$?
  else hr_compose_cards start || status=$?; fi
  [ "$status" != 1 ] || return 1
  if [ -n "$root" ]; then
    if ! running="$(hive_running_miners)"; then
      hr_say "degraded: Docker could not confirm which miner projects started."
      return 2
    fi
    running="$(awk '{print $2}' <<< "$running")"
    while IFS= read -r project; do
      [ -n "$project" ] || continue
      if ! grep -Fxq "$project" <<< "$running"; then
        hr_say "degraded: $project did not start."
        status=2
      fi
    done <<< "$expected"
  fi
  return "$status"
}
# Keep release updates under flight-sheet control. The local visit only reconciles cards on this package's release.
hr_same_release(){
  [ -r "$1/deploy/mainnet-miner/kit_update.sh" ] &&
    [ "$(git -C "$1" describe --exact-match --tags HEAD 2>/dev/null)" = "$DENDRA_REF" ] &&
    git -C "$1" diff --quiet "refs/tags/$DENDRA_REF" -- deploy/mainnet-miner/kit_update.sh
}
hr_check_cards(){
  local repo="${DENDRA_DIR:-$HOME/dendra-network-mainnet}" root
  hr_same_release "$repo" || return 0
  # A package restart can follow a reboot. Only the fallback needs restarting.
  if root="$(hive_mainnet_dir)" && [ -n "$root" ] && [ -f "$root/schedule-tick.sh" ] &&
     grep -Fxqs scheduler=package "$root/kit-update.schedule" && flock -n "$root/.kit-update.loop" true; then
    ( source "$repo/deploy/mainnet-miner/update-schedule.sh" && CHAINDIR="$root" schedule_loop on ) ||
      hr_say "The maintenance loop did not restart. Start cron and restart this package."
  fi
  local INSTALL="$repo/deploy/mainnet-miner/kit_update.sh"
  hr_install --check-cards --network mainnet
  [ "$_rc" = 0 ] || hr_say "The card check will retry on the next visit."
}
# The daily look: which release is out, read with the installed kit's signers. It moves nothing, because this package would
# refuse a clone that left its release.
hr_look(){
  local repo="${DENDRA_DIR:-$HOME/dendra-network-mainnet}" root record result
  hr_same_release "$repo" && root="$(hive_mainnet_dir)" && [ -n "$root" ] || return 0
  grep -qE '^[[:space:]]*--look\)' "$repo/deploy/mainnet-miner/kit_update.sh" || return 0
  local INSTALL="$repo/deploy/mainnet-miner/kit_update.sh"
  record="$root/kit-update.result"
  local nonce known="$root/kit-update.known" version at last="" pass
  nonce="$(tr -d - < /proc/sys/kernel/random/uuid)"
  local data saved date_seen
  for pass in previous today; do
    if [ "$pass" = previous ]; then [ ! -e "$known" ] || continue
    else hr_install --look --network mainnet --look-id "$nonce"; fi
    data="$(cat "$record" 2>/dev/null)"
    result="$(sed -n 's/^result=//p' <<< "$data")"
    [[ $result == current || $result == available ]] || continue
    if [ "$pass" = today ] && { [ "$_rc" != 0 ] || [ -z "$nonce" ] || ! grep -Fxq "look=$nonce" <<< "$data"; }; then
      result=unconfirmed; continue
    fi
    at="$(sed -n 's/^at=//p' <<< "$data")"
    version="$(sed -n 's/^candidate=//p' <<< "$data")"
    if [[ $version =~ ^v[0-9]+[.][0-9]+[.][0-9]+$ && $at =~ ^[0-9-]+T[0-9:]+Z$ ]]; then
      printf '%s %s\n' "$version" "$at" > "$known.new" && mv -fT "$known.new" "$known"
    else result=incomplete; fi
  done
  if [ -f "$known" ] && read -r saved date_seen < "$known" &&
     [[ $saved =~ ^v[0-9]+[.][0-9]+[.][0-9]+$ && $date_seen =~ ^[0-9-]+T[0-9:]+Z$ ]]; then
    last=" Last known release: $saved at $date_seen."
  fi
  case "$result" in
    available) hr_say "automatic update: $version is out, and this rig runs $DENDRA_REF. To update, $HR_UPDATE_HINT. Checked at $at." ;;
    current) hr_say "automatic update: $DENDRA_REF is the newest release. Checked at $at." ;;
    *) hr_say "automatic update: the newest release could not be read today (${result:-no answer}).$last The end of $root/kit-update.log says why. The next look is tomorrow." ;;
  esac
}
# The installed updater may already have applied this package's release. Match every flight-sheet
# setting, omitting only the release and the hardware reading from the previous run.
hr_updated_settings(){
  local root
  [ -n "$prior" ] && [ "$(cut -d'|' -f2-5,7- <<< "$prior")" = "$(cut -d'|' -f2-5,7- <<< "$KEY")" ] &&
    hr_same_release "${DENDRA_DIR:-$HOME/dendra-network-mainnet}" && root="$(hive_mainnet_dir)" &&
    [ -n "$root" ] && grep -Fxq "DENDRA_APP_RELEASE=$DENDRA_REF" "$root/.env"
}
# Hive stops the previous package before invoking this runner. Bring the installed
# services back first, then update under the same release and rollback checks as cron.
hr_apply(){
  local installed repo="${DENDRA_DIR:-$HOME/dendra-network-mainnet}" seat
  installed="$(hive_mainnet_dir)" || { _rc=2; return; }
  if [ -z "$installed" ]; then hr_install --yes "${ARGS[@]}"; return; fi
  hr_resume || hr_say "Some installed services could not resume. Checking the package release."
  # Older installs recorded the applied release in the package state only.
  # The packaged installer can also bring Docker back before opening the clone.
  if [[ ${prior:-} == "$DENDRA_REF|"* ]] && [ ! -e "$installed/.kit-update.pending" ] &&
     ! grep -q '^DENDRA_APP_RELEASE=' "$installed/.env"; then
    hr_install --yes "${ARGS[@]}"
    return
  fi
  if ! hr_same_release "$repo" || [ -e "$installed/.kit-update.pending" ] ||
     ! grep -Fxq "DENDRA_APP_RELEASE=$DENDRA_REF" "$installed/.env"; then
    local INSTALL="$HERE/lib/kit_update.sh"
    hr_install --hive-release "$DENDRA_REF" "$repo"
    [ "$_rc" = 0 ] || return
    hr_same_release "$repo" && grep -Fxq "DENDRA_APP_RELEASE=$DENDRA_REF" "$installed/.env" ||
      { hr_say "The installed release could not move to $DENDRA_REF."; _rc=2; return; }
    hr_updated_settings && return 0
  fi
  # Apply a changed flight sheet only from the package's verified checkout.
  git -C "$repo" diff --quiet "refs/tags/$DENDRA_REF" -- || { _rc=2; return; }
  local INSTALL="$repo/deploy/mainnet-miner/install.sh"
  case "$ROLE" in auto) seat=auto ;; judge) seat=on ;; miner) seat=off ;; esac
  local options=(--network mainnet --owner "$WALLET" --judge "$seat" --no-auto-update)
  [ -z "$GPUS" ] || options+=(--gpus "$GPUS")
  [ "$LIGHT" != 1 ] || options+=(--no-node)
  [ "$OWNER_SIGNS" != 1 ] || options+=(--owner-signs)
  hr_install --yes "${options[@]}"
}
search_word=visit
resume_status=1
prior="$(cat "$MARK" 2>/dev/null)" || prior=""
same_settings=0
if [ "$prior" = "$KEY" ] || hr_updated_settings; then same_settings=1; fi
if [ "$same_settings" = 1 ]; then
  resume_status=0
  hr_resume || resume_status=$?
fi
if [ "$resume_status" = 0 ]; then
  hr_say "resumed the miner installed earlier with these same settings and release tag."
elif [ "$resume_status" = 2 ]; then
  hr_say "the restart is degraded. Check the miner projects above."
else
  hr_say "installing (YES=1): $INSTALL --yes ${ARGS[*]}"
  # From here the clone and the kit change, whatever the outcome: the mark of the previous installation no longer
  # describes them (see the header), and it is written again only once this one is applied.
  rm -f "$MARK" "$RESULT"
  hr_apply
  search_word=installed
  case "$_rc" in
    0) : ;;
    3) if [ "$(hr_result)" = join_unmeasured ]; then
         hr_say "install.sh exited 3: the miner's containers run, and within the installer's bound it neither registered nor failed: not measured, not a failure. It keeps registering; its logs follow, and its status says where it stands: docker compose -p $PROJECT exec miner dendra-miner status --json"
       else
         hr_wait "install.sh exited 3 without starting the miner ($(_w="$(hr_result)"; printf '%s' "${_w:-no action recorded}")): whether this rig can join was not decided -- read its output above, fix the cause, then restart the miner. It is not retried on its own."
       fi ;;
    *) hr_wait "install.sh exited $_rc: read its output above, fix the cause, then restart the miner. It is not retried on its own." ;;
  esac
  printf '%s\n' "$KEY" > "$MARK.tmp" && mv -f "$MARK.tmp" "$MARK"
fi
if [ "$same_settings" = 1 ]; then
  hr_check_cards
  if [ "$resume_status" = 0 ] && [ "$prior" != "$KEY" ]; then
    printf '%s\n' "$KEY" > "$MARK.tmp" && mv -f "$MARK.tmp" "$MARK"
  fi
fi
hr_look
flock -u 9
if [ "$OWNER_SIGNS" = 1 ]; then
  hr_say "keys: back up the rig's operator key to keep operating the same miner after a reflash."
else
  hr_say "keys: back up each miner's key to keep control of its identity and stake after a reflash."
fi
hive_backup_hint "$KEYTOOL" "${DENDRA_BACKUP_DIR:-$CONF_HOME/backups}" "$GPUS"

# The logs of the miner's services only: a container of the web search that dies at once would end them all.
mapfile -t log_services < <(docker ps -a --filter "label=com.docker.compose.project=$PROJECT" --filter label=com.docker.compose.oneoff=False \
  --format '{{.Label "com.docker.compose.service"}}' 2>/dev/null | grep -vE '^(search-door|searcher|search-tool)?$' | sort -u)
docker compose -p "$PROJECT" logs -f --tail 100 "${log_services[@]}" 9>&- &
LOGS_PID=$!
hr_search "$search_word"
while kill -0 "$LOGS_PID" 2>/dev/null; do
  sleep 86400 &
  NAP_PID=$!
  wait -n
  if ! kill -0 "$LOGS_PID" 2>/dev/null; then
    kill "$NAP_PID" 2>/dev/null
    wait "$NAP_PID" 2>/dev/null
    break
  fi
  NAP_PID=""
  if flock -n 9; then
    search_word=""
    if [ "$(cat "$RUN_LOCK")" = "$$" ]; then hr_check_cards; hr_look; search_word=visit; fi
    flock -u 9
    [ -z "$search_word" ] || hr_search visit
  fi
done
NAP_PID=""
wait "$LOGS_PID"
_rc=$?
LOGS_PID=""
hr_say "the miner's logs ended (exit $_rc): its containers stopped. HiveOS starts this package again; to stop for good, stop the miner in HiveOS."
exit 1
