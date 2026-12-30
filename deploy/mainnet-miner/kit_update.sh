#!/usr/bin/env bash
# deploy/mainnet-miner/kit_update.sh -- the signed update of an installed mainnet kit, within bounds.
#
# It moves this clone to the newest release tag origin publishes and replays the
# installation this kit recorded, from the tree of that tag:
#   bash deploy/mainnet-miner/install.sh $DENDRA_INSTALL_ARGS --yes
# where DENDRA_INSTALL_ARGS is read from the kit's .env (<dir>/<chain id>/.env, the options of the run that
# installed it, written by deploy/mainnet-miner/install.sh). Every bound is a refusal, not a warning:
#   * the candidate is a tag vMAJOR.MINOR.PATCH that origin publishes (never a local tag, never a branch), an
#     annotated tag object that names itself and a commit;
#   * the tag carries an SSH signature that verifies with this clone's docker/RELEASE_SIGNERS, never with the file
#     the candidate ships, under git's own namespace, with gpg.program pointed at /bin/false; and that file is the
#     one the kit recorded (DENDRA_RELEASE_SIGNERS_SHA256);
#   * the candidate ships the same docker/RELEASE_SIGNERS. A rotation of the signing keys is not followed here: it
#     stays a gesture on the machine (install.sh --accept-new-signers, after comparing the fingerprints);
#   * its docker/CONSENSUS_EPOCH matches the checkout or the local node's confirmed governed migration. A
#     higher, unconfirmed epoch is skipped. Within an epoch its
#     docker/KIT_VERSION is higher;
#   * its VERSION file says what its gates say and names a committed source (40 hexadecimal digits);
#   * the plan is printed before anything moves, and the run is logged under the kit (kit-update.log);
#   * the tree the clone leaves is kept on the branch kit-before-update, and a marker (.kit-update.pending) is
#     written before the checkout and removed when the update is done or undone: a run that finds it finishes the
#     interrupted update (the installation replayed from the new tree) instead of reading a clone already on the new
#     tag as nothing to do;
#   * a failed miner replay within an epoch attempts to restore the previous tree. After a confirmed migration,
#     the successor stays checked out so the next run can finish its installation.
# Verified before use: the code that carries out the update after the move is the tag's. This file only selects,
# verifies and moves; the installation that follows is the install.sh of the verified tag, which verifies that same
# tag again, reads the recorded signers file and the signed revocations (revoke-<n> tags), pins the image the release
# signs and starts the kit. That installer refuses revoked tags.
# The first installation is never this file: it stays downloaded, read, run (deploy/install.sh).
#
# Every installation and every update schedules a daily visit (update-schedule.sh) and asks the scheduler for a test visit. An
# owner can remove the schedule (README.md, Updates): no release installs by itself then, and nothing puts the schedule back
# before the next installation. To update by hand:
#   bash deploy/mainnet-miner/kit_update.sh --plan    # print the plan
#   bash deploy/mainnet-miner/kit_update.sh           # apply it
# --cron records its visit in kit-update.last and appends to the kit's log. Use the same --dir as the installer if you changed it.
#
# A miner that runs before a visit runs after it, and one stopped in the app stays stopped when a release comes by itself. The
# installer fetches and checks everything while the old miner works, each wait has a limit, and a run that was cut is finished by
# the next pass of the schedule. A release that failed here is tried again after 1 hour, 6 hours, then 1, 2, 4 and 7 days, or at
# once when you type the update.
#
# Usage: bash deploy/mainnet-miner/kit_update.sh [--dir <dir>] [--network mainnet] [--plan | --cron | --due]
#   --check-cards   check the running mainnet card slots on the installed release only
#   --stop-updates  stop automatic updates until the next installation and keep maintenance running
#   --due           what the schedule runs between two daily visits: a visit that is late, or the test visit
#   --verify-schedule   ask the scheduler for a test visit, which changes nothing, and say what it found
#   --look          read whether a newer release is out and record it, for a rig that updates by its package
#   --rehearse      the part of the test visit that is a whole visit: --plan without a log, which ends with the step it reached
#   --dir      where the per-chain-id directories are (default $HOME/dendra-miner, as install.sh)
#   --network  the network of the kit (default mainnet): its chain id is read from deploy/networks/<network>.conf
# Exit codes: 0 completed, 1 update failed (see the log for recovery), 2 refused, 3 could not measure.
# Environment: GIT_* variables are dropped, so that git reads this clone and no other.
set -u
export LC_ALL=C
# Everything runs inside main, called on the last line: bash reads a script as it runs, and the checkout below
# replaces this very file with the tag's, so no line of it is read after the move.

RELEASE_TAG_RE='^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$'
# The alphabet of a recorded installation: install.sh writes DENDRA_INSTALL_ARGS on plain tokens. A line with any
# other character is refused rather than handed to a shell.
ARGS_RE='^[A-Za-z0-9 :/._~%?=+@,-]+$'
MODE=apply; DIR=""; NET=mainnet; LOG=""; PENDING=""; ENVF=""; DUE=0; LOOK=0; REHEARSE=0
# What the run is doing. A run that stops records it as the reason, a word and never the text of a log.
STEP=settings
# A visit waits for a run that holds the lock, the node watch above all, which starts in the same second.
LOCK_WAIT=900
# A jury seat lasts 180 blocks, about 15 minutes. The judge takes no new seat while a scheduled visit waits.
JURY_WAIT=180
# The slots whose miner ran before this run, and whether the miner of the first card, which holds the judge, is off.
MINERS_BEFORE=""; NO_MINER=0; CAN_RESTART=1; APP_MISSING=0; LOG_WRITER=""

# Only an evaluated candidate is named. Record the outcome while the update lock is held.
APP_RESULT=skipped; APP_CANDIDATE=""; LOOK_ID=""
# shellcheck disable=SC2329  # finish_update calls it, and finish_update runs from the EXIT trap
app_update_result(){
  local outcome="$APP_RESULT" reason="$STEP" f
  case "$1" in 0) [ "$outcome" = waiting ] || reason="" ;; 1) outcome=failed ;; 2) outcome=refused ;; *) outcome=unmeasured ;; esac
  f="$(mktemp "$CHAINDIR/.kit-update.result.XXXXXX")" || return 1
  { printf 'at=%s\nresult=%s\ncandidate=%s\n' "$(ts)" "$outcome" "$APP_CANDIDATE" > "$f" &&
    { [ -z "$LOOK_ID" ] || printf 'look=%s\n' "$LOOK_ID" >> "$f"; } &&
    { [ -z "$reason" ] || printf 'reason=%s\n' "$reason" >> "$f"; } &&
    mv -fT -- "$f" "$CHAINDIR/kit-update.result"; } || { rm -f -- "$f"; return 1; }
}

# --- the tries ---
# .kit-update.retry: the release that failed here, how many times, when it may be tried again and at which step it stopped.
# misses counts the visits in a row that did not end well, whatever the release.
retry_value(){ sed -n "s/^$1=//p" "$CHAINDIR/.kit-update.retry" 2>/dev/null | head -1; }
retry_count(){
  local n; n="$(retry_value "$1")"
  [[ $n =~ ^[0-9]{1,12}$ ]] || n=0
  printf '%s' "$((10#$n))"
}
write_retry(){ # <candidate> <attempts> <due> <reason> <misses>
  local f
  f="$(mktemp "$CHAINDIR/.kit-update.retry.XXXXXX")" || return 1
  { printf 'candidate=%s\nattempts=%s\ndue=%s\nreason=%s\nmisses=%s\n' "$@" > "$f" &&
    mv -fT -- "$f" "$CHAINDIR/.kit-update.retry"; } || { rm -f -- "$f"; return 1; }
}
# A try of a release can stop the miner twice, so the time to the next one grows.
count_failure(){
  local n=0 delay
  [ "$(retry_value candidate)" != "$CAND" ] || n="$(retry_count attempts)"
  n=$((n + 1))
  case "$n" in 1) delay=3600 ;; 2) delay=21600 ;; 3) delay=86400 ;; 4) delay=172800 ;; 5) delay=345600 ;; *) delay=604800 ;; esac
  write_retry "$CAND" "$n" "$(($(date -u +%s) + delay))" "$STEP" "$(retry_count misses)"
}
held_release(){ [ -n "${CAND:-}" ] && [ "$(retry_value candidate)" = "$CAND" ] && still_ahead "$(retry_count due)"; }
# plan_next_visit <exit code>: a visit that ended well leaves the next one to the daily hour, a quarter of an hour late at most.
# Any other comes back in minutes, then later and later.
# shellcheck disable=SC2329  # the exit trap calls it
plan_next_visit(){
  local misses delay=87300 left
  if [ "$1" = 0 ]; then
    if [ "$APP_RESULT" = updated ]; then rm -f -- "$CHAINDIR/.kit-update.retry"
    elif [ "$(retry_count misses)" != 0 ]; then
      write_retry "$(retry_value candidate)" "$(retry_count attempts)" "$(retry_count due)" "$(retry_value reason)" 0 || return 1
    fi
    # An update adds no miner. The cards that wait for one are looked at in ten minutes, once the release is confirmed.
    if [ "$APP_RESULT" = updated ] && [ -e "$CHAINDIR/.card-visit-due" ]; then delay=600; fi
    [ "$APP_RESULT" = waiting ] || { next_visit "$delay"; return; }
  fi
  if held_release && [ ! -e "$PENDING" ]; then
    left=$(($(retry_count due) - $(date -u +%s)))
    [ "$left" -ge "$delay" ] || delay="$left"
  else
    misses=$(($(retry_count misses) + 1))
    case "$misses" in 1|2) delay=600 ;; 3) delay=1800 ;; 4) delay=3600 ;; 5) delay=10800 ;; 6) delay=21600 ;; *) delay=86400 ;; esac
    write_retry "$(retry_value candidate)" "$(retry_count attempts)" "$(retry_count due)" "$(retry_value reason)" "$misses" || return 1
  fi
  next_visit "$delay"
}
# The web search comes last, once the result is recorded: it can download for minutes, so the locks are given back first. What
# happens to it changes neither the exit code nor the miner (search.sh). An update that ran away from its new kit brings none.
# shellcheck disable=SC2329  # finish_update calls it
bring_search(){
  local how=visit line
  # On HiveOS the package does it, once the miner's logs are on the screen.
  [ "$NET:${DENDRA_HIVEOS:-}" = mainnet: ] && [ -f "$KITDIR/search.sh" ] && [ ! -e "$PENDING" ] || return 0
  [ "$MODE:$APP_RESULT" != apply:updated ] || how=installed   # the miner typed this update
  exec 8>&- 9>&-
  while IFS= read -r line; do say "[kit-update] $line"; done < <(
    timeout -k 10 900 bash "$KITDIR/search.sh" "$CHAINDIR" "$how" </dev/null 2>&1)
}
# shellcheck disable=SC2329  # runs from the EXIT trap, whose command is a quoted string
finish_update(){
  local rc="$1"
  [ -z "$SIGNERS" ] || rm -f -- "$SIGNERS"
  if [ "$MODE" != plan ]; then
    release_jury || say "[kit-update] the miner is still draining. A job may be finishing. Check docker ps and run bash deploy/mainnet-miner/kit_update.sh again after it finishes."
    if [ "$MODE" != cards ]; then
      if [ "$rc" != 0 ] && [ "$CAN_RESTART" = 1 ] && ! start_left_containers "$KITDIR" "$MINERS_BEFORE"; then
        say "[kit-update] the miner does not run, and its container could not be started. The next visit tries again within minutes. Check docker ps -a and the end of $LOG."
      fi
      app_update_result "$rc" || echo "Could not record update result." >&2
      plan_next_visit "$rc" || echo "Could not record the next visit." >&2
      publish_visits || :
    fi
    case "$rc" in 0|2|3) bring_search || : ;; esac
    # The installer asked for a test visit. It is answered once this run has let go of its locks.
    if [ "$MODE:$APP_RESULT:$rc" = apply:updated:0 ] && [ "$NET" = mainnet ]; then
      exec 8>&- 9>&-
      WSL_DISTRO="$(kitval DENDRA_WSL_DISTRO)" verify_schedule "${DENDRA_SCHEDULE_WAIT_S:-150}" || :
    fi
  elif [ "${LOOK:-0}" = 1 ]; then
    end_visit "$rc"
  elif [ "$REHEARSE" = 1 ]; then printf 'step=%s\n' "$STEP"
  fi
  # The log is written by a process of its own: its last line is there before this visit is over.
  if [ -n "$LOG_WRITER" ]; then
    exec >&- 2>&-
    for _ in {1..100}; do kill -0 "$LOG_WRITER" 2>/dev/null || break; sleep 0.1; done
  fi
  exit "$rc"
}
ts(){ date -u +%FT%TZ 2>/dev/null; }
# The log is read away from the clone, and on Windows from PowerShell: an advised run of this file names the installed
# clone, its installation folder and the distribution that holds them, once they are known.
advised(){
  local text="$*" kit='bash deploy/mainnet-miner' here=''
  if [ -n "${KITDIR:-}" ] && [ -n "$DIR" ]; then
    here="$(wsl_host)bash $KITDIR"
    text="${text//"$kit/kit_update.sh --dir"/"$here/kit_update.sh --dir"}"
    text="${text//"$kit/kit_update.sh"/"$here/kit_update.sh --dir $DIR"}"
    text="${text//"$kit/install.sh"/"$here/install.sh"}"
  fi
  printf '%s' "$text"
}
# Jury diagnostics and missing tools can precede the schedule library.
early_log(){
  local LC_ALL=C line size
  line="$(ts) $1"
  ( umask 077
    [ ! -L "$LOG" ] && { [ ! -e "$LOG" ] || [ -f "$LOG" ]; } || exit 1
    exec 6>> "$LOG" || exit 1
    flock -x 6 && [ "$(stat -Lc %h /proc/self/fd/6)" = 1 ] || exit 1
    size="$(stat -Lc %s /proc/self/fd/6)" || exit 1
    if (( size + ${#line} >= 1048576 )); then : > /proc/self/fd/6 || exit 1; fi
    printf '%.1048575s\n' "$line" >&6 )
}
say(){
  local text; text="$(advised "$*")"
  if [ "$MODE" = cron ]; then printf '%s %s\n' "$(ts)" "$text"; return; fi
  [ "${LOOK:-0}" = 1 ] || printf '%s\n' "$text"
  [ -n "$LOG" ] || return 0
  if declare -F host_log >/dev/null && command -v python3 >/dev/null; then
    printf '%s %s\n' "$(ts)" "$text" | host_log "$LOG"
  else
    early_log "$text"
  fi
}
# On a Windows PC a command starts with wsl.exe, which PowerShell and the WSL shell both find. The installer recorded the
# distribution; before the settings are read, or when an older kit wrote them, WSL names its own.
wsl_host(){
  local distro=''
  [ ! -r "${ENVF:-}" ] || distro="$(kitval DENDRA_WSL_DISTRO)"
  distro="${distro:-${WSL_DISTRO_NAME:-}}"
  [[ ! $distro =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] || printf 'wsl.exe -d %s --exec ' "$distro"
}
# this_script <options>: this script again, the way it is typed on the machine.
this_script(){
  local path="${BASH_SOURCE[0]:-deploy/mainnet-miner/kit_update.sh}"
  [ -z "${KITDIR:-}" ] || path="$KITDIR/kit_update.sh"
  printf '%sbash %q' "$(wsl_host)" "$path"
  printf ' %q' "$@"
}
# An owner may remove the schedule. The kit says so when a person runs it, and leaves the schedule to the next installation.
missing_schedule(){
  say "[kit-update] the daily visit is not scheduled on this machine any more, so no update comes by itself. To schedule it again: $(wsl_host)bash -c 'bash $KITDIR/install.sh \$(sed -n s/^DENDRA_INSTALL_ARGS=//p $CHAINDIR/.env) --yes'"
}
update_help(){
  local check clone="" host
  host="$(wsl_host)"
  [[ ${REPO:-} =~ ^/[A-Za-z0-9._/-]+$ ]] && clone="-C $REPO "
  case "${1,,}" in
    *" lock"*|*locked*|*drain*|*jury*) check="A job or another update may still be running. Wait for it to finish. Run \`${host}docker ps\` and check the miner before retrying." ;;
    *signer*|*signature*|*revocation*) check="The release or signing keys may have changed. Run \`${host}git ${clone}status --short\` and compare the signers with the published fingerprints before retrying." ;;
    *"card"*|*hardware*) check="Check the driver with \`${host}nvidia-smi -L\` and reconnect any missing cards." ;;
    *"docker"*|*image*|*heartbeat*|*miner*running*) check="Docker may have stopped. Start it and run \`${host}docker ps -a\` to check the miner." ;;
    *"pending"*|*rollback*|*restore*) check="An update may have stopped halfway through. Run \`${host}git ${clone}status --short\` in the clone and restore any missing files from the verified release. Keep the pending record." ;;
    *"cannot save"*|*"could not record"*|*"could not create"*|*"could not be written"*) check="The drive may be full or read-only. Run \`${host}df -h\` and check space and write access." ;;
    *declaration*|*"tag"*|*checkout*|*clone*|*release*|*epoch*|*origin*|*tree*) check="A download may be incomplete or the release may have changed. Run \`${host}git ${clone}status --short\` and check the verified release in this clone." ;;
    *) check="Check the installation folder and network against the original installation. Run bash deploy/mainnet-miner/kit_update.sh --help for the options." ;;
  esac
  say "[kit-update] $check"
  say "[kit-update] Check the proposed release with \`$(this_script --plan --network "${NET:-mainnet}" --dir "${DIR:-${HOME:-~}/dendra-miner}")\`."
}
refuse(){ say "[kit-update] refused: $*"; update_help "$*"; say "[kit-update] nothing moved."; exit 2; }
unmeasured(){ say "[kit-update] not measured: $*"; update_help "$*"; say "[kit-update] nothing moved."; exit 3; }
failed(){ say "[kit-update] FAILED: $*"; update_help "$*"; exit 1; }
gate(){
  local value="${1%%$'\n'*}"
  value="${value%$'\r'}"
  [[ $value =~ ^[1-9][0-9]{0,8}$ ]] || return 1
  printf '%s' "$value"
}
kitval(){ tr -d '\r' < "$ENVF" | sed -n "s/^$1=//p" | head -1; }
# end_visit <exit code>: a scheduled visit that ends before the exit trap is set leaves its result and its next date too.
end_visit(){
  if [ "$LOOK" = 1 ]; then
    local misses=0
    if [ "$1" != 0 ] || [[ $APP_RESULT != current && $APP_RESULT != available ]]; then
      misses=$(($(retry_count misses) + 1))
    fi
    write_retry "$(retry_value candidate)" "$(retry_count attempts)" "$(retry_count due)" "$(retry_value reason)" "$misses" || :
    app_update_result "$1" || :
    publish_visits || :
    return
  fi
  [ "$MODE" = cron ] || return 0
  app_update_result "$1" || :
  if [ "$STEP" = lock ] && [ "$1" = 2 ]; then next_visit 600 || :; else plan_next_visit "$1" || :; fi
  publish_visits || :
}

