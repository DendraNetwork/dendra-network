#!/usr/bin/env bash
# Bring back a miner that an interrupted update left off. Sourced by install.sh and kit_update.sh.
#
# Compose creates the new container, stops the old one, and starts the new one only when the model initializer has ended.
# A run cut in between leaves a container that Docker created and never started, and Docker does not start it at boot.
# A miner stopped in the app or with control.sh stop has its mark, app/stopped-<slot>, and is left alone here. One that somebody
# stopped with docker stop in the middle of an update looks like one the update stopped, and is started again.

# Docker can take a command and never answer. A run that waited for it would keep the update lock, and with it every later visit.
# DOCKER_DOWNLOAD_LIMIT=0 leaves a download its time where a person waits for it. Without the program or timeout, a call to docker
# stays what it was.
if type -P docker >/dev/null 2>&1 && type -P timeout >/dev/null 2>&1; then
docker(){
  local limit=120
  local -a foreground=()
  case "${1:-}" in run|pull|build|create) limit="${DOCKER_DOWNLOAD_LIMIT:-7200}" ;; exec|stop|restart) limit=600 ;; esac
  [ "$limit" != 0 ] || { command docker "$@"; return; }
  # On a terminal the command stays in the foreground, so that Ctrl-C reaches it.
  if { : < /dev/tty; } 2>/dev/null; then foreground=(--foreground); fi
  timeout "${foreground[@]}" -k 5 "$limit" docker "$@"
}
fi

# judge_miner_runs <kit directory> <network> -> 0 when the miner of the first card runs, 1 when it does not, 2 when Docker does
# not answer. That miner holds the judge of the machine, whatever the other cards do.
judge_miner_runs(){
  local rows
  rows="$(docker ps -q --filter "label=com.docker.compose.project.working_dir=$1" --filter "label=com.docker.compose.project=dendra-miner-$2" \
    --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False)" || return 2
  [ -n "$rows" ]
}

# start_left_containers <kit directory> [slots] -> 1 when a miner is left off, 0 otherwise. A Docker that does not answer is
# not a miner left off: the run that calls this says so itself.
# The slots are those whose miner ran before the update. For them alone, the old container that was stopped and not yet
# removed is started when no newer one can be.
start_left_containers(){
  local kit="$1" before=" ${2:-} " rows running id project service state wanted slot want left=0
  # An old project can still own the device this kit would start on.
  local projects='^dendra-miner-(mainnet|testnet)(-g([1-9]|[1-5][0-9]|6[0-3]))?$'
  rows="$(docker ps -a --no-trunc --filter "label=com.docker.compose.project.working_dir=$kit" \
    --filter label=com.docker.compose.oneoff=False \
    --format '{{.ID}} {{.Label "com.docker.compose.project"}} {{.Label "com.docker.compose.service"}} {{.State}}' 2>/dev/null)" || return 0
  # The order Compose follows: the network holders, the engines, the node, then the miner.
  for state in created exited; do
    for wanted in node-net card-net ollama ollama-cpu node node-rpc-socket node-share node-link node-observer miner; do
      [ "$state" = created ] || [ "$wanted" = miner ] || continue
      while read -r id project service want; do
        [[ $service == "$wanted" && $want == "$state" && $id =~ ^[a-f0-9]{12,64}$ && $project =~ $projects ]] || continue
        slot="${BASH_REMATCH[3]:-0}"
        [ "$wanted" != miner ] || [ ! -e "${ROOT_DIR:-${CHAINDIR:-}}/app/stopped-$slot" ] || continue
        [ "$state" = created ] || [[ $before == *" $slot "* ]] || continue
        running="$(docker ps -q --filter "label=com.docker.compose.project=$project" \
          --filter "label=com.docker.compose.service=$service" --filter label=com.docker.compose.oneoff=False 2>/dev/null)" || return 0
        [ -z "$running" ] || continue
        if docker start "$id" </dev/null >/dev/null 2>&1; then
          [ "$wanted" != miner ] || say "[kit-update] the miner of slot $slot runs again from the container the interrupted update left."
        elif [ "$wanted" = miner ]; then left=1; fi
      done <<< "$rows"
    done
  done
  return "$left"
}
