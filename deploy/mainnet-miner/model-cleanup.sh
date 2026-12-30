#!/usr/bin/env bash
# Remove only unchanged manifests that the kit created and the miner has retired.
set -uo pipefail
KITDIR="$1"; CHAINDIR="$2"; NETWORK="$3"
ENVF="$CHAINDIR/.env"
PENDING="$CHAINDIR/.model-retirement"
if [ ! -e "$PENDING" ] && [ ! -L "$PENDING" ]; then exit 0; fi
if [ -L "$PENDING" ] || ! [ -f "$PENDING" ] || ! queue="$(cat -- "$PENDING")"; then
  printf 'The model retirement queue could not be read. No models were removed. Check ls -ld %q and restore read access for the installing user.\n' "$PENDING" >&2
  exit 1
fi
[ -n "$queue" ] || exit 0
settings="$(cat -- "$ENVF")" || exit 1

read_env(){ sed -n "s/^$1=//p" <<< "$settings" | head -1; }
valid_name(){ [[ $1 =~ ^([A-Za-z0-9][A-Za-z0-9._-]*/)?[A-Za-z0-9][A-Za-z0-9._-]*(:[A-Za-z0-9][A-Za-z0-9._-]*)?$ ]]; }
canonical(){
  set -- "${1#library/}"
  case "${1##*/}" in *:*) printf '%s\n' "$1" ;; *) printf '%s:latest\n' "$1" ;; esac
}
container(){
  docker ps -q --filter "label=com.docker.compose.project=dendra-miner-$NETWORK" \
    --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
    --filter "label=com.docker.compose.service=$1"
}

[ "$(read_env DENDRA_GPU)" = on ] || exit 0
active="$(read_env DENDRA_MODEL_ID)"; active_tag="$(read_env DENDRA_MODEL_TAG)"
embed="$(awk -F'"' '/^      DENDRA_EMBED_PIN: / {split($2, fields, " "); print fields[1]; exit}' "$KITDIR/docker-compose.yml")" || exit 1
valid_name "$active" && valid_name "$active_tag" && valid_name "$embed" || exit 1
miner="$(container miner)" && [[ $miner =~ ^[A-Za-z0-9_-]+$ ]] || exit 0
engine="$(container ollama)" && [[ $engine =~ ^[A-Za-z0-9_-]+$ ]] || exit 0

declare -A retired=()
active_name="$(canonical "$active")"; active_tag="$(canonical "$active_tag")"; embed="$(canonical "$embed")"
while read -r old old_tag extra; do
  [ -z "$extra" ] && valid_name "$old" && valid_name "$old_tag" || exit 1
  for model in "$old" "$old_tag"; do
    name="$(canonical "$model")"
    case "$name" in "$active_name"|"$active_tag"|"$embed") continue ;; esac
    retired["$name"]=1
  done
done <<< "$queue"

ready(){
  docker exec "$miner" dendra-miner status --json 2>/dev/null | python3 -c '
import datetime as dt
import json
import re
import sys
try:
    doc = json.load(sys.stdin)
    written = doc["written_at"]
    if re.fullmatch(r".{19}(?:[.][0-9]{1,9})?Z", written) is None:
        raise ValueError("the status timestamp is not UTC")
    age = dt.datetime.now(dt.timezone.utc) - dt.datetime.fromisoformat(written[:19] + "+00:00")
    models = doc["blocks"]["models"]
    active = sys.argv[1]
    served = doc["blocks"]["jobs"]["served_work"]
    declared = models["declared"]
    if not isinstance(declared, list) or not all(isinstance(name, str) for name in declared):
        raise ValueError("the declaration is not a list of model names")
    if not isinstance(models["planned"], list):
        raise ValueError("the plan is not a list")
    def canonical(name):
        name = name[len("library/"):] if name.startswith("library/") else name
        return name if ":" in name.rsplit("/", 1)[-1] else name + ":latest"
    ready = (doc["schema"] == 1 and abs(age.total_seconds()) <= 90
             and served["id"] == active and type(served["at"]) is int
             and int(sys.argv[2]) <= served["at"] <= int(dt.datetime.now(dt.timezone.utc).timestamp())
             and models["at"] >= int(sys.argv[2])
             and models["state"] in ("agreed", "declared")
             and models["wanted"] == [active]
             and active in models["planned"] and active in declared
             and set(sys.argv[3:]).isdisjoint(map(canonical, declared)))
except (ValueError, KeyError, TypeError, AttributeError):
    ready = False
sys.exit(not ready)
' "$active" "$transition" "${!retired[@]}"
}

# Inspect the whole queue before deleting any model. A failed read leaves the queue in place.
manifest_state(){
  docker exec "$engine" sh -c '
    store="$1"; path="$2"
    for dir in "$store" "$store/.dendra-manifests" "$store/.dendra-manifests/${path%%/*}" "$store/.dendra-manifests/${path%/*}"; do
      if [ ! -e "$dir" ]; then echo unowned; exit 0; fi
      [ -d "$dir" ] && [ -r "$dir" ] && [ -x "$dir" ] || exit 1
    done
    receipt="$store/.dendra-manifests/$path"
    if [ ! -e "$receipt" ]; then echo unowned; exit 0; fi
    [ -f "$receipt" ] || exit 1
    recorded="$(cat -- "$receipt")" || exit 1
    case "$recorded" in ""|*[!0-9a-f]*) exit 1 ;; esac
    [ "${#recorded}" -eq 64 ] || exit 1
    base="$store/models/manifests/registry.ollama.ai"
    for dir in "$store/models" "$store/models/manifests" "$base" "$base/${path%%/*}" "$base/${path%/*}"; do
      if [ ! -e "$dir" ]; then echo absent; exit 0; fi
      [ -d "$dir" ] && [ -r "$dir" ] && [ -x "$dir" ] || exit 1
    done
    if [ ! -e "$base/$path" ]; then echo absent; exit 0; fi
    [ -f "$base/$path" ] || exit 1
    sum="$(sha256sum < "$base/$path")" || exit 1
    if [ "${sum%% *}" = "$recorded" ]; then echo unchanged; else echo changed; fi
  ' sh /ollama/.ollama "$1"
}

transition="$(stat -c %Y -- "$PENDING")" || exit 1
attempts=1
[ "${4:-}" != --wait ] || attempts=13
for ((attempt=1; attempt<=attempts; attempt++)); do
  if ready; then break; fi
  [ "$attempt" -lt "$attempts" ] || exit 0
  sleep 5
done

declare -a models=() paths=() obsolete=()
for model in "${!retired[@]}"; do
  qualified="$model"
  case "$qualified" in */*) ;; *) qualified="library/$qualified" ;; esac
  path="${qualified%:*}/${qualified##*:}"
  state="$(manifest_state "$path")" || exit 1
  case "$state" in
    unchanged) models+=("$model"); paths+=("$path") ;;
    absent|changed) obsolete+=("$path") ;;
    unowned) ;;
    *) exit 1 ;;
  esac
done
# The declaration may have changed while the manifests were being read.
ready || exit 0
for i in "${!models[@]}"; do
  docker exec "$engine" ollama rm "${models[$i]}" || exit 1
  docker exec "$engine" rm -f -- "/ollama/.ollama/.dendra-manifests/${paths[$i]}" || exit 1
  printf '[ok] Removed a retired model.\n'
done
for path in "${obsolete[@]}"; do
  docker exec "$engine" rm -f -- "/ollama/.ollama/.dendra-manifests/$path" || exit 1
done
rm -f -- "$PENDING"
