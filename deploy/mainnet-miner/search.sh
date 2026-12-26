#!/usr/bin/env bash
# The web search of this machine: what the miner chose, and the three containers that search (docker-compose.yml, profile search).
# A miner types `control.sh search ...`. This file is what runs behind it, and what the kit calls by itself:
#   bash search.sh <installed folder> <command>
#     on | off | sources | retry | check | log | machines <number>    the commands of control.sh
#     installed    after an installation or an update that the miner typed
#     visit        after the daily update or its visit, and at each start and each day on HiveOS
#     remove       the three containers go, the choice stays
#     images       the images of the web engine that this kit downloaded and that are still here
# `installed` and `visit` start whatever is missing, at once, and speak only when the search is not whole.
# It never touches a miner, writes nothing in the .env or in the miner's settings, and runs apart from its caller: whatever
# happens here, the cards work and the installer succeeds.
#
# <installed folder>/web-search holds the choice, two lines at most: choice=off or choice=sources (absent: on) and machines=N
# (absent: the search finds it). A line that is not understood starts nothing, and an empty file neither.
# <installed folder>/web-search.last holds the last outcome, for the app: at, state, why and said. The states are on, sources (open
# sources only), off, unused (no model of this machine searches), waits (no miner runs, or an update does), failed (it did not
# start) and unread (the choice is not understood).
# <installed folder>/web-search.refused holds what a flight sheet of HiveOS says wrongly (h-run.sh::hr_search). It starts nothing.
#
# The containers send nothing by themselves: a request leaves this machine only for a question that somebody asked
# (dendra_searcher_test.sh, "a machine that nobody asks").
set -u
export LC_ALL=C

NETWORK=mainnet
PROJECT="dendra-miner-$NETWORK"
CLOCK_FROM=2026-12-01     # as the searcher (pace.go::firstDay): a clock before it is wrong
IMAGE_MB=408              # what the web engine takes on the disk
DISK_BYTES=$((2 * 1024 ** 3))
MEMORY_MB=1024
ANSWER_SECONDS="${DENDRA_SEARCH_ANSWER_SECONDS:-60}"
DOWNLOAD_SECONDS="${DENDRA_SEARCH_DOWNLOAD_SECONDS:-600}"
DOCKER_SECONDS="${DENDRA_SEARCH_DOCKER_SECONDS:-30}"
START_SECONDS=180         # for Compose to start containers whose images are here