# --- a checkout that was cut ---
# Git works in this clone under the update lock. A lock of its own that is that old was left by a git that did not end.
drop_git_locks(){ # <minutes>
  local dir
  dir="$(git -C "$REPO" rev-parse --absolute-git-dir 2>/dev/null)" && [ -d "$dir/refs" ] || return 0
  find "$dir/index.lock" "$dir/HEAD.lock" "$dir/packed-refs.lock" "$dir/refs" -name '*.lock' -type f -mmin "+$1" -delete 2>/dev/null || :
}
# part_of <file> <tree> <path> -> 0 when the file is what a checkout of that tree leaves: its content, the start of it, or the zeros
# that a power cut puts in the place of a content which had not reached the disk.
part_of(){
  local size
  if [ -L "$1" ]; then [ "$(readlink -- "$1")" = "$(git -C "$REPO" cat-file blob "$2:$3" 2>/dev/null)" ]; return; fi
  [ -f "$1" ] && size="$(stat -c %s -- "$1")" || return 1
  if git -C "$REPO" cat-file -e "$2:$3" 2>/dev/null && cmp -s <(git -C "$REPO" cat-file blob "$2:$3" | head -c "$size") "$1"; then return 0; fi
  [ "$(tr -d '\0' < "$1" | head -c 1 | wc -c)" = 0 ]
}
# repair_checkout <previous commit> <candidate commit>: a run cut inside git checkout leaves the files of two releases. The clone
# stays on the one HEAD names: the files that differ between the two are put back, and those that only the other one has go. It
# was clean when the marker was written, so a file that neither release explains is its owner's. That one stays as it is.
repair_checkout(){
  local head other path file moved=0
  local -A differs=()
  [[ $1 =~ ^[0-9a-f]{40,64}$ && $2 =~ ^[0-9a-f]{40,64}$ ]] || return 0
  head="$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)"
  case "$head" in "$1") other="$2" ;; "$2") other="$1" ;; *) return 0 ;; esac
  drop_git_locks 1
  while IFS= read -r -d '' path; do differs[$path]=1; done < <(git -C "$REPO" diff-tree -r -z --name-only --no-renames "$head" "$other")
  git -C "$REPO" read-tree "$head" 2>/dev/null || return 1
  git -C "$REPO" update-index -q --refresh >/dev/null 2>&1 || :
  while IFS= read -r -d '' path; do
    file="$REPO/$path"
    [ -n "${differs[$path]:-}" ] || continue
    if [ -e "$file" ] || [ -L "$file" ]; then part_of "$file" "$other" "$path" || part_of "$file" "$head" "$path" || continue; fi
    git -C "$REPO" checkout-index -q -f -- "$path" || return 1
    moved=$((moved + 1))
  done < <(git -C "$REPO" diff-files -z --name-only)
  while IFS= read -r -d '' path; do
    file="$REPO/$path"
    { [ -e "$file" ] || [ -L "$file" ]; } && [ ! "$PENDING" -nt "$file" ] && part_of "$file" "$other" "$path" || continue
    rm -f -- "$file" || return 1
    (cd "$REPO" && rmdir -p --ignore-fail-on-non-empty -- "$(dirname -- "$path")" 2>/dev/null) || :
    moved=$((moved + 1))
  done < <(git -C "$REPO" diff-tree -r -z --name-only --no-renames --diff-filter=A "$head" "$other")
  git -C "$REPO" update-index -q --refresh >/dev/null 2>&1 || :
  [ "$moved" = 0 ] || say "[kit-update] an earlier run was cut while git wrote the files of a release. $moved of them were put back."
}
# settle <path>: on the disk before what comes next. A power cut soon after a checkout leaves empty files otherwise.
settle(){ sync -f "$1" 2>/dev/null || :; }

# A connection that stalls must not hold the lock for ever.
net_git(){
  if command -v timeout >/dev/null 2>&1; then timeout -k 10 600 git "$@"; else git "$@"; fi
}

