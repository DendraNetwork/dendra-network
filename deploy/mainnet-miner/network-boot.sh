#!/usr/bin/env bash
# Docker restores the containers independently. Retry only a recorded network join failure.
recover_networks() (
  set -u
  local network=$1 root=$2 app=$2/app issues='' last=$2/app/network-pending kit clone
  kit=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P) || return 1
  local projects="^dendra-miner-$network(-g([1-9]|[1-5][0-9]|6[0-3]))?$"
  local format='{{.Id}} {{index .Config.Labels "com.docker.compose.project"}} {{index .Config.Labels "com.docker.compose.service"}} {{.State.Status}} {{.HostConfig.NetworkMode}} {{.HostConfig.RestartPolicy.Name}} keys={{range .Mounts}}{{if eq .Destination "/data/keys"}}{{.Name}}{{end}}{{end}} {{.Name}} {{json .State.Error}}'
  local workdir=${3:-$kit}
  pending(){
    [[ $issues != *"$1"$'\n'* ]] || return 0
    if ! grep -Fxq -- "$1" "$last" 2>/dev/null; then
      echo "$(date -u +%FT%TZ) [network] $1" | bash "$kit/update-schedule.sh" --log "$root/kit-update.log"
    fi
    issues+="$1"$'\n'
  }
  start_ready(){
    flock -n 9 || return 1
    scan "$1"
  } 9<"$root/.kit-update.lock"

  # Repeat the same checks under the lock for the one row we intend to start.
  scan(){
    local target=${1:-} ids rows id project service status mode policy keys name error slot dir holder owner row users
    local -A seen=() names=() states=()
    local -a containers
    if [[ -e $root/.kit-update.pending ]]; then pending "A kit update is pending."
    elif [[ -e $root/memtest.window ]]; then pending "A memory test is pending."
    elif ! clone=$(cat "$app/kit-clone") || [[ $clone/deploy/mainnet-miner != "$kit" ]]; then pending "Check the installed kit path."
    elif ! ids=$(docker ps -aq --no-trunc --filter "label=com.docker.compose.project.working_dir=$workdir" --filter label=com.docker.compose.oneoff=False) ||
         [[ -z $ids ]] || ! mapfile -t containers <<< "$ids" || ! rows=$(docker inspect --type container --format "$format" "${containers[@]}") || [[ -z $rows ]]; then
      pending "Cannot read the kit containers."
    else
      while read -r id project service status mode policy keys name error; do
        [[ $project =~ $projects ]] || continue
        if [[ ! $id =~ ^[a-f0-9]{64}$ || ! $service =~ ^[a-z0-9-]+$ || -v seen[$project/$service] ]]; then
          pending "Invalid or duplicate service in $project."
          return 0
        fi
        seen[$project/$service]=$id
        names[$id]=${name#/}
        states[$id]=$status
      done <<< "$rows"
      if [[ -n $target && $'\n'$rows$'\n' != *$'\n'"$target"$'\n'* ]]; then
        pending "The container settings changed before recovery."
        return 0
      fi
      while read -r row; do
        [[ -z $target || $row == "$target" ]] || continue
        read -r id project service status mode policy keys name error <<< "$row"
        [[ $status == exited && $policy == unless-stopped && $mode == container:* && $project =~ $projects ]] || continue
        slot=${BASH_REMATCH[2]:-0}
        case $slot/$service in
          0/miner|0/node|0/node-observer|0/node-rpc-socket) holder=node-net; dir=$root ;;
          0/*) continue ;;
          */miner|*/node-link) holder=card-net; dir=$root/gpu/$slot ;;
          *) continue ;;
        esac
        [[ $service != miner || ! -e $app/stopped-$slot ]] || continue
        owner=${mode#container:}
        [[ $owner =~ ^[a-f0-9]{64}$ ]] || continue
        local join='"cannot join network namespace of a non running container: container '
        case $error in
          "\"cannot join network of a non running container: $owner\""|"\"cannot join network namespace of a non running container: $owner\"") ;;
          "$join$owner is "?*'"') ;;
          "$join${names[$owner]:-} is "?*'"') [[ -n ${names[$owner]:-} ]] || continue ;;
          "\"No such container: $owner\""|"\"joining network namespace of container: No such container: $owner\"") ;;
          *) continue ;;
        esac
        if [[ ! -v seen[$project/$holder] ]]; then pending "$project needs $holder."
        elif [[ ${seen[$project/$holder]} != "$owner" ]]; then
          pending "$project has a new $holder id. Run args=\$(sed -n 's/^DENDRA_INSTALL_ARGS=//p' $root/.env) && test -n \"\$args\" && bash $kit/install.sh \$args --yes"
        elif [[ $error == *"No such container:"* ]]; then pending "$project/$service lost $holder."
        elif [[ ${states[$owner]} != running ]]; then pending "$project/$service is waiting for $holder."
        elif [[ $slot != 0 && $service == miner && -e $dir/.card-slot-paused ]]; then pending "$project is paused."
        elif [[ $slot != 0 && $service == miner && -e $root/.card-slot-$slot.pending ]]; then pending "$project awaits card confirmation."
        elif [[ $service == miner ]] && { [[ $keys != "keys=dendra-${project#dendra-miner-}-miner-keys" ]] ||
             ! users=$(docker ps -aq --no-trunc --filter "volume=${keys#keys=}") || [[ $users != "$id" ]]; }; then
          pending "$project needs exclusive use of its key volume."
        elif [[ -z $target ]]; then
          start_ready "$row" || return 1
        else
          docker start "$id" >/dev/null || pending "Could not start $project/$service."
        fi
      done <<< "$rows"
    fi
    return 0
  }
  scan || return 1
  if [[ -n $issues ]]; then printf '%s' "$issues" > "$last"; return 1; fi
  rm -f -- "$last" || return 1
  local pid=${4:-/run/docker.pid} socket=${5:-/run/docker.sock}
  if [[ -e $socket ]]; then touch -r "$socket" "$app/network-socket" || return 1; fi
  if [[ -e $pid ]]; then touch -r "$pid" "$app/network-checked"; else touch "$app/network-checked"; fi
)

