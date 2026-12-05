#!/usr/bin/env bash
# Run under a timeout. The state volume survives restarts, so its timestamp must follow this container's start.
set -uo pipefail
kitdir="$1"; network="$2"; expected="$3"
[[ $expected =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] || exit 1
command -v python3 >/dev/null 2>&1 || exit 1
inspect_format='{{.State.Status}} {{.Config.Image}} {{.State.StartedAt}}'

ready(){
  local miner previous state image started
  miner="$(docker ps -q --filter "label=com.docker.compose.project=dendra-miner-$network" \
    --filter "label=com.docker.compose.project.working_dir=$kitdir" \
    --filter 'label=com.docker.compose.service=miner')" || return 1
  [[ $miner =~ ^[A-Za-z0-9_-]+$ ]] || return 1
  previous="$(docker inspect --type container --format "$inspect_format" "$miner")" || return 1
  read -r state image started <<< "$previous"
  [ "$state" = running ] && [ "$image" = "$expected" ] || return 1
  docker exec "$miner" dendra-miner status --json | python3 -IB -c '
import calendar
import datetime
import json
import re
import sys
import time

def utc_ns(value):
    match = re.fullmatch(r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:[.]([0-9]{1,9}))?Z", value)
    if match is None:
        raise ValueError("invalid timestamp")
    seconds = calendar.timegm(datetime.datetime.fromisoformat(match[1]).timetuple())
    return seconds * 10**9 + int((match[2] or "").ljust(9, "0"))

try:
    doc = json.load(sys.stdin)
    written = utc_ns(doc["written_at"])
    started = utc_ns(sys.argv[1])
    age = time.time_ns() - written
    ready = type(doc["schema"]) is int and doc["schema"] == 1 and written > started and 0 <= age <= 90 * 10**9
except (KeyError, ValueError, TypeError):
    ready = False
sys.exit(not ready)
' "$started" || return 1
  # A restart or exit during the read invalidates the probe.
  [ "$(docker inspect --type container --format "$inspect_format" "$miner")" = "$previous" ]
}

until ready 2>/dev/null; do sleep 2 || exit 1; done