skip_stopped_windows_kit(){
  [ "$MODE" = cron ] && [ "$NET" = mainnet ] && [ "$RESUMING" = 0 ] &&
    { [ -n "$(kitval DENDRA_WSL_HOST_MOUNT)" ] || [ -n "$(kitval DENDRA_DOCKER_DESKTOP_MOUNT)" ]; } || return 0
  local running saved slot
  local -a cards=("") present=()
  source "$KITDIR/hardware-policy.sh"
  source "$KITDIR/card-slots.sh"
  running="$(running_kit_miners "$KITDIR")" || unmeasured "Docker could not read the running miners."
  if [ -z "$running" ] && ! compgen -G "$CHAINDIR/.card-slot-*.pending" >/dev/null; then
    say "[kit-update] the Windows miner is stopped; skipping the scheduled update. To resume, start the miner in Windows and check docker ps in WSL."
    exit 0
  fi
  saved="$(kitval DENDRA_SLOT_CARDS)"
  [ -n "$saved" ] || return 0
  [[ $saved =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || refuse "the recorded card list is unreadable."
  IFS=, read -ra cards <<< "$saved"
  [ "${#cards[@]}" -le 64 ] || refuse "the recorded card list has more than 64 slots."
  while read -r _ slot; do
    [ -n "$slot" ] || continue
    [ "$slot" -lt "${#cards[@]}" ] && [ -z "${present[$slot]:-}" ] || unmeasured "Docker reported an unexpected card slot."
    present[slot]=1
  done <<< "$running"
  for slot in "${!cards[@]}"; do
    slot_waiting "$CHAINDIR" "$slot" "${cards[slot]}" && continue
    if [ -z "${present[$slot]:-}" ]; then
      slot_confirmed_absent "${cards[slot]}" && continue
      say "[kit-update] Windows miner slot $slot is stopped; skipping the scheduled update. To resume, start the miner in Windows and check docker ps in WSL."
      exit 0
    fi
  done
}

# skip_stopped_kit: a miner stopped in the app or with control.sh stop stays stopped. When every miner of this kit is, a release
# waits until one works again, because its installation would replace them for nothing.
skip_stopped_kit(){
  local slot dir any=0
  [ "$MODE" = cron ] && [ "$RESUMING" = 0 ] || return 0
  while read -r slot dir; do
    if [ ! -e "$CHAINDIR/app/stopped-$slot" ]; then return 0; fi
    any=1
  done < <(kit_slots)
  [ "$any" = 1 ] || return 0
  dir="$(docker ps -q --filter "label=com.docker.compose.project.working_dir=$KITDIR" --filter label=com.docker.compose.service=miner \
    --filter label=com.docker.compose.oneoff=False)" || return 0
  [ -z "$dir" ] || return 0
  say "[kit-update] every miner of this kit was stopped in the app or with control.sh stop, so nothing is installed. The daily visit goes on once you start one."
  exit 0
}

# Read the running kit with its own CLI, including versions that predate this updater.
wait_for_jury(){
  case "${2:-}:,$(kitval COMPOSE_PROFILES)," in
    recheck:*|*,judge,*) ;;
    *)
      # An explicit opt-out supersedes a seat change interrupted by an older kit.
      case " $(kitval DENDRA_INSTALL_ARGS) " in *" --judge off "*|*" --judge no "*) return 0 ;; esac
      local prior recovery="$CHAINDIR/.judge-recheck.pending"
      [ -e "$recovery" ] || [ -L "$recovery" ] || return 0
      [[ ! -L "$recovery" && -f "$recovery" ]] && prior="$(cat "$recovery")" ||
        unmeasured "cannot read the pending judge change"
      case "$prior" in on) ;; off) return 0 ;; *) unmeasured "invalid pending judge change" ;; esac ;;
  esac
  local node rc ticket diagnostics line lock="$CHAINDIR/dendra-miner.conf.jury-lock"
  [[ ! -L "$lock" && ( ! -e "$lock" || -f "$lock" ) ]] || unmeasured "invalid judge update lock file"
  if ! [[ /proc/self/fd/8 -ef "$lock" ]]; then
    unset JURY_UPDATE_TICKET
    exec 8<>"$lock" || unmeasured "cannot open the judge update lock"
  fi
  flock -x -w 15 8 || unmeasured "the judge is still processing a declaration"
  ticket="${JURY_UPDATE_TICKET:-}"
  if [ -z "$ticket" ] || [ "$ticket" != "$(cat "$lock")" ]; then
    if ! ticket="$(cat /proc/sys/kernel/random/uuid)" || [ "${#ticket}" != 36 ] ||
       ! printf '%s\n' "$ticket" > "$lock"; then
      unmeasured "cannot identify the judge withdrawal"
    fi
  fi
  node="$(sed -n 's/^node=//p' "$CHAINDIR/dendra-miner.conf" | head -1)"
  [ -n "$node" ] || node="$(sed -n 's/^node=//p' "$REPO/deploy/networks/$NET.conf" | head -1)"
  # Capture the final reasons for the kit log. Keep the older judge's drain notice live on fd 3, or drop it when the
  # kit runs with its output closed: the wait itself must still run.
  rc=3 diagnostics=""
  if { : >&1; } 2>/dev/null; then exec 3>&1; else exec 3>/dev/null; fi
  {
    diagnostics="$(python3 - "$NET" "$CHAIN" "$node" "${1:-$JURY_WAIT}" "$ticket" "${JURY_IMAGE:-}" "$CHAINDIR/.jury-drain" <<'PY'
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import datetime, timezone
import io
import json
import os
import re
import secrets
import subprocess
import tarfile
import sys
import time

network, chain, node, seconds, ticket, image, marker = sys.argv[1:]
deadline = time.monotonic() + int(seconds)
reasons = {}

class DeadlineReached(Exception):
    pass

class CheckFailure(Exception):
    def __init__(self, result):
        super().__init__(result)
        self.result = result

def shown(value):
    return repr(value)[:160] if type(value) in (str, int, float, bool, type(None)) else type(value).__name__

def fields(value):
    return f"fields {repr(sorted(value))[:160]}" if isinstance(value, dict) else shown(value)

@contextmanager
def check(name, required, next_step, address=""):
    def fail(value, result=3):
        observed = f"{address} ({value})" if address else value
        # Record errors from concurrent committee reads even if another read stops the scan first.
        reasons[name] = f"read {observed}; required {required}. {next_step}."
        raise CheckFailure(result)

    try:
        yield fail
    except DeadlineReached:
        fail("no result before the deadline cut this attempt")
    except subprocess.TimeoutExpired as error:
        fail(f"no response (timed out after {error.timeout:g} seconds)")
    except subprocess.CalledProcessError as error:
        fail(f"Docker command exit {error.returncode}")
    except KeyError as error:
        fail(f"missing field {shown(error.args[0])}")
    except (OSError, ValueError, TypeError, AttributeError, subprocess.SubprocessError, tarfile.TarError) as error:
        fail(f"unreadable result ({type(error).__name__})")

def update_ticket():
    return check("update ticket", shown(ticket), "Let the judge acknowledge this update and retry")

def node_address():
    # RPC URLs can contain credentials. Show only the scheme and host with its port.
    scheme, sep, rest = node.partition("://")
    if not sep:
        scheme, rest = "", node
    at = rest.rfind("@")
    end = min([i for i in (rest.find(mark) for mark in "/?#") if i >= 0] or [len(rest)])
    # An "@" after a "/", "?" or "#" leaves no safe cut: either the credentials hold one of them unencoded or the
    # path does, and any part shown could be a secret.
    if at > end:
        return "a node address whose credentials cannot be told apart from its host (percent-encode them)"
    return shown((scheme + "://" if scheme else "") + rest[at + 1:end])

def docker(*args, missing=False, send=None, binary=False):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise DeadlineReached()
    try:
        r = subprocess.run(["docker", *args], input=send, capture_output=True, timeout=min(remaining, 15))
    except subprocess.TimeoutExpired:
        if remaining <= 15:
            raise DeadlineReached() from None
        raise
    if r.returncode:
        if missing and missing in r.stderr.decode(errors="replace"):
            return None
        raise subprocess.CalledProcessError(r.returncode, "docker")
    return r.stdout if binary else r.stdout.decode().strip()

# The drain request of the running miner, or None when there is none.
def drain_request(container):
    raw = docker("cp", container + ":/data/keys/drain", "-", binary=True, missing="Could not find the file")
    if raw is None:
        return None
    with tarfile.open(fileobj=io.BytesIO(raw)) as archive:
        entry = archive.getmember("drain")
        if (not entry.isfile() or entry.size != 64
                or not re.fullmatch(b"[a-f0-9]{64}", archive.extractfile(entry).read())):
            raise ValueError("unreadable drain request")
        return entry

# v1.0.0 and v1.0.1 cannot read the update lock and have no drain command. They do watch the drain file:
# they withdraw from new juries and finish the seats they hold. release_jury removes the request.
def ask_older_judge(container):
    global deadline
    mounts = json.loads(docker("inspect", "--format", "{{json .Mounts}}", container))
    if any(m["Destination"] == "/data/config/jury-lock" for m in mounts):
        with update_ticket() as fail:
            fail("no acknowledgement of the current ticket")
    if not image:
        sys.exit(4)
    volume, = [m["Name"] for m in mounts if m["Destination"] == "/data/keys" and m["Type"] == "volume"]
    # Removing the request takes the candidate's image, so fetch it before asking.
    started = time.monotonic()
    if subprocess.run(["docker", "image", "inspect", image], capture_output=True, timeout=15).returncode:
        subprocess.run(["docker", "pull", "-q", image], stdout=subprocess.DEVNULL, check=True, timeout=1800)
        deadline += time.monotonic() - started
        if drain_request(container):
            return
    request = secrets.token_hex(32)
    with open(marker + ".new", "w", opener=lambda p, f: os.open(p, f, 0o600)) as out:
        out.write(volume + " " + request + " " + image + "\n")
        out.flush()
        os.fsync(out.fileno())
    os.replace(marker + ".new", marker)
    body = io.BytesIO()
    with tarfile.open(fileobj=body, mode="w") as archive:
        entry = tarfile.TarInfo("drain")
        # The miner dates its answer in whole seconds, possibly within this one.
        entry.size, entry.mode, entry.uid, entry.gid, entry.mtime = 64, 0o644, 65532, 65532, int(time.time()) - 1
        archive.addfile(entry, io.BytesIO(request.encode()))
    docker("cp", "-", container + ":/data/keys", send=body.getvalue())
    with os.fdopen(3, "w", closefd=False) as notice:
        print("[kit-update] the installed judge was asked to leave the jury draw before the update.", file=notice)

# The height of the confirmed withdrawal, and the time the chain must have passed for it to count.
def withdrawal(judge, container):
    if "update_hold" in judge:
        with update_ticket() as fail:
            hold = judge["update_hold"]
            if hold["ticket"] != ticket:
                fail(shown(hold["ticket"]))
        return hold["height"], 0

    # Older judges acknowledge a drain in their status.
    # Check that the request still exists and predates the confirmed withdrawal.
    with check("older judge drain request", "a readable drain request for the running judge",
               "Check the miner container and use the kit installer if it needs to request a drain") as fail:
        entry = drain_request(container)
        if entry is None:
            ask_older_judge(container)
            fail("no drain request in the miner before this attempt")
    with check("older judge withdrawal", f"draining=True, state='not_declared', and a status time after {entry.mtime}",
               "Let the older judge finish withdrawing and retry") as fail:
        note = judge["judge_declaration"]
        if note["draining"] is not True or note["state"] != "not_declared" or entry.mtime >= note["at"]:
            fail(f"draining={shown(note.get('draining'))}, state={shown(note.get('state'))}, time={shown(note.get('at'))}")
    with check("older judge declaration", "sent='false' or unset", "Let the older judge confirm its withdrawal and retry") as fail:
        if note["sent"] == "false":
            return note["height"], 0
        if note["sent"] is not None:
            fail(f"sent={shown(note['sent'])}")
    # It read no declaration on the chain, so it sent nothing and names no height. A declaration it sent
    # before the drain may still be on its way: leave it a minute of blocks.
    return 1, note["at"] + 60

def check_jury():
    with check("miner container", "1 running miner container", "Start the installed miner and make sure only one container matches") as fail:
        container = docker("ps", "-q", "--filter", "label=com.docker.compose.project=dendra-miner-"+network,
                           "--filter", "label=com.docker.compose.service=miner",
                           "--filter", "label=com.docker.compose.oneoff=False")
        count = len(container.split())
        if count != 1:
            fail(f"{count} running containers")

    def read(*args, missing=False):
        raw = docker("exec", container, *args, missing=missing)
        return None if raw is None else json.loads(raw)

    with check("judge status", "readable judge status from the miner", "Check whether the miner is responding"):
        blocks = read("dendra-miner", "status", "--json")["blocks"]
        mid = blocks["identity"]["id"]
    with check("withdrawal height", "a positive withdrawal height", "Check the judge's withdrawal status and retry") as fail:
        withdrawn, settled = withdrawal(blocks["judge"], container)
        if type(withdrawn) is not int or withdrawn <= 0:
            fail(shown(withdrawn))
    with check("configured node address", "a node that answers dendrad status",
               "Check node= in dendra-miner.conf and retry", node_address()):
        status = read("dendrad", "status", "--node", node)
    with check("judge identity", "an identity starting with dm1", "Check the installed miner identity") as fail:
        if not isinstance(mid, str) or not mid.startswith("dm1"):
            fail(shown(mid))
    with check("chain id", shown(chain), "Point the miner at the expected chain and retry") as fail:
        network_read = status["node_info"]["network"]
        if network_read != chain:
            fail(shown(network_read))
    with check("node sync", "catching_up=False", "Wait for the node to finish syncing or check its status") as fail:
        sync = status["sync_info"]
        catching_up = sync["catching_up"]
        if catching_up is not False:
            fail(f"catching_up={shown(catching_up)}")
    with check("node height", f"at least {withdrawn}", "Wait for the node to reach the withdrawal height and retry") as fail:
        raw_height = sync["latest_block_height"]
        try:
            height = int(raw_height)
        except (ValueError, TypeError):
            fail(shown(raw_height))
        if height < withdrawn:
            fail(str(height))
    max_lag = 120
    with check("block time", f"within {max_lag} seconds of the host clock",
               "Check the host clock and the node's latest block") as fail:
        raw_stamp = sync["latest_block_time"]
        try:
            stamp = raw_stamp.replace("Z", "+00:00")
            # Python before 3.11 accepts microseconds but not CometBFT's nanoseconds.
            stamp = re.sub(r"[.]([0-9]+)", lambda match: "." + match[1][:6].ljust(6, "0"), stamp)
            block_time = datetime.fromisoformat(stamp)
            lag = (datetime.now(timezone.utc) - block_time).total_seconds()
        except (AttributeError, ValueError, TypeError):
            fail(shown(raw_stamp))
        if abs(lag) > max_lag:
            fail(f"{shown(raw_stamp)} (host clock minus block time: {lag:+.3f} seconds)")
    with check("earlier declaration", f"chain and host time both at least {settled} (Unix seconds)",
               "Wait for newer blocks and retry") as fail:
        tip_or_now = min(block_time.timestamp(), time.time())
        if tip_or_now < settled:
            fail(f"earliest chain or host time {tip_or_now:.3f} (Unix seconds)")
    flags = ["--output", "json", "--node", node, "--height", str(sync["latest_block_height"])]
    with check("on-chain judge declaration", "a readable declaration with declared=False",
               "Wait for the withdrawal to appear on chain and check the node's judge query") as fail:
        declaration = read("dendrad", "query", "jobs", "miner-judge", *flags, "--", mid)
        if not isinstance(declaration, dict) or set(declaration) - {"declared", "declared_height", "last_verdict_height", "missed_draws"}:
            fail(fields(declaration))
        if "declared" in declaration and type(declaration["declared"]) is not bool:
            fail(f"declared={shown(declaration['declared'])}")
        if declaration.get("declared", False) is not False:
            fail("declared=True", 2)

    def holds_job(job):
        state = job["state"].split("+")
        if "disputed" not in state or "resolved" in state:
            return False
        for kind in ([], ["--redo"]):
            with check("appeal committee" if kind else "audit committee", f"a readable committee for job {shown(job.get('job_id'))}",
                       "Check the node's audit committee query and retry") as fail:
                jury = read("dendrad", "query", "jobs", "audit-committee", *kind, *flags, "--", job["job_id"],
                            missing="rpc error: code = NotFound desc = no jury anchored for this job")
                if jury is None:
                    continue
                if not isinstance(jury, dict) or not jury or set(jury) - {"members", "anchored_height"}:
                    fail(fields(jury))
                members = jury["members"]
                if not isinstance(members, list) or not all(isinstance(m, str) for m in members):
                    fail(f"invalid members ({shown(members)})")
                if mid in members:
                    return True
        return False

    page = []
    seen = set()
    workers = 8
    with ThreadPoolExecutor(max_workers=workers) as pool:
        while True:
            with check("jobs page", "a jobs page with job or pagination fields", "Check the node's jobs query and retry") as fail:
                doc = read("dendrad", "query", "jobs", "list-job", "--page-limit", "500", *page, *flags)
                if not isinstance(doc, dict) or not doc or set(doc) - {"job", "pagination"}:
                    fail(fields(doc))
                rows = doc.get("job", [])
                if not isinstance(rows, list):
                    fail(f"invalid job list ({shown(rows)})")
                # Avoid starting every remaining query after finding an open seat.
                for start in range(0, len(rows), workers):
                    if any(pool.map(holds_job, rows[start:start + workers])):
                        with check("open jury seats", "0 open seats", "Let the judge finish its open seats and retry") as seat_failed:
                            seat_failed("at least 1 open seat (an audit or appeal seat is still open)", 2)
            with check("jobs page cursor", "an unused page key or the end of the list", "Check the node's jobs pagination and retry") as fail:
                key = doc.get("pagination", {}).get("next_key")
                if key is None or key == "":
                    return
                if not isinstance(key, str) or key in seen:
                    fail(shown(key))
            seen.add(key)
            page = ["--page-key", key]

result = 3
while time.monotonic() < deadline:
    try:
        check_jury()
    except CheckFailure as failure:
        # A failed read cannot clear a seat seen on an earlier attempt.
        result = min(result, failure.result)
    else:
        sys.exit(0)
    time.sleep(min(5, max(0, deadline - time.monotonic())))
for name, reason in reasons.items():
    print(f"[kit-update] {name}: {reason}")
if not reasons:
    print(f"[kit-update] jury wait: read {seconds} seconds for the wait; required time for at least one attempt. Retry the update.")
sys.exit(result)
PY
    )"
    rc=$?
  }
  exec 3>&-
  if [ -n "$diagnostics" ]; then
    while IFS= read -r line; do say "$line"; done <<< "$diagnostics"
  fi
  case "$rc" in
    0) export JURY_UPDATE_TICKET="$ticket"; return 0 ;;
    4) # Only an installer holds the verified image this takes, and it waits for the judge itself.
       if [ "${RESUMING:-0}" = 1 ] && [ "${phase:-}" != rollback ]; then return 0; fi
       # A rollback has no installer to ask it: the tree it returns to is the one this judge was installed from, so
       # replaying that installation leaves the running judge as it is. Failing here would end every pass with 3 and
       # leave the clone on the candidate for good.
       if [ "${ROLLING_BACK:-0}" = 1 ]; then
         say "[kit-update] the running judge predates this updater and cannot be held; the rollback goes on without."
         return 0
       fi
       unmeasured "older judge drain: read no installer image; required a verified image to request and release the drain. Run the kit installer." ;;
    2) STEP=judge_seat; refuse "the jury drain is still in progress" ;;
    *) # A rollback that waited on a judge it cannot read would leave a miner that does not run on the candidate.
       if [ "${ROLLING_BACK:-0}" = 1 ]; then
         say "[kit-update] the judge's withdrawal and seats could not be confirmed; the rollback goes on without."
         return 0
       fi
       unmeasured "the jury drain wait ended before all checks passed (exit $rc). The judge could not confirm it was safe to stop." ;;
  esac
}

# hold_judge: the miner of the first card holds the judge. When that one is off there is nothing to hold, and asking it would
# end every run here, with the other cards on the old release.
hold_judge(){
  local rc=0
  judge_miner_runs "$KITDIR" "$NET" || rc=$?
  NO_MINER=0
  if [ "$rc" = 1 ]; then
    NO_MINER=1
    say "[kit-update] the miner of the first card does not run, so no judge has to leave its juries first."
    return 0
  fi
  wait_for_jury
}

# release_jury -- let the judge declare itself again: remove the drain request wait_for_jury left in the keys
# volume, and no other. The miner's image has no shell, so the candidate's own exit --undrain removes it.
release_jury(){
  local marker="$CHAINDIR/.jury-drain" volume request image id found rc=1
  [ -e "$marker" ] || [ -L "$marker" ] || return 0
  if [ -L "$marker" ] || ! read -r volume request image < "$marker" ||
     ! [[ $volume =~ ^[A-Za-z0-9][A-Za-z0-9_.-]+$ && $request =~ ^[a-f0-9]{64}$ && $image =~ ^[A-Za-z0-9][A-Za-z0-9._/:@-]+$ ]]; then
    say "[kit-update] the record of the judge's withdrawal is unreadable: $marker"
    return 1
  fi
  id="$(docker create --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true -u 65532:65532 \
    --mount "type=volume,src=$volume,dst=/data/keys" --entrypoint /usr/local/bin/dendra-miner "$image" exit --undrain)" || return 1
  if found="$(set -o pipefail; docker cp "$id:/data/keys/drain" - 2>/dev/null | tar -xO 2>/dev/null)"; then
    # Another request is the operator's own.
    if [ "$found" != "$request" ] || docker start -a "$id" >/dev/null; then rc=0; fi
  else
    case "$(docker cp "$id:/data/keys/drain" - 2>&1 >/dev/null)" in *"Could not find the file"*) rc=0 ;; esac
  fi
  docker rm -f "$id" >/dev/null 2>&1
  [ "$rc" = 0 ] && rm -f -- "$marker"
}

