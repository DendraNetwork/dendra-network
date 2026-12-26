#!/usr/bin/env bash
# Some drivers report one lost PCI device alongside the UUIDs still on the bus.
kit_card_list(){
  local raw rc=0 lost='^Unable to determine the device handle for GPU [0-9a-fA-F:.]+: (Unknown Error|GPU is lost)$'
  raw="$("$@" -L 2>&1)" || rc=$?
  if grep -Eq "$lost" <<< "$raw"; then
    local devices
    devices="$(sed -E "/$lost/d" <<< "$raw")"
    if [ -z "$devices" ]; then
      grep -Fq 'Unknown Error' <<< "$raw" && return 1
      printf 'No devices were found\n'
      return 0
    fi
    raw="$devices"
    grep -Eq '^GPU [0-9]+: .+ [(]UUID: GPU-[a-fA-F0-9-]+[)]$' <<< "$raw" || return 1
  else
    [ "$rc" = 0 ] || return 1
  fi
  printf '%s\n' "$raw"
}

# Match inventory and memory readings by UUID. Indices can change at reboot.
kit_card_memory(){
  local inventory row uuid index mb rows dirs smi
  local gpu_line='^GPU ([0-9]+): .+ [(]UUID: (GPU-[A-Za-z0-9-]+)[)]$'
  local memory_line='^(GPU-[A-Za-z0-9-]+),[[:space:]]*([0-9]{1,7})$'
  local -a time_limit=() order=()
  local -A indices=() numbers=() memory=()
  dirs="${DENDRA_NVIDIA_DIRS-/usr/lib/wsl/lib:/usr/local/nvidia/bin:/opt/nvidia/bin}"
  smi="$(PATH="$PATH${dirs:+:$dirs}" command -v nvidia-smi)" || return 1
  command -v timeout >/dev/null 2>&1 && time_limit=(timeout -k 2 30)
  if [ -n "${1:-}" ]; then inventory="$1"
  else inventory="$(kit_card_list "${time_limit[@]}" "$smi")" || return 1; fi
  if [ "$inventory" = "No devices were found" ] && [ "${2:-}" = partial ]; then return 0; fi
  while IFS= read -r row; do
    case "$row" in [[:space:]]*MIG" "*) continue ;; esac
    [[ $row =~ $gpu_line ]] || return 1
    index="${BASH_REMATCH[1]}"; uuid="${BASH_REMATCH[2]}"
    [ -z "${indices[$uuid]:-}" ] && [ -z "${numbers[$index]:-}" ] || return 1
    indices[$uuid]="$index"; numbers[$index]="$uuid"; order+=("$uuid")
  done <<< "$inventory"
  local partial="${2:-}" unavailable='^(GPU-[A-Za-z0-9-]+),[[:space:]]*(N/A|\[N/A\]|\[Not Supported\])$'
  rows="$("${time_limit[@]}" "$smi" --query-gpu=uuid,memory.total --format=csv,noheader,nounits 2>/dev/null)" || {
    [ "$partial" = partial ] || return 1
    rows=""
    for uuid in "${order[@]}"; do
      row="$("${time_limit[@]}" "$smi" --id="$uuid" --query-gpu=uuid,memory.total --format=csv,noheader,nounits 2>/dev/null)" || continue
      [[ $row == "$uuid,"* && $row != *$'\n'* ]] || return 1
      rows+="$row"$'\n'
    done
  }
  while IFS= read -r row; do
    [ -n "$row" ] || continue
    if [[ $row =~ $memory_line ]]; then
      uuid="${BASH_REMATCH[1]}"; mb="$((10#${BASH_REMATCH[2]}))"
      [ "$mb" != 0 ] || mb='?'
    elif [[ $row =~ $unavailable ]]; then uuid="${BASH_REMATCH[1]}"; mb='?'
    else return 1; fi
    [ -n "${indices[$uuid]:-}" ] && [ -z "${memory[$uuid]:-}" ] || return 1
    memory[$uuid]="$mb"
  done <<< "$rows"
  for uuid in "${order[@]}"; do
    mb="${memory[$uuid]:-?}"
    [ "$mb" != '?' ] || [ "$partial" = partial ] || return 1
    printf '%s %s %s\n' "${indices[$uuid]}" "$uuid" "$mb"
  done
}