usage(){
  local kit found='' root distro=''
  kit=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P) || exit 2
  for root in "${HOME:-}"/dendra-miner/*/; do
    if grep -Fxqs DENDRA_NETWORK=mainnet "$root.env"; then found=${root%/}; break; fi
  done
  # On a Windows PC the command starts with wsl.exe, which PowerShell and the WSL shell both find.
  [[ -z $found ]] || distro=$(sed -n 's/^DENDRA_WSL_DISTRO=//p' "$found/.env")
  distro=${distro:-${WSL_DISTRO_NAME:-}}
  [[ $distro =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] && distro="wsl.exe -d $distro --exec " || distro=''
  {
    echo "$1"
    echo "This script starts the mainnet miner's containers again when Docker restarted them in the wrong order."
    echo "It needs the installed folder, the one that holds the miner's .env file. Run:"
    echo "  ${distro}bash $kit/network-boot.sh ${found:-$HOME/dendra-miner/dendra}"
    [[ -n $found ]] || echo "No installed mainnet miner was found in ${HOME:-}/dendra-miner. If you installed with --dir, use that folder and its chain folder."
  } >&2
  exit 2
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  case ${1:-} in
    '') usage "No installed folder was given." ;;
    -h|--help) usage "How to use network-boot.sh:" ;;
  esac
  [[ $# == 1 || $# == 3 ]] || usage "$# arguments were given. One is needed: the installed folder."
  [[ -d $1 ]] || usage "There is no folder $1."
  [[ -r $1/.env ]] || usage "$1 has no readable .env file, so no miner is installed there."
  grep -Fxqs DENDRA_NETWORK=mainnet "$1/.env" || usage "$1/.env does not select the mainnet (DENDRA_NETWORK=mainnet)."
  [[ -d $1/app ]] || usage "$1 has no app folder, so its installation did not finish."
  recover_networks mainnet "$1" "" "${2:-}" "${3:-}" && exit 0
  # The scheduled run passes three arguments and only writes the log. A person sees the reason here.
  if [[ $# == 1 ]]; then
    echo "The containers could not all be checked or started. The reason is also in $1/kit-update.log:" >&2
    cat "$1/app/network-pending" >&2 2>/dev/null || echo "Another update may be running. Try again in a few minutes." >&2
  fi
  exit 1
fi