KIT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)" || exit 2
if [ $# -lt 2 ] || [ ! -d "$1" ]; then
  echo "search.sh needs the installed folder and a command. Type: bash $KIT/control.sh search check" >&2
  exit 2
fi
ROOT="$(cd "$1" && pwd -P)" || exit 2
COMMAND="$2"
shift 2
CHOICE_FILE="$ROOT/web-search"
LAST_FILE="$ROOT/web-search.last"
IMAGES_FILE="$ROOT/web-search.images"
TOOL_SETTINGS="$ROOT/web-search.yml"
REFUSED_FILE="$ROOT/web-search.refused"
STATE=""; WHY=""; SAID=""

# A Docker that hangs holds nobody. The calls that need more time say so themselves.
# shellcheck disable=SC2033  # timeout runs the program, not this function
docker(){ timeout -k 5 "$DOCKER_SECONDS" docker "$@"; }

setting(){ tr -d '\r' < "$ROOT/.env" 2>/dev/null | sed -n "s/^$1=//p" | head -1; }

# kit_line <script> <words>: a script of the kit, the way it is typed on this machine.
kit_line(){
  local distro folder script="$1"
  shift
  distro="$(setting DENDRA_WSL_DISTRO)"
  [[ $distro =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] && distro="wsl.exe -d $distro --exec " || distro=''
  folder="$(dirname "$ROOT")"
  [ "$folder" != "${HOME:-}/dendra-miner" ] || folder=''
  printf '%sbash %s/%s%s%s' "$distro" "$KIT" "$script" "${folder:+ --dir $folder}" "${*:+ $*}"
}
typed(){ kit_line control.sh search "$@"; }
typed_update(){ kit_line kit_update.sh; }

# put <path> <mode>: the standard input, written aside, on the disk, then renamed.
put(){
  local t
  t="$(umask 077; mktemp "$1.XXXXXX" 2>/dev/null)" || return 1
  if cat > "$t" && [ -s "$t" ] && chmod "$2" "$t" && { sync -- "$t" 2>/dev/null || :; } && mv -fT -- "$t" "$1" 2>/dev/null; then return 0; fi
  rm -f -- "$t"
  return 1
}
# lock_file <path>: ready to be opened for reading, which a lock needs. One `sudo` leaves a file that this user cannot write, or
# not even read, in a folder of his own.
lock_file(){
  { [ -r "$1" ] || { rm -f -- "$1"; : > "$1"; }; } 2>/dev/null
  [ -r "$1" ]
}

# --- the choice of the miner ---
is_number(){ [[ $1 =~ ^(0|[1-9][0-9]{0,6})$ ]] && [ "$1" -le 1000000 ]; }
read_choice(){
  local text line seen=' ' n=0
  CHOICE=on; MACHINES=0; UNREAD=""
  [ -e "$CHOICE_FILE" ] || [ -L "$CHOICE_FILE" ] || return 0
  if [ ! -f "$CHOICE_FILE" ] || ! text="$(cat -- "$CHOICE_FILE" 2>/dev/null)"; then UNREAD="The file $CHOICE_FILE cannot be read"; return 1; fi
  # A file is never written empty: a machine that lost its power can leave one, and what the miner chose is then unknown.
  [ -n "$text" ] || { UNREAD="The file $CHOICE_FILE is empty"; return 1; }
  while IFS= read -r line; do
    n=$((n + 1))
    if [[ $seen == *" ${line%%=*} "* ]]; then :
    else
      seen+="${line%%=*} "
      case "$line" in
        choice=on|choice=off|choice=sources) CHOICE="${line#*=}"; continue ;;
        machines=*) if is_number "${line#*=}"; then MACHINES="${line#*=}"; continue; fi ;;
      esac
    fi
    [ -n "$UNREAD" ] || UNREAD="Line $n of $CHOICE_FILE reads \"$(printf '%s' "$line" | tr -cd ' -~' | cut -c1-80)\""
  done <<< "$text"
  [ -z "$UNREAD" ]
}

# change choice|machines <value>: the file is read again and written under one short lock, so that two commands typed together
# are both kept.
change(){
  local wanted
  lock_file "$CHOICE_FILE.lock" || return 1
  {
    flock -w 10 8 || return 1
    # Only a choice typed by the miner replaces a file that is not understood.
    read_choice || [ "$1" = choice ] || return 1
    case "$1" in choice) CHOICE="$2" ;; machines) MACHINES="$2" ;; esac
    UNREAD=""
    if [ "$CHOICE:$MACHINES" = on:0 ]; then rm -f -- "$CHOICE_FILE" 2>/dev/null; return; fi
    choice_lines | put "$CHOICE_FILE" 0644 && return
    # On a full disk no second file can be written. A search that the miner refuses is written in the file itself: cut short or
    # empty, it starts nothing.
    [ "$1" = choice ] && [ "$CHOICE" != on ] && [ ! -L "$CHOICE_FILE" ] && { [ ! -e "$CHOICE_FILE" ] || [ -f "$CHOICE_FILE" ]; } || return 1
    wanted="$CHOICE"
    choice_lines > "$CHOICE_FILE"
    read_choice && [ "$CHOICE" = "$wanted" ]
  } 2>/dev/null 8<"$CHOICE_FILE.lock"
}
choice_lines(){
  [ "$CHOICE" = on ] || printf 'choice=%s\n' "$CHOICE"
  [ "$MACHINES" = 0 ] || printf 'machines=%s\n' "$MACHINES"
}