kit_model_for_mb(){
  local mb model
  while read -r mb model; do
    if [ "$1" -ge "$mb" ]; then printf '%s\n' "$model"; return 0; fi
  done <<'MODELS'
48170 text-48gb
32113 text-32gb
24085 text-24gb
12043 text-12gb
8029 text-8gb
MODELS
  return 1
}

# The memory in MiB that the smallest work model needs free on its card. The signed miner decides with the same number
# (internal/workmodel/policy.go::classes).
kit_smallest_need_mb(){ printf '6977\n'; }

kit_card_vram(){
  local readings index uuid mb smallest=""
  readings="$(kit_card_memory "$@")" || return 1
  while read -r index uuid mb; do
    [ "$mb" != '?' ] || return 1
    if [ -z "$smallest" ] || [ "$mb" -lt "$smallest" ]; then smallest="$mb"; fi
  done <<< "$readings"
  [ -n "$smallest" ] || return 1
  printf '%s\n' "$smallest"
}

kit_model_for_vram(){
  kit_model_for_mb "$1"
}

kit_card_model(){
  local mb
  mb="$(kit_card_vram "$@")" && kit_model_for_vram "$mb"
}

kit_ram_mb(){
  local kb
  kb="$(awk -v field="${1:-MemTotal}:" '$1 == field && $3 == "kB" && $2 ~ /^[0-9]+$/ && length($2) <= 12 {print $2; exit}' "${DENDRA_MEMINFO:-/proc/meminfo}" 2>/dev/null)"
  [ -n "$kb" ] || return 1
  printf '%s\n' "$((10#$kb / 1024))"
}

# The installer budgets the judge first, then decides whether the node fits.
kit_judge_seat(){
  local ram="$1" floor="${2:-26000}"
  if [ "$ram" -ge "$floor" ]; then
    printf 'on\n'
  else
    printf 'off\n'
  fi
}