# run_install -> the exit code of the recorded installation, from the tree the clone sits on now (output to the log).
run_install(){
  local rc bound=()
  # Bash waits for the installer before it stops: finish_update takes back the withdrawal the installer relies on.
  trap 'exit 143' TERM HUP
  # A cron run and an interrupted update recover the network settings from the installed kit.
  export DENDRA_P2P_PORT="${DENDRA_P2P_PORT:-$(kitval DENDRA_P2P_PORT)}"
  export DENDRA_LAN_PEERS="${DENDRA_LAN_PEERS:-$(kitval DENDRA_LAN_PEERS)}"
  export DENDRA_P2P_RELAY="${DENDRA_P2P_RELAY:-$(kitval DENDRA_P2P_RELAY)}"
  export DENDRA_WAN_PORT="${DENDRA_WAN_PORT:-$(kitval DENDRA_WAN_PORT)}"
  if [ "${rollback_network:-0}" = 1 ]; then
    export DENDRA_WINDOWS_PORT_FORWARD="$rollback_windows"
    export DENDRA_EXTERNAL_ADDRESS="$rollback_external"
  else
    export DENDRA_WINDOWS_PORT_FORWARD="${DENDRA_WINDOWS_PORT_FORWARD:-$(kitval DENDRA_WINDOWS_PORT_FORWARD)}"
    export DENDRA_EXTERNAL_ADDRESS="${DENDRA_EXTERNAL_ADDRESS:-$(kitval DENDRA_EXTERNAL_ADDRESS)}"
  fi
  if [ "$MODE" = cron ]; then
    # Each step of the installer has its own limit. This one ends a run that none of them caught.
    ! command -v timeout >/dev/null 2>&1 || bound=(timeout -k 120 43200)
    ( cd "$REPO" && DENDRA_KIT_UPDATE_CRON=1 "${bound[@]}" bash deploy/mainnet-miner/install.sh "$@" --yes ); rc=$?
  elif [ "${quiet_shared_visit:-0}" = 1 ]; then
    ( cd "$REPO" && bash deploy/mainnet-miner/install.sh "$@" --yes ); rc=$?
  else
    ( cd "$REPO" && bash deploy/mainnet-miner/install.sh "$@" --yes ) 2>&1 | host_log "$LOG" echo; rc=${PIPESTATUS[0]}
  fi
  return "$rc"
}

recheck_judge(){
  local retry="$CHAINDIR/.judge-recheck.retry" now attempts=0 due=0 extra="" delay tmp
  if [ "${1:-}" = retry-model ]; then retry="$CHAINDIR/.judge-model.retry"; fi
  now="$(date -u +%s)" && [[ $now =~ ^[1-9][0-9]{0,11}$ ]] || return 0
  if [ -e "$retry" ] || [ -L "$retry" ]; then
    if [[ -L "$retry" || ! -f "$retry" ]] || ! read -r attempts due extra < "$retry" ||
       ! [[ $attempts =~ ^[1-3]$ && $due =~ ^[1-9][0-9]{0,11}$ && -z $extra ]]; then
      say "[kit-update] cannot read the automatic judge retry schedule. Check file permissions with ls -ld $CHAINDIR and restore access."
      return 0
    fi
  fi
  ! still_ahead "$due" || return 0
  case "$attempts" in 0) attempts=1; delay=1 ;; 1) attempts=2; delay=2 ;; *) attempts=3; delay=7 ;; esac
  tmp="$(mktemp "$retry.XXXXXX")" || return 0
  if ! printf '%s %s\n' "$attempts" "$((now + delay * 86400))" > "$tmp" || ! mv -fT -- "$tmp" "$retry"; then
    rm -f -- "$tmp"
    say "[kit-update] cannot record the automatic judge retry schedule. Check df -h and restore write access."
    return 0
  fi
  if [ "${1:-}" = retry-model ]; then
    say "[kit-update] checking the disk before retrying the installed judge model initializer."
    DENDRA_KIT_RECHECK_JUDGE=retry-model run_install "${IWORDS[@]}" ||
      say "[kit-update] the judge model retry failed. Check df -h for space for the download. The next attempt is in $delay day(s)."
  elif DENDRA_KIT_RECHECK_JUDGE=1 run_install "${IWORDS[@]}"; then
    rm -f -- "$retry"
  else
    say "[kit-update] automatic judge attempt failed. The next attempt is in $delay day(s)."
  fi
  return 0
}