# --- the machine ---
# The three containers carry the project of the first card, and this kit gives no other service these names.
containers(){ # containers <service>...: their ids
  local service
  for service in "$@"; do
    docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" --filter "label=com.docker.compose.service=$service" || return 1
  done
}
remove(){
  local ids
  [ $# -gt 0 ] || set -- search-tool searcher search-door
  ids="$(containers "$@" 2>/dev/null)" || return 1
  # -v takes the nameless volumes of the container with it, and no other.
  # shellcheck disable=SC2086  # one word for each id
  [ -z "$ids" ] || docker rm -fv $ids >/dev/null 2>&1
}
# apart <command>...: one start or one removal at a time. A start reads the choice and the miners again once its turn has come, so
# nothing starts behind a removal, even when the terminal that asked for the start was closed and Compose went on alone.
apart(){
  local rc=0
  lock_file "$ROOT/.web-search.up" || return 1
  {
    if flock -w "$((START_SECONDS + 10))" 6; then "$@" || rc=$?
    elif [ "$1" = remove ]; then "$@"; rc=1
    else rc=1; fi
  } 6<"$ROOT/.web-search.up"
  return "$rc"
}
remove_all(){ if lock_file "$ROOT/.web-search.up"; then apart remove; else remove; fi; }
running(){ # running <service>: its id
  docker ps -q --filter "label=com.docker.compose.project=$PROJECT" --filter "label=com.docker.compose.service=$1" 2>/dev/null | head -1
}

# The miners of this kit that run, and the models they serve.
served_models(){
  local rows slot conf name seen=' '
  CARDS=0; MODELS=()
  rows="$(source "$KIT/card-slots.sh" && running_kit_miners "$KIT")" 2>/dev/null || return 1
  while read -r _ slot; do
    [ -n "$slot" ] || continue
    CARDS=$((CARDS + 1))
    conf="$ROOT/dendra-miner.conf"
    [ "$slot" = 0 ] || conf="$ROOT/gpu/$slot/dendra-miner.conf"
    for name in $(sed -n 's/^[[:space:]]*models[[:space:]]*=//p' "$conf" 2>/dev/null | head -1 | tr ',\r' '  ' | tr -cd 'A-Za-z0-9._:/ -'); do
      [[ $name =~ ^[A-Za-z0-9] && $name != none && $name != auto && $seen != *" $name "* ]] || continue
      seen+="$name "
      MODELS+=("$name")
    done
  done <<< "$rows"
}

# some_model_searches: 0 when the image names one of the models served, 1 when it names none, 2 when it gives no answer. An image
# of an older kit does not know the question. The container has no network and is never downloaded for this.
some_model_searches(){
  local name="$PROJECT-search-question-$$" answer line
  IMAGE="$(setting DENDRA_MINER_GO_IMAGE)"
  [ "${#MODELS[@]}" -gt 0 ] || return 1
  [[ $IMAGE =~ ^[A-Za-z0-9][A-Za-z0-9._/:@-]+$ ]] || return 2
  if ! answer="$(timeout -k 5 "$ANSWER_SECONDS" docker run --rm --pull never --name "$name" --network none --read-only --cap-drop ALL \
      --security-opt no-new-privileges:true --user 65532:65532 --memory 128m "$IMAGE" searcher models "${MODELS[@]}" </dev/null 2>/dev/null)"; then
    docker rm -f "$name" >/dev/null 2>&1
    return 2
  fi
  [ -n "$answer" ] || return 1
  while IFS= read -r line; do
    [[ " ${MODELS[*]} " == *" $line "* ]] || return 2
  done <<< "$answer"
}

# waits_for_update: 0 with its outcome, when an update runs or was cut short.
waits_for_update(){
  local lock="$ROOT/.kit-update.lock"
  if [ -e "$lock" ] && ! ( flock -n 9 ) 9<"$lock" 2>/dev/null; then
    outcome waits "an installation or an update runs" "Web search: on. An installation or an update is running, and starts it at its end. To see it: $(typed check)"
  elif [ -e "$ROOT/.kit-update.pending" ]; then
    outcome waits "an update did not finish" "Web search: on, and it waits for an update of the kit that did not finish. To finish the update: $(typed_update)"
  else return 1; fi
}
# daily_visit: 0 when a visit is scheduled and comes. HiveOS makes its own, and leaves the record of its flight sheet.
daily_visit(){
  [ ! -e "$ROOT/web-search.flight-sheet" ] || return 0
  # shellcheck disable=SC2034  # schedule_present, from update-schedule.sh, reads these two
  local CHAINDIR="$ROOT" DIR="${ROOT%/*}"
  source "$KIT/update-schedule.sh" && schedule_present || return 1
  [ ! -e "$ROOT/kit-update.last" ] || [ -n "$(find "$ROOT/kit-update.last" -mmin -2880 2>/dev/null)" ]
}

# --- what is said ---
several(){
  [ "$MACHINES" != 0 ] || echo "Several machines on this connection? Tell each one: $(typed machines 5) (with your number)"
}
outcome(){ STATE="$1"; WHY="$2"; SAID="$3"; }

# standing: 0 when the search may run now. Otherwise the outcome says why it does not. It writes nothing.
standing(){
  local today refused
  AGAIN=""
  ! daily_visit || AGAIN=" The next daily visit tries again."
  if ! read_choice; then
    outcome unread "$UNREAD" "Web search: did not start. $UNREAD. Wanted: choice=off or choice=sources, machines=<number>. To write it again, type $(typed off) or $(typed on)"
    return 1
  fi
  if [ "$CHOICE" = off ]; then outcome off "" "Web search: off. To turn it on: $(typed on)"; return 1; fi
  if [ -e "$REFUSED_FILE" ]; then
    refused="$(head -c 400 "$REFUSED_FILE" 2>/dev/null | tr -cd ' -~')"
    outcome unread "${refused:=the flight sheet is wrong}" "Web search: did not start. The flight sheet needs a correction: $refused. Then restart the miner."
    return 1
  fi
  if ! served_models; then
    outcome waits "Docker did not say which miners run" "Web search: did not start. Docker did not say which miners run. Check docker ps, then type $(typed retry)"
    return 1
  fi
  if [ "$CARDS" = 0 ]; then outcome waits "no miner runs" "Web search: on. No miner of this kit runs on this machine now.$AGAIN To try now, start the miner, then type $(typed retry)"; return 1; fi
  ANSWER=0
  some_model_searches || ANSWER=$?
  if [ "$ANSWER" != 0 ]; then
    outcome unused "no model of this machine searches" "Web search: not used. No model of this machine searches the web yet. Nothing was downloaded or started."
    return 1
  fi
  today="$(date -u +%F)"
  if [[ $today < $CLOCK_FROM ]]; then
    outcome failed "the clock reads $today" "Web search: did not start. The clock of this machine reads $today, and today's date is wanted. Set the clock, then type $(typed retry)"
    return 1
  fi
}

# --- the containers ---
# A name of the shell would win over the .env (install.sh::compose), so none passes. The profile is named here and nowhere else.
# shellcheck disable=SC2329  # bring_up_now calls it
compose(){
  local v drop=()
  for v in $(compgen -e); do
    case "$v" in DENDRA_*|COMPOSE_*) drop+=(-u "$v") ;; esac
  done
  env "${drop[@]}" COMPOSE_IGNORE_ORPHANS=1 "DENDRA_SEARCH_CARDS=$CARDS" "DENDRA_SEARCH_MACHINES=$MACHINES" "DENDRA_SEARCH_TOOL_IMAGE=$TOOL" \
    "DENDRA_SEARCH_TOOL_SETTINGS=$TOOL_SETTINGS" timeout -k 5 "$START_SECONDS" docker compose -p "$PROJECT" --project-directory "$KIT" \
    -f "$KIT/docker-compose.yml" --env-file "$ROOT/.env" --profile search "$@" </dev/null 7<&-
}
# The choice and the miners can change while a container starts or an image downloads.
wanted_still(){ # wanted_still [service]...
  read_choice && [ "$CHOICE" != off ] && [ ! -e "$REFUSED_FILE" ] && served_models && [ "$CARDS" != 0 ] || return 1
  [ "$CHOICE" != sources ] || [[ " $* " != *" search-tool "* ]]
}
bring_up(){ WHY="another start did not end"; apart bring_up_now "$@"; }
# shellcheck disable=SC2329  # apart calls it
bring_up_now(){ # bring_up_now <option or service>...: the last line of a failure is kept in WHY
  local out
  WHY=""
  wanted_still "$@" || return 1
  out="$(compose up -d --no-build --pull never --no-deps "$@" 2>&1)" && return 0
  WHY="$(printf '%s\n' "$out" | sed '/^[[:space:]]*$/d' | tail -1 | tr -cd ' -~' | cut -c1-200)"
  return 1
}
# True when the search must not run, so that its containers are removed. A doubt removes nothing: Docker or the image may not have answered.
unwanted(){
  case "$STATE:$WHY" in off:*|unread:*|"waits:no miner runs") return 0 ;; unused:*) [ "$ANSWER" = 1 ] ;; *) return 1 ;; esac
}
still_there(){ # still_there <service>...
  [ -n "$(containers "$@" 2>/dev/null)" ] || return 1
  outcome failed "its containers are still there" "Web search: containers that must not run are still there. Check docker ps, then type $(typed retry)"
}
take_away(){
  unwanted || return 0
  remove_all
  ! still_there search-tool searcher search-door || :
}
# changed: 0 when the search is no longer wanted, with its outcome.
changed(){
  ! wanted_still || return 1
  if standing; then outcome waits "something changed" "Web search: on. The choice or the miners changed while it started. To try again: $(typed retry)"
  else take_away; fi
}