# Count physical package/core pairs among online processors. Linux also exposes
# this topology in sysfs on architectures without the x86 cpuinfo fields.
kit_judge_cpus(){
  local pct="$1" cores proc="${DENDRA_SURVEY_PROC_ROOT:-/proc}" sys="${DENDRA_SURVEY_SYS_ROOT:-/sys}"
  [[ $pct =~ ^(7[5-9]|8[0-5])$ ]] || return 1
  cores="$(awk -F: '
    /^physical id[[:space:]]*:/ {package_id = $2 + 0; have_package = ($2 ~ /^[[:space:]]*[0-9]+[[:space:]]*$/)}
    /^core id[[:space:]]*:/ {core = $2 + 0; have_core = ($2 ~ /^[[:space:]]*[0-9]+[[:space:]]*$/)}
    /^$/ {if (have_package && have_core) seen[package_id,core] = 1; have_package = have_core = 0}
    END {if (have_package && have_core) seen[package_id,core] = 1; print length(seen)}' "$proc/cpuinfo" 2>/dev/null)" || cores=0
  if [ "$cores" -eq 0 ]; then
    local cpu package_id core siblings online all_pairs=1 all_siblings=1
    local -A pairs=() sibling_groups=()
    for cpu in "$sys"/devices/system/cpu/cpu[0-9]*; do
      if [ -e "$cpu/online" ]; then
        read -r online < "$cpu/online" || return 1
        case "$online" in 0) continue ;; 1) ;; *) return 1 ;; esac
      fi
      if read -r package_id 2>/dev/null < "$cpu/topology/physical_package_id" &&
         read -r core 2>/dev/null < "$cpu/topology/core_id" &&
         [[ $package_id =~ ^[0-9]+$ && $core =~ ^[0-9]+$ ]]; then
        pairs["$package_id:$core"]=1
      else
        all_pairs=0
      fi
      # Use one form of topology for the whole count, so a partially exposed
      # package cannot be counted once by id and again by its sibling list.
      if { read -r siblings 2>/dev/null < "$cpu/topology/core_cpus_list" ||
           read -r siblings 2>/dev/null < "$cpu/topology/thread_siblings_list"; } &&
         [[ $siblings =~ ^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$ && $siblings == *[,-]* ]]; then
        sibling_groups["$siblings"]=1
      else
        all_siblings=0
      fi
    done
    if [ "$all_pairs" = 1 ]; then cores=${#pairs[@]}
    elif [ "$all_siblings" = 1 ]; then cores=${#sibling_groups[@]}
    else return 1; fi
  fi
  [ "$cores" -gt 0 ] || return 1
  local quota=$((cores * pct / 100))
  printf '%s\n' "$((quota > 0 ? quota : 1))"
}

# Docker and the driver must agree about the host PID namespace.
kit_local_engine(){
  local pid id rest
  grep -qi microsoft /proc/version && return 1
  read -r pid id rest < <(timeout 10 docker inspect --format '{{.State.Pid}} {{.Id}}' "$1") || return 1
  [[ $pid =~ ^[1-9][0-9]{0,9}$ && $id =~ ^[0-9a-f]{64}$ && $id == "$1"* && -z $rest ]] &&
    grep -Fq -- "$id" "/proc/$pid/cgroup"
}

# Print "<uuid> <MiB>" for the memory held by this project's engine processes, or
# fail. $1 engine, $2 the driver reading taken first, the rest the device filter.
# Both driver readings and the process list must agree before and after.
kit_engine_held(){
  local engine="$1" gpu="$2" pids apps after key pid mb unused row
  shift 2
  local -A owned=() held=() matched=()
  local allocation='^(GPU-[a-fA-F0-9-]+), *([0-9]{1,10}), *([0-9]{1,7})$'
  pids="$(timeout 10 docker top "$engine" -eo pid)" || return 1
  while read -r pid unused; do
    [ "$pid" != PID ] || continue
    [[ $pid =~ ^[1-9][0-9]{0,9}$ && -z $unused ]] || return 1
    owned[$pid]=1
  done <<< "$pids"
  apps="$(timeout 30 nvidia-smi --query-compute-apps=gpu_uuid,pid,used_gpu_memory "$@" --format=csv,noheader,nounits)" || return 1
  while IFS= read -r row; do
    [ -n "$row" ] || continue
    [[ $row =~ $allocation ]] || return 1
    key="${BASH_REMATCH[1]}"; pid="${BASH_REMATCH[2]}"; mb="$((10#${BASH_REMATCH[3]}))"
    [ -n "${owned[$pid]:-}" ] || continue
    [ -z "${matched[$key,$pid]:-}" ] || return 1
    matched[$key,$pid]=1
    held[$key]=$(( ${held[$key]:-0} + mb ))
  done <<< "$apps"
  after="$(timeout 10 docker top "$engine" -eo pid)" || return 1
  [ "$after" = "$pids" ] || return 1
  after="$(timeout 30 nvidia-smi --query-gpu=uuid,memory.total,memory.free "$@" --format=csv,noheader,nounits)" || return 1
  [ "$after" = "$gpu" ] || return 1
  for key in "${!held[@]}"; do printf '%s %s\n' "$key" "${held[$key]}"; done
}

# Print free memory plus allocations owned by this project's engine. Ask for
# numeric process IDs and memory only. An unread attribution stays unread.
kit_available_memory(){
  local kit="$1" project="$2" gpu engine rows key mb free total row
  local dirs="${DENDRA_NVIDIA_DIRS-/usr/lib/wsl/lib:/usr/local/nvidia/bin:/opt/nvidia/bin}"
  local PATH="$PATH${dirs:+:$dirs}"
  local -a device_filter=()
  if [ -n "${3:-}" ]; then
    [[ $3 =~ ^GPU-[a-fA-F0-9-]+$ ]] || return 1
    device_filter=(--id="$3")
  fi
  local -A held=()
  local device='^(GPU-[a-fA-F0-9-]+), *([0-9]{1,7}), *([0-9]{1,7})$'
  gpu="$(timeout 30 nvidia-smi --query-gpu=uuid,memory.total,memory.free "${device_filter[@]}" --format=csv,noheader,nounits)" || return 1
  # A pause can precede the engine unloading its model. Count only proven
  # allocations. On a paused slot a failed attribution is not a failed reading:
  # the driver's free memory is still a lower bound, so it is used as it is.
  if engine="$(timeout 10 docker ps -q --filter "label=com.docker.compose.project.working_dir=$kit" \
    --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=ollama --filter label=com.docker.compose.oneoff=False)"; then
    if [ -n "$engine" ]; then
      if [[ $engine =~ ^[0-9a-f]{12}$ ]] && kit_local_engine "$engine" &&
         rows="$(kit_engine_held "$engine" "$gpu" "${device_filter[@]}")"; then
        while read -r key mb; do
          [ -z "$key" ] || held[$key]="$mb"
        done <<< "$rows"
      elif [ "${4:-}" = paused ]; then
        engine=""
      else
        return 1
      fi
    fi
  elif [ "${4:-}" = paused ]; then
    engine=""
  else
    return 1
  fi
  while IFS= read -r row; do
    [[ $row =~ $device ]] || return 1
    key="${BASH_REMATCH[1]}"; total="$((10#${BASH_REMATCH[2]}))"; free="$((10#${BASH_REMATCH[3]} + ${held[$key]:-0}))"
    [ "$total" -gt 0 ] && [ "$free" -le "$total" ] || return 1
    if [ -n "$engine" ] && [ -z "${held[$key]+set}" ] && [ "${4:-}" != paused ]; then free='?'; fi
    printf '%s %s %s\n' "$key" "$total" "$free"
  done <<< "$gpu"
}

# Use the immutable local image of the installed container for a daily check.
kit_running_image(){
  local container image
  container="$(timeout 10 docker ps -aq --no-trunc --filter "label=com.docker.compose.project.working_dir=$1" \
    --filter "label=com.docker.compose.project=$2" --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False)" || return 1
  [[ $container =~ ^[0-9a-f]{64}$ ]] || return 1
  image="$(timeout 10 docker inspect --type container --format '{{.Image}}' "$container")" || return 1
  [[ $image =~ ^sha256:[0-9a-f]{64}$ ]] && printf '%s\n' "$image"
}

# The signed miner image owns the daily observations in the hardware volume.
kit_work_model(){
  local kit="$1" project="$2" image="$3" card="$4" first="$5" inventory="$6" measured="" rows index uuid total free
  local -A readings=()
  local -a flags=()
  [[ $project =~ ^dendra-miner-mainnet(-g([1-9]|[1-5][0-9]|6[0-3]))?$ && $image =~ ^([a-z0-9][A-Za-z0-9._/:-]*@)?sha256:[0-9a-f]{64}$ ]] || return 1
  if measured="$(kit_available_memory "$kit" "$project" "$card" "${8:-}" 2>/dev/null)"; then
    while read -r uuid total free; do readings[$uuid,$total]="$free"; done <<< "$measured"
  fi
  rows="$(while read -r index uuid total; do
    [ -n "$uuid" ] || continue
    [ -z "$card" ] || [ "$uuid" = "$card" ] || continue
    printf '%s %s %s\n' "$uuid" "$total" "${readings[$uuid,$total]:-?}"
  done <<< "$inventory")"
  [ "$first" != 1 ] || flags+=(--first-install)
  if [[ ${7:-} =~ ^text-(8|12)gb$ ]]; then flags+=(--installed-small "$7"); fi
  timeout 120 docker run --rm -i --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    -v "dendra-mainnet${project#dendra-miner-mainnet}-hw-detail:/data/hw" --entrypoint /usr/local/bin/dendra-miner \
    "$image" probe --daily-budget "${flags[@]}" --out /data/hw <<< "$rows"
}