# A failed one-shot download leaves the GPU miner running. Start the same initializer
# with its installed pins and mounts, so that no miner or engine is replaced.
retry_judge_model(){
  local miner init state
  local -a scope=(--filter "label=com.docker.compose.project=dendra-miner-$installed_net"
                  --filter "label=com.docker.compose.project.working_dir=$KITDIR"
                  --filter "label=com.docker.compose.oneoff=False")
  miner="$(docker ps -q --no-trunc "${scope[@]}" --filter "label=com.docker.compose.service=miner")" || return 0
  [[ $miner =~ ^[a-f0-9]{64}$ ]] || return 0
  init="$(docker ps -aq --no-trunc "${scope[@]}" --filter "label=com.docker.compose.service=judge-model-init")" || return 0
  [[ $init =~ ^[a-f0-9]{64}$ ]] || return 0
  state="$(docker inspect --format '{{.State.Status}} {{.State.ExitCode}}' "$init")" || return 0
  case "$state" in
    'exited 0') rm -f -- "$CHAINDIR/.judge-model.retry" ;;
    'exited '*) if [[ ${state#* } =~ ^[1-9][0-9]{0,2}$ ]]; then recheck_judge retry-model; fi ;;
  esac
}

# kit_slots -> the slots that have a miner: "<slot> <settings folder>" for each. A card that is paused or was never set up has none.
kit_slots(){
  local cards slot dir
  local -a uuids=("")
  cards="$(kitval DENDRA_SLOT_CARDS)"
  [ -z "$cards" ] || IFS=, read -ra uuids <<< "$cards"
  for slot in "${!uuids[@]}"; do
    dir="$CHAINDIR"; [ "$slot" = 0 ] || dir="$dir/gpu/$slot"
    [ -f "$dir/.env" ] && [ ! -e "$dir/.card-slot-paused" ] || continue
    printf '%s %s\n' "$slot" "$dir"
  done
}
# slots_on <release> -> 0 when the settings of the kit and of every card name that release.
slots_on(){
  local slot dir
  grep -Fq "# Image of release $1," "$ENVF" || return 1
  while read -r slot dir; do
    grep -Fq "# Image of release $1," "$dir/.env" ||
      { say "[kit-update] the settings of card slot g$slot are not back on $1 yet."; return 1; }
  done < <(kit_slots)
}
# slots_report <probe> -> 0 when the miner of every slot reports on the image its settings name. One that its owner stopped in the
# app reports nothing: its container has to be the one of that image.
slots_report(){
  local slot dir suffix expected found
  while read -r slot dir; do
    suffix=""; [ "$slot" = 0 ] || suffix="-g$slot"
    expected="$(awk '/^DENDRA_MINER_GO_IMAGE=/{sub(/^[^=]*=/,""); sub(/\r$/,""); print; n++} END{if(n!=1)exit 1}' "$dir/.env")" || expected=""
    if [ -n "$expected" ] && [ -e "$CHAINDIR/app/stopped-$slot" ]; then
      found="$(docker ps -aq --filter "label=com.docker.compose.project=dendra-miner-$NET$suffix" \
        --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False)" && [ -n "$found" ] &&
        found="$(docker inspect --type container --format '{{.State.Status}} {{.Config.Image}} {{.State.StartedAt}}' "$found")" &&
        [[ $found == *" $expected "* ]] && continue
    elif [ -n "$expected" ] && timeout -k 2 300 bash -s -- "$KITDIR" "$NET$suffix" "$expected" <<< "$1"; then continue; fi
    say "[kit-update] the miner of slot g$slot has not reported on the expected image yet."
    return 1
  done < <(kit_slots)
}

rollback(){ # Record recovery and return failure after an unsuccessful installer replay.
  local rc code out probe rollback_windows rollback_external rollback_network=1 previous
  if [ "${CROSS_EPOCH:-0}" = 1 ]; then
    failed "$1. The node has already migrated. Keeping the signed successor checkout and the pending installer replay."
  fi
  say "[kit-update] $1: going back to kit-before-update ($HEAD_NOW)."
  # A rollback that goes on after a cut is the same try of the release.
  [ "${phase:-}" = rollback ] || count_failure || say "[kit-update] the failed release could not be recorded. Check df -h and write access in $CHAINDIR."
  STEP=rollback
  write_pending rollback || failed "the rollback could not be recorded in $PENDING."
  # After a cut the old miner is gone and the new one never started. Docker does not start it at boot. It works meanwhile.
  start_left_containers "$KITDIR" "$MINERS_BEFORE" || :
  # The candidate's installer gave the judge back when it ended, and a candidate judge that runs can take a seat before
  # the previous installation replaces it: hold it again for the whole rollback. The marker above stays
  # when a seat is open, so the next pass comes back here. The hold is best effort for a judge that cannot be read.
  ROLLING_BACK=1 hold_judge
  # The restored tag may predate the probe. Keep the current copy across checkout.
  probe="$(cat -- "$KITDIR/miner-ready.sh" 2>/dev/null)" || probe=""
  if ! out="$(
    if [ -n "$BRANCH_NOW" ]; then git -C "$REPO" checkout -q --no-overwrite-ignore -B "$BRANCH_NOW" "$HEAD_NOW"
    else git -C "$REPO" checkout -q --no-overwrite-ignore --detach "$HEAD_NOW"; fi 2>&1
  )"; then
    failed "the previous tree could not be checked out. The pending marker stays in place. Git said: $out"
  fi
  [ "$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)" = "$HEAD_NOW" ] ||
    failed "the previous checkout does not match $HEAD_NOW. The pending marker stays in place."
  settle "$REPO"
  say "[kit-update] the previous tree is back. Replaying the recorded installation from it."
  previous="$(git -C "$REPO" describe --exact-match --tags "$HEAD_NOW" 2>/dev/null | head -1)"
  # The previous installer asks for a running judge too. With none, it reads this word and goes on (wait_for_jury).
  if [ "$NO_MINER" = 1 ]; then ROLLING_BACK=1 run_install "${ORIGINAL_WORDS[@]}"; rc=$?
  else run_install "${ORIGINAL_WORDS[@]}"; rc=$?; fi
  code="$rc"
  # Its exit code covers more than the miners, the local app for one. The settings of each card name the release that wrote
  # them, and the heartbeats below say whether that release runs on all of them.
  if [ "$rc" != 0 ] && [ -n "$previous" ] && slots_on "$previous"; then
    say "[kit-update] the rollback installation exited $rc after it had written the settings of $previous. Its miners are checked."
    rc=0
  fi
  if [ "$rc" = 0 ]; then
    [ -n "$probe" ] && slots_report "$probe" ||
      failed "the restored miner did not report a fresh heartbeat for its image. The pending marker stays in place. Read $LOG."
    rm -f -- "$PENDING" || failed "the completed rollback marker could not be removed."
  else
    failed "the rollback installation exited $rc. The pending marker stays in place. Read $LOG."
  fi
  say "[kit-update] the rollback installation exited $code. The update to $CAND failed and was undone. Check docker ps -a and the installer failure in $LOG. Fix it and run bash deploy/mainnet-miner/kit_update.sh --plan to verify the next attempt."
  STEP="$(retry_value reason)"; STEP="${STEP:-start}"
  say "[kit-update] the miner runs on the previous release. The schedule tries $CAND again after $(date -u -d "@$(retry_count due)" +%FT%TZ 2>/dev/null)."
  exit 1
}

# A missing container is not proof of an installation. Check the directory and
# volumes before letting Compose create anything in the gap.
check_replay_slots(){
  local slot dir suffix project ids volume name found clone legacy=0 confirmed=0 saved
  # Early markers left the directory on the command line. Require the same
  # recorded options and a miner still attached to this clone.
  if [[ -z ${phase:-} && " $RERUN " != *" --dir "* ]]; then
    saved="$(kitval DENDRA_INSTALL_ARGS)"
    if [ "${saved% --no-auto-update}" = "$RERUN" ]; then
      legacy=1
      RERUN+=" --dir $DIR"
      IWORDS+=(--dir "$DIR")
      ORIGINAL_WORDS+=(--dir "$DIR")
    fi
  fi
  [[ " $RERUN " == *" --dir $DIR "* && ${RERUN#*--dir } != *" --dir "* &&
     " $RERUN " == *" --network $NET "* && ${RERUN#*--network } != *" --network "* ]] ||
    refuse "the pending options do not name $DIR and $NET once each. Check --dir and --network against the original installation."
  clone="$(kitval DENDRA_KIT_DIR)"
  # Before v1.0.8 the app alone recorded the absolute path of the clone.
  if [ -z "$clone" ] && [ -f "$CHAINDIR/app/kit-clone" ] && [ ! -L "$CHAINDIR/app/kit-clone" ]; then
    clone="$(cat "$CHAINDIR/app/kit-clone")/deploy/mainnet-miner"
  fi
  while read -r slot dir; do
    suffix=""; [ "$slot" = 0 ] || suffix="-g$slot"
    project="dendra-miner-$NET$suffix"
    # Older kits have only the container label to identify the clone.
    found="$(docker ps -aq --filter "label=com.docker.compose.project=$project" \
      --filter "label=com.docker.compose.project.working_dir=$KITDIR" --filter label=com.docker.compose.service=miner)" ||
      unmeasured "Docker could not confirm the clone of $project. Check docker ps -a and retry."
    [[ $clone = "$KITDIR" || ( -z $clone && -n $found ) ]] ||
      refuse "the recorded clone is ${clone:-missing}, expected $KITDIR. Run the update from the original clone."
    if [ "$legacy" = 1 ] && [ -z "$found" ]; then confirmed=0; break; fi
    [ "$slot" != 0 ] || confirmed=1
    [ -z "$found" ] || continue
    ids="$(docker ps -aq --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=miner)" ||
      unmeasured "Docker could not list $project. Check docker ps -a and retry."
    [ -z "$ids" ] || refuse "$project has containers outside $KITDIR. Check docker ps -a before retrying."
    for name in keys state; do
      volume="dendra-$NET$suffix-miner-$name"
      found="$(docker volume inspect -f '{{.Name}}' "$volume")" && [ "$found" = "$volume" ] ||
        refuse "Docker did not confirm $volume. Restore that volume from the original installation before retrying."
    done
    export DENDRA_RECOVER_SLOTS="${DENDRA_RECOVER_SLOTS:-} $slot "
  done < <(kit_slots)
  [ "$legacy" = 0 ] || [ "$confirmed" = 1 ] || unmeasured "The older marker lacks --dir and Docker could not confirm all miners in $KITDIR. Check docker ps -a and retry."
}

# app_missing_on <commit> -> 0 when the app did not come back on that tree (install.sh records it).
app_missing_on(){ [ "$NET" = mainnet ] && [ -n "$1" ] && grep -Fqxs "$1" "$CHAINDIR/.kit-update.app"; }
# retry_app: the miners work and are left alone. It holds back nothing: the visit goes on, whatever the app does.
retry_app(){
  app_missing_on "$HEAD_NOW" || return 0
  say "[kit-update] the miner app did not come back on ${TAG_NOW:-this release}. Trying it again."
  DENDRA_APP_REPAIR="$HEAD_NOW" run_install "${IWORDS[@]}" || :
  ! app_missing_on "$HEAD_NOW" || APP_MISSING=1
}
# nothing_newer: the end of a visit that found no newer release.
nothing_newer(){
  [ "$APP_MISSING" = 1 ] || exit 0
  STEP=start
  failed "The app did not return on ${TAG_NOW:-this release}. Check port 47860 and the app service. The next visit tries it again."
}

# replay <candidate> -- the clone sits on the candidate: the recorded installation is replayed from its tree.
replay(){
  local rc
  STEP=start
  run_install "${IWORDS[@]}"; rc=$?
  say "[kit-update] the recorded installation exited $rc."
  if [ "$rc" = 75 ] && app_missing_on "${CAND_COMMIT:-}"; then
    # The release is in place and its miners report. A marker kept for the app would hold back every later release.
    rm -f -- "$PENDING" || failed "the completed update marker could not be removed."
    STEP=start
    failed "The app did not return on $CAND. Check port 47860 and the app service. The next visit tries it again."
  fi
  case "$rc" in
    0) rm -f -- "$PENDING" || failed "the completed update marker could not be removed."; APP_RESULT=updated; say "[kit-update] updated to $CAND. Done."; exit 0 ;;
    75) STEP=judge_seat; say "[kit-update] the installer deferred this update. The marker stays for the next run. Wait for active jobs to finish and check \`bash deploy/mainnet-miner/kit_update.sh --plan\`."; exit 3 ;;
    2) rollback "the installation refused on the new tree (exit 2)" ;;
    *) rollback "the installation failed on the new tree (exit $rc)" ;;
  esac
}

verify_candidate(){
  local a e epoch tmp tag_object cand_hdr sig_fmt why d='-----'
  STEP=release
  tag_object="$(git -C "$REPO" rev-parse -q --verify "refs/tags/$CAND" 2>/dev/null)" || refuse "the tag object of $CAND cannot be read."
  [ "$(git -C "$REPO" cat-file -t "$tag_object" 2>/dev/null)" = tag ] || refuse "$CAND is not an annotated tag: it carries no signature to verify."
  # The tag object must name itself and a commit: a signature covers the header, not the name a forge publishes it
  # under, so the signed object of an older release republished under a newer name would otherwise pass.
  cand_hdr="$(git -C "$REPO" cat-file tag "$tag_object" 2>/dev/null | tr -d '\r' | awk 'NF == 0 { exit } $1 == "tag" || $1 == "type" { print $1 "=" $2 }')"
  { printf '%s\n' "$cand_hdr" | grep -xF -- "tag=$CAND" >/dev/null && printf '%s\n' "$cand_hdr" | grep -xF -- "type=commit" >/dev/null; } \
    || refuse "the tag object published as $CAND does not name itself as a release tag of a commit (its header: $(printf '%s' "$cand_hdr" | tr '\n' ' ')): the signed object of another release under a newer name is not followed."
  CAND_COMMIT="$(git -C "$REPO" rev-parse -q --verify "$tag_object^{commit}" 2>/dev/null)"
  [ -n "$CAND_COMMIT" ] || refuse "the commit of $CAND cannot be read."
  if [ "$RESUMING" = 1 ]; then
    [ "$CAND_COMMIT" = "$resume_commit" ] || refuse "$CAND no longer names the recorded candidate commit."
  elif [ "$CAND_COMMIT" = "$HEAD_NOW" ]; then
    STEP=cards
    maintain_cards || failed "The card check did not finish. Check nvidia-smi -L and run bash deploy/mainnet-miner/kit_update.sh again."
    say "[kit-update] this clone already carries the tree of $CAND: nothing to do."
    exit 0
  fi
  epoch="$(gate "$(git -C "$REPO" show "$CAND_COMMIT:docker/CONSENSUS_EPOCH" 2>/dev/null)")"
  [ "$epoch" = "$EPOCH_NOW" ] || refuse "$CAND does not carry the previous kit's consensus epoch ($EPOCH_NOW)."
  KIT_CAND="$(gate "$(git -C "$REPO" show "$CAND_COMMIT:docker/KIT_VERSION" 2>/dev/null)")"
  [ -n "$KIT_CAND" ] || refuse "the docker/KIT_VERSION of $CAND cannot be read from its tree."
  if [ "$KIT_CAND" -lt "$KIT_NOW" ] || { [ "$KIT_CAND" = "$KIT_NOW" ] && [ "$CROSS_EPOCH" = 0 ]; }; then
    [ "$RESUMING" = 0 ] || refuse "$CAND does not carry a newer kit than the previous checkout (kit $KIT_NOW)."
    maintain_cards || failed "The card check did not finish. Check nvidia-smi -L and run bash deploy/mainnet-miner/kit_update.sh again."
    say "[kit-update] the newest release $CAND carries no newer kit than this clone (kit $KIT_NOW): nothing newer to move to."; exit 0
  fi
  # The candidate's VERSION: its own account of its gates and of the commit it was generated from.
  tmp="$(git -C "$REPO" show "$CAND_COMMIT:VERSION" 2>/dev/null | tr -d '\r')"
  [ -n "$tmp" ] || refuse "$CAND carries no VERSION file: not a tree the generator published."
  a="$(printf '%s\n' "$tmp" | sed -n 's/^kit_version=//p' | head -1 | tr -dc 0-9)"
  e="$(printf '%s\n' "$tmp" | sed -n 's/^consensus_epoch=//p' | head -1 | tr -dc 0-9)"
  V_SRC="$(printf '%s\n' "$tmp" | sed -n 's/^source_commit=//p' | head -1)"
  [ "$a" = "$KIT_CAND" ] && [ "$e" = "$EPOCH_NOW" ] || refuse "the VERSION of $CAND (kit_version=${a:-?} consensus_epoch=${e:-?}) disagrees with its gates (kit_version=$KIT_CAND consensus_epoch=$EPOCH_NOW): not a tree the generator certified."
  if [ "${#V_SRC}" != 40 ] || [ -n "$(printf '%s' "$V_SRC" | tr -d '0-9a-f')" ]; then
    refuse "the VERSION of $CAND names no committed source (source_commit=${V_SRC:-absent}; the generator writes the 40 hexadecimal digits of a commit): refused even under a good signature."
  fi
  # The signature, with this clone's file and nothing else: the block must be an SSH one, and git verifies with
  # gpg.program pointed at /bin/false, so a tag signed with gpg (checked by git against this host's keyring, where
  # docker/RELEASE_SIGNERS counts for nothing) fails.
  sig_fmt="$(git -C "$REPO" cat-file tag "$tag_object" 2>/dev/null | grep "^${d}BEGIN " | tail -1)"
  [ "$sig_fmt" = "${d}BEGIN SSH SIGNATURE${d}" ] || refuse "the tag $CAND carries ${sig_fmt:-no signature block}: the project signs its releases with an SSH key named in docker/RELEASE_SIGNERS, and nothing else is verified."
  why="$(git -C "$REPO" -c gpg.program=/bin/false -c gpg.ssh.allowedSignersFile="$SIGNERS" verify-tag "$tag_object" 2>&1)" \
    || refuse "the tag $CAND does not verify with this clone's docker/RELEASE_SIGNERS. git said: $(printf '%s' "$why" | head -3 | tr '\n' ' ')"
  VKEY="$(printf '%s' "$why" | grep -o 'SHA256:[A-Za-z0-9+/=]*' | head -1)"
  git -C "$REPO" cat-file -e "$CAND_COMMIT:docker/RELEASE_SIGNERS" 2>/dev/null || refuse "$CAND carries no docker/RELEASE_SIGNERS."
  tmp="$(set -o pipefail; git -C "$REPO" show "$CAND_COMMIT:docker/RELEASE_SIGNERS" 2>/dev/null | sha256sum | cut -d' ' -f1)" || refuse "the signers of $CAND could not be read."
  [ "$tmp" = "$SIG_SHA" ] || refuse "the docker/RELEASE_SIGNERS of $CAND (sha256 $tmp) is not the file this kit recorded ($SIG_SHA): a change of signing keys is not followed by itself. Compare the fingerprints with the ones the project announced. Only if they match, run by hand: git checkout --detach refs/tags/$CAND, then bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --accept-new-signers --yes."
  git -C "$REPO" cat-file -e "$CAND_COMMIT:deploy/mainnet-miner/install.sh" 2>/dev/null || refuse "$CAND carries no deploy/mainnet-miner/install.sh: the installation could not be replayed from its tree."

  # Both candidate and rollback probes run on the host. Check the cron PATH before
  # recording a transaction or replaying one that was interrupted.
  if [ "$MODE" != plan ]; then
    STEP=tools
    command -v timeout >/dev/null || unmeasured "The timeout command is missing. Install coreutils and check timeout --version before updating the miner."
    python3 -IB -c 'from time import time_ns; import calendar, datetime, json, re' 2>/dev/null ||
      unmeasured "install python3 (3.7 or later) on the updater PATH to check the miner after an update."
  fi
}

# <what is written with the marker> -> the slots whose miner runs now, which a cut run gives back to the next one.
note_miners(){
  local rows
  MINERS_BEFORE=""
  rows="$(docker ps --filter "label=com.docker.compose.project.working_dir=$KITDIR" --filter label=com.docker.compose.service=miner \
    --filter label=com.docker.compose.oneoff=False --format '{{.Label "com.docker.compose.project"}}' 2>/dev/null)" || return 0
  # Record older projects too so the update can account for every running slot.
  MINERS_BEFORE="$(sed -nE 's/^dendra-miner-(mainnet|testnet)$/0/p; s/^dendra-miner-(mainnet|testnet)-g([0-9]{1,2})$/\2/p' <<< "$rows" | sort -nu | tr '\n' ' ')"
  MINERS_BEFORE="${MINERS_BEFORE% }"
}

pending_value(){ sed -n "s/^$1=//p" <<< "$pending" | head -1; }

write_pending(){
  local tmp saved windows external
  if [ "$1" = rollback ]; then
    saved="$(awk '/^(windows_port_forward|external_address)=/ {print}' "$PENDING")" || return 1
  fi
  if [ -n "${saved:-}" ]; then
    [[ $saved == windows_port_forward=*$'\n'external_address=* ]] || return 1
    windows="${saved%%$'\n'*}"; windows="${windows#*=}"
    external="${saved#*$'\n'}"; external="${external#*=}"
    [[ $external != *$'\n'* ]] || return 1
  else
    windows="$(set -o pipefail; kitval DENDRA_WINDOWS_PORT_FORWARD)" || return 1
    external="$(set -o pipefail; kitval DENDRA_EXTERNAL_ADDRESS)" || return 1
  fi
  tmp="$(mktemp "$CHAINDIR/.kit-update.XXXXXX")" || return 1
  if ! printf 'candidate=%s\ncandidate_commit=%s\nfrom=%s\nbranch=%s\noriginal_args=%s\nphase=%s\nwritten=%s\nwindows_port_forward=%s\nexternal_address=%s\nminers=%s\n' \
    "$CAND" "$CAND_COMMIT" "$HEAD_NOW" "$BRANCH_NOW" "$RERUN" "$1" "$(ts)" "$windows" "$external" "$MINERS_BEFORE" > "$tmp" ||
    ! mv -fT -- "$tmp" "$PENDING"; then
    rm -f -- "$tmp"
    return 1
  fi
  if [ "$1" = rollback ]; then
    rollback_windows="$windows"
    rollback_external="$external"
  fi
}

# Compare the recorded bindings with one complete inventory. A failed read changes no slot.
maintain_cards(){
  local rc=0
  if [ -d "$CHAINDIR/.model-repair.pending" ]; then repair_work_model || return 1; fi
  (reconcile_card_slots) || rc=$?
  repair_work_model || return 1
  return "$rc"
}

reconcile_card_slots(){
  local cards rows uuid mb slot dir project discovery agreed changed=0 primary=0 busy_reason="" busy_detail=""
  local -a slots=()
  local -A present=() recorded=()
  [ "$NET" = mainnet ] && [ "$MODE" != plan ] && [ -n "$TAG_NOW" ] || return 0
  rm -f -- "$CHAINDIR/.card-visit-due"
  cards="$(kitval DENDRA_SLOT_CARDS)"
  discovery="$(kitval DENDRA_SLOT_DISCOVERY)"
  [ "$(kitval DENDRA_GPU)" = on ] || [ "$discovery" = all ] || return 0
  agreed="$(recorded_card_agreement "$ENVF")" || return 1
  if [ -n "$cards" ]; then
    [[ $cards =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || return 1
    IFS=, read -ra slots <<< "$cards"
    [ "${#slots[@]}" -le 64 ] || return 1
  fi
  rows="$(kit_card_memory "" partial)" || { say "Card discovery is waiting for a readable NVIDIA inventory. Check the driver with nvidia-smi -L and retry when all cards appear."; return 0; }
  while read -r _ uuid mb; do
    [ -n "$uuid" ] || continue
    present[$uuid]="$mb"
  done <<< "$rows"
  if [ "$agreed" != all ] && { [ -n "$cards" ] || [ "${#present[@]}" -gt 1 ]; } &&
     ! grep -Eq '^[[:space:]]*owner[[:space:]]*=' "$CHAINDIR/dendra-miner.conf" 2>/dev/null; then
    # The offer comes once for the same cards. Until the owner says yes, no visit adds a miner.
    offer_cards "$ENVF" "$cards" "$(cards_without_miner "$rows" "$cards")" once
    [ -n "$cards" ] || return 0
  else rm -f -- "$CHAINDIR/.cards-offered"; fi
  if [ -z "$cards" ]; then
    [ "${#present[@]}" -gt 1 ] || return 0
    # The installer withdraws the shared judge after migration preflight succeeds.
    changed=1
  fi
  for slot in "${!slots[@]}"; do
    uuid="${slots[slot]}"
    [ -z "${recorded[$uuid]:-}" ] || return 1
    recorded[$uuid]=1
    dir="$CHAINDIR"; [ "$slot" = 0 ] || dir="$dir/gpu/$slot"
    project="dendra-miner-mainnet"
    [ "$slot" = 0 ] || project="$project-g$slot"
    if [ -z "${present[$uuid]:-}" ]; then
      if [ ! -f "$dir/.card-slot-paused" ] || [ -f "$CHAINDIR/.card-slot-$slot.pending" ]; then
        changed=1
        [ "$slot" != 0 ] || primary=1
      fi
    elif slot_waiting "$CHAINDIR" "$slot" "$uuid" || [ ! -f "$dir/.env" ]; then
      changed=1
      [ "$slot" != 0 ] || primary=1
    elif card_engine_failed "$project" "$uuid"; then
      changed=1
      [ "$slot" != 0 ] || primary=1
    fi
  done
  if [ "$discovery" = all ]; then
    [ "$agreed" != all ] || hold_card_exchange "$CHAINDIR" "$cards" "$rows" visit
    for uuid in "${!present[@]}"; do
      [ -z "${recorded[$uuid]:-}" ] || continue
      if [ "${present[$uuid]}" = '?' ]; then say "Card $uuid is waiting for a memory reading. Check the driver with nvidia-smi and retry when memory is shown."
      elif kit_model_for_mb "${present[$uuid]}" >/dev/null; then
        [ "$agreed" = all ] || continue
        if [[ " ${DENDRA_CARD_HOLD:-} " == *" $uuid "* ]]; then continue
        elif card_busy "$uuid"; then say "Card $uuid is waiting because $busy_reason ($busy_detail). The next daily visit looks at it again."
        else changed=1; fi
      else say "Card $uuid has no supported model at ${present[$uuid]} MiB and will be left out. A work card needs at least $(kit_smallest_card_mb) MiB total. Check the installed cards with nvidia-smi."; fi
    done
  fi
  [ "$changed" = 1 ] || return 0
  [ "$primary" = 0 ] || wait_for_jury || return 1
  if [ -z "$cards" ]; then
    local reason="$CHAINDIR/.card-layout-reason" before="" after="" report rc=0 quiet_shared_visit=1
    [ ! -f "$reason" ] || before="$(cat -- "$reason")"
    report="$(set -o pipefail; DENDRA_CARD_VISIT=1 DENDRA_CARD_INVENTORY="$rows" run_install "${IWORDS[@]}" 2>&1 | tail -c 8192)" || rc=$?
    if [ "$rc" != 0 ]; then say "$report"; return "$rc"; fi
    if [ -f "$reason" ]; then
      after="$(cat -- "$reason")" || return 1
      [ "$after" = "$before" ] || say "Keeping the shared layout because $after."
    elif [ -n "$(kitval DENDRA_SLOT_CARDS)" ]; then say "The shared miner moved to card slots."; fi
    return 0
  fi
  DENDRA_CARD_VISIT=1 DENDRA_CARD_INVENTORY="$rows" run_install "${IWORDS[@]}"
}

# Replay the same signed installer only when a slot differs. The marker survives
# both file replacements and the model pull, including a stop between them.
repair_work_model(){
  local cards rows uuid mb dir model slot project image inventory_seen="" repair=0 marker="$CHAINDIR/.model-repair.pending"
  local -a slots=("")
  local -A memory=()
  [ "$NET" = mainnet ] && [ "$MODE" != plan ] && [ -n "$TAG_NOW" ] || return 0
  [ "$(kitval DENDRA_GPU)" = on ] || return 0
  cards="$(kitval DENDRA_SLOT_CARDS)"
  if [ -n "$cards" ]; then
    [[ $cards =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || return 1
    IFS=, read -ra slots <<< "$cards"
    [ "${#slots[@]}" -le 64 ] || return 1
  fi
  rows="$(kit_card_memory "" partial)" || { say "[kit-update] Card memory is unread. Check the driver with nvidia-smi -L. When the card appears, run \`bash deploy/mainnet-miner/kit_update.sh --dir ${DIR:-~/dendra-miner}\`."; [ ! -d "$marker" ]; return; }
  while read -r _ uuid mb; do
    [ -n "$uuid" ] || continue
    memory[$uuid]="$mb"
    inventory_seen=present
  done <<< "$rows"
  for slot in "${!slots[@]}"; do
    uuid="${slots[slot]}"; dir="$CHAINDIR"; mb="$inventory_seen"
    [ "$slot" = 0 ] || dir="$CHAINDIR/gpu/$slot"
    if [ -n "$uuid" ]; then
      [ ! -f "$dir/.card-slot-paused" ] || continue
      [ "$(sed -n 's/^DENDRA_GPU_UUID=//p' "$dir/.env")" = "$uuid" ] || return 1
      mb="${memory[$uuid]:-}"
    fi
    if [ -z "$mb" ]; then
      say "[kit-update] No supported card was read for slot $slot. Check the driver with nvidia-smi -L. When the card appears, run \`bash deploy/mainnet-miner/kit_update.sh --dir ${DIR:-~/dendra-miner}\`."
      [ ! -d "$marker" ] || return 1
      continue
    fi
    project=dendra-miner-mainnet
    [ "$slot" = 0 ] || project="$project-g$slot"
    if ! image="$(kit_running_image "$KITDIR" "$project")"; then
      say "[kit-update] Cannot identify the miner image for slot $slot. Docker may be stopped. Run docker ps -a and check for the miner. The next visit will check the model again."
      [ ! -e "$marker" ]; return
    fi
    local conf_model init_model retained="" paused=""
    [ ! -f "$dir/.work-model-paused" ] || paused=paused
    conf_model="$(sed -n 's/^models=//p' "$dir/dendra-miner.conf")"
    init_model="$(sed -n 's/^DENDRA_MODEL_ID=//p' "$dir/.env")"
    [ "$conf_model" != "$init_model" ] || retained="$conf_model"
    model="$(kit_work_model "$KITDIR" "$project" "$image" "$uuid" 0 "$rows" "$retained" "$paused" "$dir" "$(kitval DENDRA_WSL_DISTRO)" "" yes)" || return 1
    if [ "$model" = unread ]; then
      say "[kit-update] Slot $slot needs a verified card reading. Check the driver with nvidia-smi and retry when memory is shown."
      continue
    fi
    if [ "$model" = insufficient ]; then
      if [ -z "$paused" ]; then
        local pause
        pause="$(mktemp "$dir/.work-model-paused.XXXXXX")" &&
          printf 'insufficient\n' > "$pause" && mv -fT -- "$pause" "$dir/.work-model-paused" || return 1
      fi
      say "[kit-update] Work is paused on slot $slot. Close games or other programs using card memory. Run bash deploy/mainnet-miner/kit_update.sh --dir ${DIR:-~/dendra-miner} to measure again and check that the model starts."
      continue
    fi
    if [ "$conf_model" != "$model" ] || [ "$init_model" != "$model" ] || [ -e "$dir/.work-model-paused" ]; then
      say "[kit-update] Slot $slot will use $(kit_model_name "$model")."
      repair=1
    fi
  done
  [ "$repair" = 1 ] || [ -d "$marker" ] || return 0
  wait_for_jury || return 1
  local staged="$marker" name active saved snapshot_file
  local operator_fields='/^[[:space:]]*(export[[:space:]]+)?(wallet|owner|stake_max|auto_stake|DENDRA_INSTALL_ARGS|DENDRA_NOTICES|DENDRA_MINER_ALERT_URL|DENDRA_(ENGINE|JUDGE)_(PARALLEL_SLOTS|KV_CACHE_TYPE)|DENDRA_JUDGE_ALLOWLIST|DENDRA_DISCOVER_ADDRESS|DENDRA_TUNING_APPLY)[[:space:]]*[=:]/'
  if [ ! -e "$marker" ]; then
    staged="$(mktemp -d "$CHAINDIR/.model-repair.XXXXXX")" || return 1
  fi
  [[ -d $staged && ! -L $staged ]] || return 1
  for slot in "${!slots[@]}"; do
    dir="$CHAINDIR"; [ "$slot" = 0 ] || dir="$CHAINDIR/gpu/$slot"
    [ -e "$dir/.env" ] || continue
    if [ "$staged" = "$marker" ]; then
      # A failed retry must not undo payout, staking or alert changes made since the original repair.
      active="$(awk "$operator_fields" "$dir/dendra-miner.conf" "$dir/.env")" &&
        saved="$(awk "$operator_fields" "$marker/$slot-dendra-miner.conf" "$marker/$slot-.env")" || return 1
      [ "$active" != "$saved" ] || continue
    fi
    # Replace the replay arguments first. Until the configuration is replaced, a retry still sees the edit.
    for name in .env dendra-miner.conf; do
      snapshot_file="$(mktemp "$staged/.settings.XXXXXX")" && cp -p -- "$dir/$name" "$snapshot_file" &&
        mv -fT -- "$snapshot_file" "$staged/$slot-$name" || return 1
    done
  done
  [ "$staged" = "$marker" ] || mv -T -- "$staged" "$marker" || return 1
  (
    # shellcheck disable=SC2329  # run by the EXIT trap below, whose body is a string
    restore_pair(){
      local slot dir name tmp
      for slot in "${!slots[@]}"; do
        dir="$CHAINDIR"; [ "$slot" = 0 ] || dir="$CHAINDIR/gpu/$slot"
        if [ ! -f "$dir/.env" ] && [ -f "$dir/.card-slot-paused" ] && [ ! -f "$marker/$slot-.env" ]; then continue; fi
        for name in .env dendra-miner.conf; do
          tmp="$(mktemp "$dir/.model-restore.XXXXXX")" &&
            cp -p -- "$marker/$slot-$name" "$tmp" && mv -fT -- "$tmp" "$dir/$name" || return 1
        done
      done
    }
    trap 'rc=$?; if [ "$rc" != 0 ]; then restore_pair || say "[kit-update] Run bash deploy/mainnet-miner/kit_update.sh to finish restoring the model settings."; fi' EXIT
    trap 'exit 143' TERM HUP INT
    say "[kit-update] Restoring the work model selected by the cards."
    run_install "${IWORDS[@]}" || exit 1
    trap - EXIT
    # Retire the entire recovery record at once, after all initializers have finished.
    local retired
    retired="$(mktemp -d "$CHAINDIR/.model-repaired.XXXXXX")" &&
      mv -T -- "$marker" "$retired" && rm -r -- "$retired"
  )
}

# Retry each installed card's own queue, including on days with no new release.
retry_model_cleanup(){
  local cards slot dir suffix
  local -a uuids=("")
  cards="$(kitval DENDRA_SLOT_CARDS)"
  if [ -n "$cards" ]; then
    [[ $cards =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || return 1
    IFS=, read -ra uuids <<< "$cards"
    [ "${#uuids[@]}" -le 64 ] || return 1
  fi
  for slot in "${!uuids[@]}"; do
    dir="$CHAINDIR"; suffix=""
    if [ "$slot" != 0 ]; then
      dir="$CHAINDIR/gpu/$slot"; suffix="-g$slot"
      [ ! -L "$CHAINDIR/gpu" ] && [ ! -L "$dir" ] || continue
    fi
    [ -s "$dir/.model-retirement" ] || continue
    if [ -n "$cards" ]; then
      [ "$(sed -n 's/^DENDRA_GPU_UUID=//p' "$dir/.env")" = "${uuids[slot]}" ] || continue
    fi
    # shellcheck disable=SC2094  # fd 7 only holds the flock on the directory; model-cleanup.sh gets its path, not the descriptor
    ( flock -n 7 && timeout 60 bash "$KITDIR/model-cleanup.sh" "$KITDIR" "$dir" "$NET$suffix" ) 7<"$dir" || true
  done
}

main(){
  local t n e tags installed tmp from bb pending phase resume_commit RESUMING=0
  local -a given=("$@")
  if [ "${1:-}" = --release-jury ]; then
    [ "$#" = 2 ] || refuse "the installer did not identify its judge"
    CHAINDIR="$2"
    release_jury
    return
  fi
  if [ "${1:-}" = --installed-jury ]; then
    { [ "$#" = 5 ] || { [ "$#" = 6 ] && [ "$6" = recheck ]; }; } || refuse "the installer did not identify its judge"
    NET="$2"; CHAIN="$3"; CHAINDIR="$4"; ENVF="$CHAINDIR/.env"; JURY_IMAGE="$5"
    [[ /proc/self/fd/8 -ef "$CHAINDIR/dendra-miner.conf.jury-lock" ]] ||
      refuse "the installer must keep the judge lock through restart"
    KITDIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)" || exit 3
    REPO="${KITDIR%/deploy/mainnet-miner}"
    # A scheduled visit outlasts a seat here too: this wait comes back when the judge took one in between.
    [ -z "${DENDRA_KIT_UPDATE_CRON:-}" ] || JURY_WAIT=1200
    wait_for_jury "" "${6:-}"
    return 0
  fi
  unset JURY_UPDATE_TICKET JURY_IMAGE DENDRA_KIT_RECHECK_JUDGE ROLLING_BACK rollback_network DENDRA_RECOVER_SLOTS DENDRA_APP_REPAIR
  local lib; lib="$(dirname "${BASH_SOURCE[0]}")"
  local package_tag="" package_clone=""
  if [ "${1:-}" = --hive-release ]; then
    [ "$#" = 3 ] && [[ $2 =~ $RELEASE_TAG_RE && $3 = /* ]] || refuse "the package must name its release and installed clone"
    package_tag="$2"; package_clone="$3"; shift 3
  fi
  while [ $# -gt 0 ]; do case "$1" in
    --check-cards) MODE=cards; shift ;;
    --plan) MODE=plan; shift ;;
    --cron) MODE=cron; shift ;;
    --due) MODE=cron; DUE=1; shift ;;
    --look) MODE=plan; LOOK=1; shift ;;
    --look-id) [[ ${2:-} =~ ^[0-9a-f]{32}$ ]] || refuse "the look identifier is missing or malformed. It needs 32 hexadecimal digits. Restart the package."; LOOK_ID="$2"; shift 2 ;;
    --rehearse) MODE=plan; REHEARSE=1; shift ;;
    --verify-schedule) MODE=verify; shift ;;
    --stop-updates) MODE=stop; shift ;;
    --dir) [ $# -ge 2 ] && [ -n "$2" ] || { printf '[kit-update] --dir needs a directory. Check the original folder and run `%s` for the options.\n' "$(this_script --help)" >&2; exit 2; }; DIR="$2"; shift 2 ;;
    --network) [ $# -ge 2 ] && [ -n "$2" ] || { printf '[kit-update] --network needs a name. Check the installed network with `%s` for the choices.\n' "$(this_script --help)" >&2; exit 2; }; NET="$2"; shift 2 ;;
    -h|--help) awk 'NR>1{ if ($0 !~ /^#/) exit; print }' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) name='(value hidden)'; case $1 in -*) name="$(printf '%s' "${1%%=*}" | tr -cd 'A-Za-z0-9-' | cut -c1-40)" ;; esac
       printf '[kit-update] unknown argument %s. Nothing after an equals sign is printed. Run `%s` to check the spelling.\n' "$name" "$(this_script --help)" >&2; exit 2 ;;
  esac; done
  case "$NET" in mainnet) : ;; *) printf '[kit-update] --network value (%s characters) is not mainnet. Run `%s` to check the options.\n' "${#NET}" "$(this_script --help)" >&2; exit 2 ;; esac
  for t in $(compgen -e); do case "$t" in GIT_*) unset "$t" ;; esac; done
  export GIT_NO_REPLACE_OBJECTS=1
  SIGNERS=""
  [ "$REHEARSE" = 0 ] || trap 'finish_update "$?"' EXIT

  KITDIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd -P)"
  if [ -n "$package_clone" ]; then
    KITDIR="$(cd "$package_clone/deploy/mainnet-miner" && pwd -P)" || refuse "cannot open the installed mainnet clone"
  fi
  REPO="${KITDIR%/deploy/mainnet-miner}"
  [ "$REPO" != "$KITDIR" ] || refuse "this script must run from deploy/mainnet-miner/ of the clone ($KITDIR)"
  [ -n "$DIR" ] || { [ -n "${HOME:-}" ] || refuse "HOME is not set: pass --dir"; DIR="$HOME/dendra-miner"; }
  case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac
  DIR="$(realpath -m -- "$DIR")" || refuse "the installation directory could not be resolved"
  [[ $DIR =~ ^/[A-Za-z0-9._/-]+$ ]] || refuse "the directory $DIR has characters the kit cannot carry (letters, digits and ._/-)"

  # The kit of this clone: <dir>/<chain id>/.env, the chain id read from the declaration of the clone's tree.
  CHAIN="$(tr -d '\r' < "$REPO/deploy/networks/$NET.conf" 2>/dev/null | sed -n 's/^chain_id=//p' | head -1 | tr -d '[:space:]')"
  [[ $CHAIN =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || refuse "deploy/networks/$NET.conf of this clone declares no chain id: no kit can be named"
  CHAINDIR="$DIR/$CHAIN"; ENVF="$CHAINDIR/.env"; LOG="$CHAINDIR/kit-update.log"; PENDING="$CHAINDIR/.kit-update.pending"
  [ "$REHEARSE" = 0 ] || LOG=""
  [ -r "$ENVF" ] || { LOG=""; refuse "no kit here: $ENVF is not readable (a kit installed with another --dir? pass the same --dir)"; }
  # Read before the clone moves: the tree it goes back to may not have these files.
  if ! source "$lib/keep-running.sh" 2>/dev/null || ! source "$lib/update-schedule.sh" 2>/dev/null ||
     ! declare -F start_left_containers schedule_present >/dev/null; then
    # A checkout that was cut can leave this file without the ones beside it. They come back first, then the visit starts again.
    if [[ $MODE != plan && $MODE != stop ]] && [ -z "$package_clone${DENDRA_KIT_REPAIRED:-}" ] && [ -f "$PENDING" ] && pending="$(cat -- "$PENDING")" &&
       exec 9>> "$CHAINDIR/.kit-update.lock" && flock -w 60 9 && repair_checkout "$(pending_value from)" "$(pending_value candidate_commit)"; then
      exec 9>&-
      DENDRA_KIT_REPAIRED=1 exec bash "$KITDIR/kit_update.sh" "${given[@]}"
    fi
    echo "[kit-update] keep-running.sh or update-schedule.sh is missing beside this script, or not whole. Restore the release files with git checkout -- deploy/mainnet-miner and try again." >&2
    exit 3
  fi
  # shellcheck disable=SC2034  # read by update-schedule.sh
  NETWORK="$NET"
  if [ "$MODE" = stop ]; then LOG=""; stop_updates; exit $?; fi
  if [ "$MODE" = cron ] && updates_stopped; then exit 0; fi
  if [ "$DUE" = 1 ]; then
    if [ -e "$CHAINDIR/.kit-update.probe" ]; then answer_proof; exit 0; fi
    visit_due || exit 0
    # A run at work moves the date itself when it ends. The node watch starts in this same second and holds the lock for a moment.
    own_update_lock
    ! command -v flock >/dev/null 2>&1 || ( flock -w 30 9 ) 9>> "$CHAINDIR/.kit-update.lock" || exit 0
    visit_due || exit 0
    # An owner who took the daily line away wants no release to come by itself. What is left of the schedule finishes an update
    # that was cut, and nothing else.
    if [ "$(schedule_value scheduler)" = cron ] && [ ! -e "$PENDING" ]; then
      t=0; cron_line_present || t=$?
      if [ "$t" = 1 ]; then next_visit 87300 || :; exit 0; fi
    fi
  fi
  if [ "$MODE" = verify ]; then
    LOG=""
    # The owner typed this, so the background process that ended with the machine may start again.
    if [ "$(schedule_value scheduler)" = loop ] && [ -f "$CHAINDIR/schedule-tick.sh" ]; then schedule_loop on || :; fi
    if ! schedule_present && [ "$(schedule_value scheduler)" != none ]; then missing_schedule; exit 2; fi
    request_proof || failed "the test visit could not be asked for in $CHAINDIR."
    WSL_DISTRO="$(kitval DENDRA_WSL_DISTRO)" verify_schedule "${DENDRA_SCHEDULE_WAIT_S:-150}" || exit 3
    exit 0
  fi
  if [ "$MODE" = cron ] || [ "$LOOK" = 1 ]; then
    # The mtime records the visit even when the log, the update lock or origin is unavailable.
    tmp="$(mktemp "$CHAINDIR/.kit-update.last.XXXXXX")" || failed "could not create the visit record." >&2
    if ! ts > "$tmp" || ! mv -fT -- "$tmp" "$CHAINDIR/kit-update.last"; then
      rm -f -- "$tmp"
      failed "could not record the scheduled visit." >&2
    fi
    if [ "$MODE" = cron ]; then
      JURY_WAIT=1200
      if ! command -v python3 >/dev/null; then
        STEP=tools
        early_log "[kit-update] python3 is missing from PATH ($PATH). Install python3 and run $(this_script --plan) to check the release."
        end_visit 3
        exit 3
      fi
      host_log "$LOG" </dev/null || exit 1
      exec > >(host_log "$LOG" 8>&- 9>&-) 2>&1 || exit 1
      LOG_WRITER=$!
    fi
  fi
  STEP=tools
  for t in git ssh-keygen sha256sum flock; do
    command -v "$t" >/dev/null 2>&1 || { end_visit 3; unmeasured "$t is not installed, or not in the PATH of this run ($PATH). Without it no tag can be read or verified."; }
  done
  STEP=lock
  own_update_lock
  exec 9>> "$CHAINDIR/.kit-update.lock" || { end_visit 3; refuse "the lock $CHAINDIR/.kit-update.lock cannot be made"; }
  if ! flock -n 9; then
    [ "$MODE" = cron ] || LOCK_WAIT=30
    say "[kit-update] another run holds the update lock $CHAINDIR/.kit-update.lock. This one waits for it, up to $LOCK_WAIT seconds."
    if ! flock -w "$LOCK_WAIT" 9; then
      end_visit 2
      refuse "another run holds the update lock $CHAINDIR/.kit-update.lock"
    fi
  fi
  # A visit can have been waiting for the uninstall or the owner's stop command.
  if [ "$MODE" = cron ] && updates_stopped; then exit 0; fi
  if [ -e "$CHAINDIR/.kit-removed" ]; then
    say "[kit-update] This installation was removed. Run the installer to set it up again."
    exit 2
  fi
  # Until this visit ends and writes its own date, a cut computer finds it due again ten minutes from now.
  [ "$MODE" != cron ] || next_visit 600 || :
  STEP=settings

  if [ "$MODE:$NET" = cron:mainnet ] && [ -f "$KITDIR/notice.py" ]; then
    timeout -k 1 18 python3 -IB "$KITDIR/notice.py" "$CHAINDIR" >/dev/null 2>&1 || :
  fi
  trap 'finish_update "$?"' EXIT
  if [ "$MODE" != plan ]; then
    if [ "$NET" = mainnet ] && [ -x "$CHAINDIR/app/dendra-miner" ] && [ -s "$CHAINDIR/app-public/url" ] &&
       [ -f "$CHAINDIR/app/install_app.sh" ]; then
      # The launcher opens the app from a menu. An update does not wait for it.
      bash "$CHAINDIR/app/install_app.sh" "$CHAINDIR" ||
        say "[kit-update] the launcher of the miner app could not be renewed. The visit goes on. Check who owns ~/.local with ls -ld ~/.local ~/.local/bin ~/.local/share."
    fi
  fi
  # The setting of an earlier kit no longer turns the visit off. Only the package of a HiveOS rig makes its own.
  if [ "$MODE" = cron ] && [ "$(schedule_value scheduler)" = package ]; then
    say "[kit-update] this rig updates through its Dendra package. Select the new release in the flight sheet."
    exit 0
  fi
  if [ "$REHEARSE" = 0 ] && { [ "$MODE:$NET" = plan:mainnet ] || [ "$MODE:$NET" = apply:mainnet ]; }; then
    t=0; schedule_present || t=$?
    [ "$t" != 1 ] || missing_schedule
  fi

  # --network locates the directory. Only its installed record authorizes a project.
  local installed_net
  installed_net="$(awk '/^DENDRA_NETWORK=/{sub(/^DENDRA_NETWORK=/,""); sub(/\r$/,""); print; n++} END{if(n!=1)exit 1}' "$ENVF")" &&
    [ "$installed_net" = "$NET" ] || refuse "$ENVF must name the requested network once in DENDRA_NETWORK."

  # This clone.
  STEP=clone
  git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1 || refuse "$REPO is not a git clone: the kit cannot be moved to a tag."
  if [ "$MODE" != plan ]; then
    drop_git_locks 60
    if [ -f "$PENDING" ] && [ ! -L "$PENDING" ] && pending="$(cat -- "$PENDING")"; then
      repair_checkout "$(pending_value from)" "$(pending_value candidate_commit)" ||
        say "[kit-update] an earlier run was cut while git wrote the files of a release, and they could not be put back. Check df -h and the owner of $REPO with ls -ld."
    fi
  fi
  tmp="$(git -C "$REPO" status --porcelain --untracked-files=no 2>/dev/null)" || refuse "the state of the clone could not be read."
  STEP=local_changes
  [ -z "$tmp" ] || refuse "the clone carries local changes to tracked files; an update would carry or lose them:$(printf '\n%s' "$tmp" | head -5)"
  STEP=clone
  HEAD_NOW="$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)"
  [ -n "$HEAD_NOW" ] || refuse "the clone has no readable HEAD."
  BRANCH_NOW="$(git -C "$REPO" symbolic-ref -q --short HEAD 2>/dev/null || true)"
  TAG_NOW="$(git -C "$REPO" describe --exact-match --tags HEAD 2>/dev/null | head -1 | tr -d '\r')"
  [[ $TAG_NOW =~ $RELEASE_TAG_RE ]] || TAG_NOW=""
  KIT_NOW="$(gate "$(cat "$REPO/docker/KIT_VERSION" 2>/dev/null)")"
  EPOCH_NOW="$(gate "$(cat "$REPO/docker/CONSENSUS_EPOCH" 2>/dev/null)")"
  [ -n "$KIT_NOW" ] && [ -n "$EPOCH_NOW" ] || refuse "the gates of this clone (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) cannot be read."
  STEP=signers
  SIGNERS="$(mktemp "$CHAINDIR/.release-signers.XXXXXX")" || unmeasured "cannot save the installed release signers."
  cat "$REPO/docker/RELEASE_SIGNERS" > "$SIGNERS" || refuse "docker/RELEASE_SIGNERS is absent from this clone."

  [ -r "$SIGNERS" ] || refuse "docker/RELEASE_SIGNERS is absent from this clone: a release tag cannot be verified, and a signature is required before anything moves."
  SIG_SHA="$(sha256sum "$SIGNERS" | cut -d' ' -f1)"
  SIG_REC="$(kitval DENDRA_RELEASE_SIGNERS_SHA256)"
  [ -n "$SIG_REC" ] || refuse "this kit recorded no signers file (DENDRA_RELEASE_SIGNERS_SHA256 is absent from $ENVF): there is no trust root to verify a tag with. Run bash deploy/mainnet-miner/install.sh by hand; it records the file."
  [ "$SIG_REC" = "$SIG_SHA" ] || refuse "docker/RELEASE_SIGNERS of this clone (sha256 $SIG_SHA) is not the file this kit recorded ($SIG_REC): the trust root changed under the kit. install.sh --accept-new-signers records a new one on purpose; nothing is verified with a file the kit did not record."

  STEP=interrupted
  # A marker names the transaction. Only the tag and the saved rollback tree can authorize replay.
  if [ -e "$PENDING" ] || [ -L "$PENDING" ]; then
    CAN_RESTART=0
    [ "$MODE" != cards ] || refuse "A release update is still pending. Finish it with bash deploy/mainnet-miner/kit_update.sh --dir $DIR before checking the cards."
    pending="$(cat -- "$PENDING")" || refuse "the pending update marker could not be read."
    CAND="$(pending_value candidate)"; resume_commit="$(pending_value candidate_commit)"
    from="$(pending_value from)"; bb="$(pending_value branch)"; phase="$(pending_value phase)"
    [[ $CAND =~ $RELEASE_TAG_RE && $resume_commit =~ ^[0-9a-f]{40,64}$ && $from =~ ^[0-9a-f]{40,64}$ ]] ||
      refuse "the pending update marker has invalid candidate or checkout fields."
    case "$phase" in ''|install|rollback) ;; *) refuse "the pending update marker has an invalid phase." ;; esac
    say "[kit-update] an update to $CAND was interrupted (marker $PENDING)."
    if [ "$HEAD_NOW" = "$from" ] && [ "$phase" != rollback ]; then
      [ "$MODE" = plan ] || rm -f -- "$PENDING" || failed "the pending update marker could not be removed."
      CAN_RESTART=1
    elif [ "$HEAD_NOW" = "$resume_commit" ] || { [ "$HEAD_NOW" = "$from" ] && [ "$phase" = rollback ]; }; then
      [ "$(git -C "$REPO" rev-parse --verify refs/heads/kit-before-update 2>/dev/null)" = "$from" ] ||
        refuse "the pending update does not match the saved rollback tree."
      [ -z "$bb" ] || git -C "$REPO" check-ref-format "refs/heads/$bb" || refuse "the pending update has an invalid previous branch."
      KIT_NOW="$(gate "$(git -C "$REPO" show "$from:docker/KIT_VERSION" 2>/dev/null)")"
      EPOCH_NOW="$(gate "$(git -C "$REPO" show "$from:docker/CONSENSUS_EPOCH" 2>/dev/null)")"
      [ -n "$KIT_NOW" ] && [ -n "$EPOCH_NOW" ] || refuse "the gates of the saved rollback tree could not be read."
      tmp="$(set -o pipefail; git -C "$REPO" show "$from:docker/RELEASE_SIGNERS" | sha256sum | cut -d' ' -f1)" ||
        refuse "the signers of the saved rollback tree could not be read."
      [ "$tmp" = "$SIG_SHA" ] || refuse "the saved rollback tree does not carry the recorded signers."
      BRANCH_NOW="$bb"; RESUMING=1
      MINERS_BEFORE="$(pending_value miners)"
      [[ $MINERS_BEFORE =~ ^[0-9\ ]{0,200}$ ]] || MINERS_BEFORE=""
      RERUN="$(pending_value original_args)"
      # v1.0.0 and v1.0.1 save neither options nor phase. The candidate's installer saves the options before it replaces
      # .env, so a run cut earlier left them there.
      [ -n "$RERUN$phase" ] || RERUN="$(kitval DENDRA_INSTALL_ARGS)"
      [ -n "$RERUN" ] || refuse "the pending update has no original installation options. Recover the previous installation by hand."
    else
      refuse "the current checkout does not match either tree of the pending update."
    fi
  fi
  CROSS_EPOCH=0
  STEP=node
  if [ -e "$CHAINDIR/node-upgrade.json" ] || [ -e "$CHAINDIR/node-pin.json" ] || [ -n "$(kitval DENDRA_NODE_GO_IMAGE)" ]; then
    local confirmed applied node_pin extra
    confirmed="$(bash "$KITDIR/control.sh" --dir "$DIR" replay-pin)" || refuse "the governed node state could not be confirmed."
    if [ "$confirmed" != staged ]; then
      read -r applied node_pin extra <<< "$confirmed"
      [[ $applied =~ ^[1-9][0-9]{0,8}$ && $node_pin =~ ^ghcr[.]io/dendranetwork/dendra-miner-go@sha256:[0-9a-f]{64}$ && -z $extra ]] ||
        refuse "unreadable governed node receipt."
      [ "$applied" = "$EPOCH_NOW" ] || [ "$applied" = "$((EPOCH_NOW+1))" ] || refuse "the applied epoch disagrees with the checkout."
      [ "$applied" = "$EPOCH_NOW" ] || CROSS_EPOCH=1
      EPOCH_NOW="$applied"
    fi
  fi
  STEP=settings
  # The recorded installation, read under the lock.
  if [ "$RESUMING" = 0 ]; then RERUN="$(kitval DENDRA_INSTALL_ARGS)"; fi
  [ -n "$RERUN" ] || refuse "no recorded installation in $ENVF (DENDRA_INSTALL_ARGS): this kit was installed by an install.sh older than this file. Run bash deploy/mainnet-miner/install.sh once by hand, with your options; it records them."
  [[ $RERUN =~ $ARGS_RE ]] || refuse "the recorded installation holds a character this file does not hand to a shell (allowed: letters, digits, space and : / . _ ~ % ? = + @ , -). Run bash deploy/mainnet-miner/install.sh by hand."
  read -r -a RWORDS <<< "$RERUN"
  IWORDS=(); ORIGINAL_WORDS=()
  local automatic_judge=1
  for ((n = 0; n < ${#RWORDS[@]}; n++)); do
    case "${RWORDS[$n]}" in
      --accept-new-signers) refuse "the recorded installation carries --accept-new-signers, a gesture of one run that is never replayed: replayed it would accept any docker/RELEASE_SIGNERS without an operator reading the fingerprints. Run bash deploy/mainnet-miner/install.sh by hand without it; it records the installation again." ;;
      --image) refuse "the recorded installation carries --image, which a mainnet kit refuses: run bash deploy/mainnet-miner/install.sh by hand." ;;
      --yes) continue ;;
      --judge) [ "${RWORDS[n + 1]:-}" = auto ] || automatic_judge=0 ;;
      --model)
        [ -n "${RWORDS[n + 1]:-}" ] && [[ ${RWORDS[n + 1]} != --* ]] || refuse "the recorded --model has no value"
        if [ "$NET" = mainnet ]; then
          ORIGINAL_WORDS+=("--model" "${RWORDS[n + 1]}")
          n=$((n + 1))
          continue
        fi ;;
      --wallet) [ "${RWORDS[$((n + 1))]:-}" != new ] || refuse "the recorded installation carries --wallet new: replayed, it would make another wallet. Run bash deploy/mainnet-miner/install.sh by hand with the wallet's address." ;;
      --network) [ "${RWORDS[$((n + 1))]:-}" = "$NET" ] || refuse "the recorded installation names network ${RWORDS[$((n + 1))]:-none}, not $NET (--network)" ;;
    esac
    IWORDS+=("${RWORDS[$n]}"); ORIGINAL_WORDS+=("${RWORDS[$n]}")
  done
  if [ "$NET" = mainnet ]; then
    source "$KITDIR/card-slots.sh" || failed "cannot read the installed card slot policy."
  fi
  skip_stopped_windows_kit
  skip_stopped_kit
  if [ "$MODE" = cards ]; then
    [ "$NET" = mainnet ] && [ -n "$TAG_NOW" ] && [ "$TAG_NOW" = "$(kitval DENDRA_APP_RELEASE)" ] ||
      refuse "the installed mainnet release must match this checkout to check the cards."
    source "$KITDIR/hardware-policy.sh" || failed "cannot read the installed hardware policy."
    running="$(running_kit_miners "$KITDIR")" || unmeasured "cannot confirm the running miner projects."
    [ -n "$running" ] || compgen -G "$CHAINDIR/.card-slot-*.pending" >/dev/null || exit 0
    maintain_cards || { rc=$?; say "[kit-update] The card check stopped (exit $rc). Check the driver with nvidia-smi -L and retry \`bash deploy/mainnet-miner/kit_update.sh --check-cards --dir $DIR\`."; exit "$rc"; }
    exit 0
  fi

  if [ "$MODE" != plan ] && [ -d "$CHAINDIR/.judge-recheck" ]; then
    # Until the change is marked active the miner still runs with its installed settings.
    if ! DENDRA_KIT_RECHECK_JUDGE=restore run_install "${IWORDS[@]}"; then
      [ ! -e "$CHAINDIR/.judge-recheck/activating" ] || failed "cannot restore the interrupted automatic judge change."
      say "[kit-update] the interrupted automatic judge change could not be cleaned up. Check df -h and write access before retrying."
    fi
  fi

  STEP=docker
  # Uninstall can keep the settings for a later reinstall. A managed cron entry must not revive it.
  if [ "$MODE" = cron ] && [ "$RESUMING" = 0 ]; then
    installed="$(docker ps -aq --filter "label=com.docker.compose.project=dendra-miner-$installed_net" \
      --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
      --filter "label=com.docker.compose.service=miner")" || unmeasured "Docker could not confirm the installed project."
    [ -n "$installed" ] || { say "[kit-update] no installed miner container belongs to this clone; skipping the update. Run docker ps -a and retry from the original installation folder."; exit 0; }
  fi

  if [ "$RESUMING" = 1 ]; then
    verify_candidate
    APP_CANDIDATE="$CAND"; APP_RESULT=checked
    [ "$MODE" != plan ] || { say "[kit-update] --plan: verified the interrupted update to $CAND. Nothing moved."; exit 0; }
    STEP=interrupted
    next_visit 600 || :
    if [ "$MODE" = cron ]; then check_replay_slots; fi
    CAN_RESTART=1
    start_left_containers "$KITDIR" "$MINERS_BEFORE" || :
    if [ "$phase" = rollback ]; then
      HEAD_NOW="$from"
      rollback "resuming the interrupted rollback"
    fi
    if [ "$HEAD_NOW" = "$CAND_COMMIT" ]; then
      HEAD_NOW="$from"
      say "[kit-update] the clone sits on verified release $CAND. Replaying the recorded installation."
      if app_missing_on "$CAND_COMMIT" && slots_on "$CAND" &&
         slots_report "$(cat "$KITDIR/miner-ready.sh")"; then
        DENDRA_APP_REPAIR="$CAND_COMMIT" replay
      fi
      STEP=judge
      hold_judge
      replay
    fi
    refuse "the current checkout does not match the verified release."
  fi
  [ "$MODE" = plan ] || retry_app
  [ "$MODE" = plan ] || retry_model_cleanup
  if [ "$MODE" = cron ] && [ "$NET" = mainnet ] && [ -n "$TAG_NOW" ] &&
     [[ ",$(kitval COMPOSE_PROFILES)," = *,judge,* ]] && [ "$(kitval DENDRA_GPU)" = on ]; then
    retry_judge_model
  fi
  say "[kit-update] this clone: ${TAG_NOW:-not at a release tag}${BRANCH_NOW:+ (branch $BRANCH_NOW)} $HEAD_NOW"

  # These functions belong to the installed tree, checked above.
  if [ "$NET" = mainnet ]; then
    source "$KITDIR/hardware-policy.sh" || failed "cannot read the installed card policy."
  fi
  # The candidate: the newest release tag origin publishes at this clone's epoch.
  STEP=origin
  if ! tmp="$(net_git -C "$REPO" ls-remote --tags origin 2>/dev/null)"; then
    if [ -d "$CHAINDIR/.model-repair.pending" ]; then
      repair_work_model || say "[kit-update] The work model repair could not finish. Check docker ps -a for stopped services and run bash deploy/mainnet-miner/kit_update.sh again."
    fi
    unmeasured "origin did not answer git ls-remote: whether a newer release exists is unknown."
  fi
  tags="$(printf '%s\n' "$tmp" | awk 'NF >= 2 { print $2 }' | sed -n 's#^refs/tags/##p' | grep -v '[{][}]$' | grep -E "$RELEASE_TAG_RE" | sort -rV | head -20)"
  if [ -n "$package_tag" ]; then
    awk -v ref="refs/tags/$package_tag" '$2==ref {published=1} END{exit !published}' <<< "$tmp" ||
      refuse "origin does not publish the package release $package_tag"
    [ -n "$TAG_NOW" ] && [ "$(printf '%s\n' "$TAG_NOW" "$package_tag" | sort -V | head -1)" = "$TAG_NOW" ] ||
      refuse "the package must update an installed release to the same or a newer release"
    tags="$package_tag"
  fi
  if [ -z "$tags" ]; then
    if [ -d "$CHAINDIR/.model-repair.pending" ]; then repair_work_model || failed "The model repair did not finish. Check docker ps -a and run bash deploy/mainnet-miner/kit_update.sh again."; fi
    say "[kit-update] origin publishes no release tag of the form vMAJOR.MINOR.PATCH: nothing to update to."
    exit 0
  fi
  CAND=""; HIGHER=""
  STEP=release
  for t in $tags; do
    if [ "$t" = "$TAG_NOW" ]; then break; fi
    # The tag alone, fetched by its full name: git refuses to move a tag this clone already holds under that name, so a
    # tag that changed upstream is a refusal here, never a silent update.
    if ! tmp="$(net_git -C "$REPO" fetch --no-tags origin "refs/tags/$t:refs/tags/$t" 2>&1)"; then
      refuse "the tag $t could not be fetched, or it differs from the $t this clone already holds (a tag that moved upstream is not followed). git said: $(printf '%s' "$tmp" | grep -v '^From ' | head -3 | tr '\n' ' ')"
    fi
    e="$(gate "$(git -C "$REPO" show "refs/tags/$t:docker/CONSENSUS_EPOCH" 2>/dev/null)")"
    [ -n "$e" ] || refuse "the docker/CONSENSUS_EPOCH of $t cannot be read from its tree."
    if [ "$e" -gt "$EPOCH_NOW" ] 2>/dev/null; then HIGHER="${HIGHER:+$HIGHER }$t"; continue; fi
    [ "$e" = "$EPOCH_NOW" ] || break   # older network rules: never taken
    CAND="$t"; break
  done
  if [ -z "$CAND" ]; then
    STEP=epoch
    [ -z "$HIGHER" ] || refuse "$HIGHER changes the network rules this clone runs: the governed upgrade has not been confirmed on this local node."
    STEP=cards
    maintain_cards || failed "The card check did not finish. Check nvidia-smi -L and run bash deploy/mainnet-miner/kit_update.sh again."
    APP_RESULT=current; [ "$TAG_NOW" != "$(kitval DENDRA_APP_RELEASE)" ] || APP_CANDIDATE="$TAG_NOW"
    if [ "$MODE" = cron ] && [ "$NET" = mainnet ] && [ "$automatic_judge" = 1 ] && [ -n "$TAG_NOW" ] &&
       [[ ",$(kitval COMPOSE_PROFILES)," != *,judge,* ]] &&
       [ -n "$(docker ps -q \
         --filter "label=com.docker.compose.project=dendra-miner-$installed_net" \
         --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
         --filter "label=com.docker.compose.service=miner")" ]; then
      recheck_judge
      nothing_newer
    fi
    say "[kit-update] this clone sits on ${TAG_NOW:-its tree}, the newest release of its network rules origin publishes: nothing to do."; nothing_newer
  fi
  [ -z "$HIGHER" ] || say "[kit-update] note: skipped, they change the network rules (a governed upgrade the local node has not confirmed): $HIGHER"
  verify_candidate
  APP_CANDIDATE="$CAND"; APP_RESULT=checked
  if [ "$LOOK" = 1 ]; then
    APP_RESULT=available
    say "[kit-update] the newer release $CAND is out. This rig updates through its Dendra package."
    exit 0
  fi
  if [ "$MODE" = cron ] && held_release; then
    say "[kit-update] $CAND failed here $(retry_count attempts) time(s) (step: $(retry_value reason)). The schedule tries it again after $(date -u -d "@$(retry_count due)" +%FT%TZ 2>/dev/null). To try it now, run \`bash deploy/mainnet-miner/kit_update.sh\`."
    STEP=cards
    maintain_cards || failed "The card check did not finish. Check nvidia-smi -L and run bash deploy/mainnet-miner/kit_update.sh again."
    STEP="$(retry_value reason)"; STEP="${STEP:-start}"
    APP_RESULT=waiting
    exit 0
  fi

  say "[kit-update] plan:"
  say "  from   ${TAG_NOW:-$HEAD_NOW}${BRANCH_NOW:+ (branch $BRANCH_NOW)}"
  say "  to     $CAND ($CAND_COMMIT), kit $KIT_CAND (this clone: kit $KIT_NOW), source ${V_SRC:0:12}"
  say "  tag    SSH signature verified with $SIGNERS (key ${VKEY:-?}); the candidate ships the same file ($SIG_SHA)"
  say "  1. git branch -f kit-before-update $HEAD_NOW   (the tree the clone leaves stays there until the next update)"
  say "  2. git checkout --no-overwrite-ignore --detach $CAND_COMMIT         (never a branch; the marker $PENDING is written first, removed when done or undone)"
  say "  3. bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --yes   (from the new tree; on mainnet it reads the cards again)"
  if [ "$CROSS_EPOCH" = 1 ]; then
    say "  4. if installation fails, keep the successor checkout and retry its installation on the next run"
  else
    say "  4. if installation fails, return to kit-before-update and replay its installation"
  fi
  say "  log    $LOG"
  [ "$MODE" != plan ] || { say "[kit-update] --plan: nothing moved."; exit 0; }

  STEP=judge
  hold_judge
  STEP=clone
  note_miners
  next_visit 600 || :
  # The marker comes first: whatever is cut after it, the next run knows both trees.
  write_pending install ||
    refuse "the marker $PENDING could not be written: an interrupted update could not be finished by the next run."
  settle "$PENDING"
  git -C "$REPO" branch -f kit-before-update "$HEAD_NOW" >/dev/null 2>&1 ||
    { rm -f -- "$PENDING"; refuse "the tree the clone leaves could not be kept on kit-before-update."; }
  if ! tmp="$(git -C "$REPO" checkout -q --no-overwrite-ignore --detach "$CAND_COMMIT" 2>&1)"; then
    # Git may have written some files before it stopped. The marker goes only when none of them is left.
    repair_checkout "$HEAD_NOW" "$CAND_COMMIT" || :
    if [ "$(git -C "$REPO" status --porcelain --untracked-files=no 2>&1)" = "" ]; then rm -f -- "$PENDING"; fi
    refuse "the tree of $CAND would overwrite files git does not track, or cannot be checked out. git said: $(printf '%s' "$tmp" | head -4 | tr '\n' ' ')"
  fi
  [ "$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)" = "$CAND_COMMIT" ] || failed "the clone is not on $CAND_COMMIT after the checkout (the marker $PENDING stays: the next run brings the clone back)."
  settle "$REPO"
  say "[kit-update] the clone sits on $CAND. Replaying the recorded installation."
  replay
}
# main ends in an exit; this one holds if it ever returns, so that nothing past it is read (SC2317 on purpose). The
# group is read whole before it runs.
# shellcheck disable=SC2317
{ main "$@"; exit $?; }