# The image of the web engine is named once, in docker-compose.yml. The second registry serves the same digest.
tool_names(){
  local name
  # shellcheck disable=SC2016  # the text of the compose file, not a variable
  name="$(sed -n 's/^x-search-tool-image: .*"${DENDRA_SEARCH_TOOL_IMAGE:-\([^}]*\)}"[[:space:]]*$/\1/p' "$KIT/docker-compose.yml")"
  [[ $name =~ ^ghcr\.io/(searxng/searxng:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64})$ ]] || return 1
  TOOLS=("$name" "docker.io/${BASH_REMATCH[1]}")
  TOOL="$name"
}
tool_is_here(){
  local name
  for name in "${TOOLS[@]}"; do
    if docker image inspect --format '{{.Id}}' "$name" >/dev/null 2>&1; then TOOL="$name"; return 0; fi
  done
  return 1
}
# The free space where Docker keeps its images: its own folder, or the Windows drive the installer recorded for Docker Desktop.
free_bytes(){
  local system path paths=() bytes least=""
  system="$(docker info --format '{{.OperatingSystem}}' 2>/dev/null)" && [ -n "$system" ] || return 1
  if [[ $system == "Docker Desktop"* ]]; then
    paths=("$(setting DENDRA_DOCKER_DESKTOP_MOUNT)")
  else
    paths=("$(docker info --format '{{.DockerRootDir}}' 2>/dev/null)")
    for path in DENDRA_CONTAINERD_ROOT DENDRA_WSL_HOST_MOUNT; do
      path="$(setting "$path")"
      [ -z "$path" ] || paths+=("$path")
    done
  fi
  for path in "${paths[@]}"; do
    [[ $path == /* ]] && bytes="$(df -B1 --output=avail -- "$path" 2>/dev/null | sed -n 2p | tr -d '[:space:]')" &&
      [[ $bytes =~ ^(0|[1-9][0-9]{0,17})$ ]] || return 1
    [ -n "$least" ] && [ "$least" -le "$bytes" ] || least="$bytes"
  done
  printf '%s\n' "$least"
}
download(){
  local free name left end=$((SECONDS + DOWNLOAD_SECONDS))
  if ! free="$(free_bytes)"; then WHY="the free space of Docker's disk could not be read, and 2 GB are wanted"; return 1; fi
  if [ "$free" -lt "$DISK_BYTES" ]; then
    WHY="$(awk -v b="$free" 'BEGIN { printf "%.1f", b / 1024 ^ 3 }') GB are free on Docker's disk, and 2 GB are wanted to download the web engine"
    return 1
  fi
  # Two thirds of the time for the first registry, so that one that never ends leaves its turn to the second.
  left=$((DOWNLOAD_SECONDS * 2 / 3))
  for name in "${TOOLS[@]}"; do
    # Its name is kept first: an image that nobody remembers is never removed.
    grep -Fxqs -- "$name" "$IMAGES_FILE" || printf '%s\n' "$(cat "$IMAGES_FILE" 2>/dev/null)" "$name" | sed '/^$/d' | put "$IMAGES_FILE" 0644 || :
    if timeout -k 10 "$left" docker pull -q "$name" </dev/null >/dev/null 2>&1 7<&- && tool_is_here; then return 0; fi
    left=$((end - SECONDS))
    [ "$left" -gt 0 ] || break
  done
  WHY="the web engine could not be downloaded from ghcr.io or docker.io"
  return 1
}
# An image this kit downloaded goes once the next one answers, and never while a container is made from it.
clean_images(){
  local name id used kept=""
  [ -s "$IMAGES_FILE" ] || return 0
  while IFS= read -r name; do
    [[ $name =~ ^(ghcr|docker)\.io/searxng/searxng:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] || continue
    id="$(docker image inspect --format '{{.Id}}' "$name" 2>/dev/null)" || continue
    if [[ $name == *"${TOOL##*@}" ]]; then kept+="$name"$'\n'; continue; fi
    if used="$(docker ps -aq --filter "ancestor=$id" 2>/dev/null)" && [ -z "$used" ] && docker image rm "$name" >/dev/null 2>&1; then continue; fi
    kept+="$name"$'\n'
  done < "$IMAGES_FILE"
  if [ -n "$kept" ]; then printf '%s' "$kept" | put "$IMAGES_FILE" 0644; else rm -f -- "$IMAGES_FILE"; fi
}

# Docker calls a container running while its program does not answer, so the searcher is asked instead.
searcher_says(){ # searcher_says <key>: from its JSON
  local id
  id="$(running searcher)"
  [ -n "$id" ] || return 1
  timeout -k 2 10 docker exec "$id" /usr/local/bin/dendra-miner searcher status </dev/null 2>/dev/null |
    python3 -I -c 'import json, sys; v = json.load(sys.stdin).get(sys.argv[1]); print(v if isinstance(v, (str, int)) else "")' "$1" 2>/dev/null
}
engine_answers(){ # engine_answers <times>
  local i
  for ((i = 0; i < $1; i++)); do
    [ "$i" = 0 ] || sleep 3
    ENGINE="$(searcher_says tool)" || ENGINE=""
    [ "$ENGINE" != ready ] || return 0
    [ "$ENGINE" != stopped ] || break
  done
  case "$ENGINE" in
    absent) WHY="the web engine is not running" ;;
    stopped) WHY="the web engine sent too much and is left alone until the next kit" ;;
    other_engines|unnamed) WHY="the web engine that runs is not the one of this kit" ;;
    "") WHY="the search does not answer" ;;
    *) WHY="the web engine does not answer yet" ;;
  esac
  return 1
}
running_outcome(){ # after the start, or for check: what really answers
  if [ "$CHOICE" = sources ] && still_there search-tool; then :
  elif [ "$CHOICE" = sources ]; then
    outcome sources "" "Web search: on, open sources only, as you chose. To use the web engine too: $(typed on)"
  elif [ -n "$WHY" ]; then
    outcome sources "$WHY" "Web search: on, open sources only: $WHY.$AGAIN To try now: $(typed retry)"
  else
    outcome on "" "Web search: on. To turn it off: $(typed off)"
  fi
}

other_ends(){
  echo "Another command of the web search is running. This one waits for it, for $((ANSWER_SECONDS + 30)) seconds at most."
  flock -w "$((ANSWER_SECONDS + 30))" 7
}

start(){ # sets the outcome
  local mb fresh=""
  # An off that could not be written in this folder must not be followed by a start.
  { [ -w "$ROOT" ] && lock_file "$ROOT/.web-search.start" && exec 7<"$ROOT/.web-search.start"; } || { outcome failed "the folder cannot be written" "Web search: did not start. $ROOT cannot be written. Check df -h and its owner, then type $(typed retry)"; return; }
  # What was typed waits for its turn, so that it prints its own outcome.
  if ! flock -n 7 && { [ "$COMMAND" = visit ] || ! other_ends; }; then
    read_choice
    outcome waits "another command starts it" "Web search: another command is starting it, and follows this choice. To see it: $(typed check)"
    return
  fi
  if ! standing; then take_away; return; fi
  ! waits_for_update || return
  WHY=""
  if ! tool_names; then outcome failed "the kit does not name its web engine" "Web search: did not start. $KIT/docker-compose.yml does not name the web engine. Restore the signed release, then type $(typed retry)"; return; fi
  if [ -z "$(running searcher)" ]; then
    mb="$(source "$KIT/hardware-policy.sh" && kit_ram_mb MemAvailable)" || mb=unread
    if [ "$mb" = unread ] || [ "$mb" -lt "$MEMORY_MB" ]; then
      outcome failed "$mb MB of memory are free" "Web search: did not start. $mb MB of memory are free, and $MEMORY_MB MB are wanted.$AGAIN To try now: $(typed retry)"
      return
    fi
  fi
  # The container keeps the file it was started with, so a kit that changes the settings makes it again.
  if ! cmp -s -- "$KIT/search-tool.yml" "$TOOL_SETTINGS"; then
    put "$TOOL_SETTINGS" 0644 < "$KIT/search-tool.yml" || { outcome failed "its settings could not be written" "Web search: did not start. $TOOL_SETTINGS could not be written. Check df -h, then type $(typed retry)"; return; }
    fresh=--force-recreate
  fi
  tool_is_here || :
  if ! bring_up search-door searcher; then
    ! changed || return
    remove_all
    outcome failed "$WHY" "Web search: did not start. Docker said: $WHY.$AGAIN To try now: $(typed retry)"
    return
  fi
  ! changed || return
  if [ "$CHOICE" = sources ]; then
    remove search-tool
  else
    if tool_is_here || download; then
      ! changed || return
      if [ "$CHOICE" = sources ]; then WHY=""
      # An image from the second registry gives the searcher the name it runs under.
      elif bring_up search-door searcher && bring_up ${fresh:+"$fresh"} search-tool; then
        ! changed || return
        if [ "$CHOICE" = sources ]; then remove search-tool
        elif engine_answers 20; then clean_images; fi
      fi
    fi
    ! changed || return
  fi
  running_outcome
}

# True when the miner wants the search and it does not run whole.
fell_short(){
  case "$STATE:$WHY" in on:*|sources:|off:*|unused:*) return 1 ;; esac
}
# The outcome, on the screen or in the log of the update, and in the file the app reads. The kit says nothing of a search that it
# started, and a visit nothing that the last one said.
report(){
  local before
  before="$(sed -n 's/^said=//p' "$LAST_FILE" 2>/dev/null)"
  printf 'at=%s\nstate=%s\nwhy=%s\nsaid=%s\n' "$(date -u +%FT%TZ)" "$STATE" "$WHY" "$SAID" | put "$LAST_FILE" 0644 2>/dev/null || :
  case "$COMMAND" in
    installed) ! fell_short || echo "$SAID" ;;
    visit) ! fell_short || [ "$STATE" = waits ] || [ "$SAID" = "$before" ] || echo "$SAID" ;;
    *) echo "$SAID" ;;
  esac
}

# The engine writes no log while it runs: it would hold words of questions. This one gets no question, and nobody reaches it.
engine_log(){
  local name="$PROJECT-search-check-$$"
  echo "The web engine, started alone for 20 seconds without any question, says:"
  timeout -k 5 20 docker run --rm --pull never --name "$name" --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    --user 65533:65533 --memory 256m --memory-swap 256m --cpus 1 --pids-limit 64 --tmpfs /tmp:size=16m --tmpfs /etc/searxng:size=1m \
    --tmpfs /var/cache/searxng:size=16m -v "$TOOL_SETTINGS:/run/settings.yml:ro" -e SEARXNG_SETTINGS_PATH=/run/settings.yml \
    -e GRANIAN_UDS=/tmp/ask.sock -e HOME=/tmp -e PYTHONDONTWRITEBYTECODE=1 --entrypoint /usr/local/searxng/.venv/bin/granian "$TOOL" \
    searx.webapp:app </dev/null 2>&1 | tail -12 | sed 's/^/  /'
  docker rm -f "$name" >/dev/null 2>&1
}

not_written(){ echo "The choice could not be written in $CHOICE_FILE. Check df -h and the owner of these files with ls -ld $ROOT $ROOT/web-search*, then type $(typed "$1")" >&2; }

case "$COMMAND:$#" in
  on:0|sources:0)
    if ! change choice "$COMMAND"; then not_written "$COMMAND"; exit 1; fi
    [ "$COMMAND" = on ] || remove search-tool
    start
    report
    [ "$STATE" != on ] || several ;;
  off:0)
    rc=0
    change choice off || { not_written off; rc=1; }
    if ! remove_all || [ -n "$(containers search-tool searcher search-door 2>/dev/null)" ]; then
      echo "The containers of the search could not be removed. Check docker ps, then type $(typed off)" >&2
      rc=1
    fi
    [ "$rc" = 0 ] || exit "$rc"
    outcome off "" "Web search: off. The miner works without it. To turn it on: $(typed on)"
    report
    if tool_names && tool_is_here; then echo "The web engine stays on the disk, about $IMAGE_MB MB. To remove it: docker image rm $TOOL"; fi ;;
  retry:0|installed:0|visit:0) start; report ;;
  machines:1)
    if ! is_number "$1"; then
      echo "The number of machines reads \"$(printf '%s' "$1" | tr -cd ' -~' | cut -c1-40)\". Wanted: a whole number from 1 to 1000000, or 0 when it is not known. Type for example: $(typed machines 5)" >&2
      exit 2
    fi
    if ! change machines "$1"; then
      if [ -n "${UNREAD:-}" ]; then echo "The number was not kept. $UNREAD, which is not understood. Type $(typed on) or $(typed off) first." >&2; else not_written "machines $1"; fi
      exit 1
    fi
    echo "Machines on this internet connection: $1."
    if [ -n "$(running searcher)" ]; then start; report; fi ;;
  check:0)
    if standing; then
      WHY=""
      if [ "$CHOICE" = sources ]; then [ -n "$(searcher_says tool)" ] || WHY="the search does not answer"
      else engine_answers 1 || { before=""; ! grep -Fxqs state=sources "$LAST_FILE" || before="$(sed -n 's/^why=//p' "$LAST_FILE")"; [ "$ENGINE" != absent ] || [ -z "$before" ] || WHY="$before"; }; fi
      if [ -z "$(running searcher)" ] && waits_for_update; then :
      elif [ -z "$(running searcher)" ]; then outcome failed "$WHY" "Web search: did not start. The searcher is not running.$AGAIN To start it now: $(typed retry)"
      else running_outcome; fi
      report
      today="$(searcher_says web_searches_today)" && [ -n "$today" ] && echo "Searches with the web engine today: $today."
      [ "$MACHINES" = 0 ] || echo "Machines on this internet connection: $MACHINES."
      several
      if [ -n "$WHY" ] && [ "$STATE" != waits ] && [ "$CHOICE" = on ] && tool_names && tool_is_here && [ -f "$TOOL_SETTINGS" ]; then engine_log; fi
    else
      ! unwanted || ! still_there search-tool searcher search-door || :
      report
    fi ;;
  log:0)
    IMAGE="$(setting DENDRA_MINER_GO_IMAGE)"
    if ! docker volume inspect "dendra-$NETWORK-search-state" >/dev/null 2>&1; then echo "No search has left this machine: there is no receipt."; exit 0; fi
    receipts="$(timeout -k 5 60 docker run --rm --pull never --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true \
      --user 65532:65532 --memory 128m -v "dendra-$NETWORK-search-state:/data/search/state:ro" "$IMAGE" searcher receipts </dev/null)" || {
      echo "The receipts could not be read. Check docker ps, then type $(typed log)" >&2; exit 1; }
    if [ -n "$receipts" ]; then printf '%s\n' "$receipts"; else echo "No search has left this machine: there is no receipt."; fi ;;
  remove:0) remove_all || { echo "The containers of the search could not be removed. Check docker ps." >&2; exit 1; } ;;
  images:0)
    while IFS= read -r name; do
      [[ $name =~ ^(ghcr|docker)\.io/searxng/searxng:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] && docker image inspect "$name" >/dev/null 2>&1 && echo "$name"
    done < <(cat "$IMAGES_FILE" 2>/dev/null)
    : ;;
  *) echo "Unknown command. Usage: control.sh search on | off | sources | retry | check | log, or control.sh search machines <number>" >&2; exit 2 ;;
esac
exit 0
