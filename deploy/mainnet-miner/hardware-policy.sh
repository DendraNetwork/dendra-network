#!/usr/bin/env bash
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
  if [ "$#" -gt 0 ]; then inventory="$1"
  else inventory="$("${time_limit[@]}" "$smi" -L 2>/dev/null)" || return 1; fi
  while IFS= read -r row; do
    case "$row" in [[:space:]]*MIG" "*) continue ;; esac
    [[ $row =~ $gpu_line ]] || return 1
    index="${BASH_REMATCH[1]}"; uuid="${BASH_REMATCH[2]}"
    [ -z "${indices[$uuid]:-}" ] && [ -z "${numbers[$index]:-}" ] || return 1
    indices[$uuid]="$index"; numbers[$index]="$uuid"; order+=("$uuid")
  done <<< "$inventory"
  rows="$("${time_limit[@]}" "$smi" --query-gpu=uuid,memory.total --format=csv,noheader,nounits 2>/dev/null)" || return 1
  while IFS= read -r row; do
    [[ $row =~ $memory_line ]] || return 1
    uuid="${BASH_REMATCH[1]}"; mb="$((10#${BASH_REMATCH[2]}))"
    [ -n "${indices[$uuid]:-}" ] && [ -z "${memory[$uuid]:-}" ] || return 1
    memory[$uuid]="$mb"
  done <<< "$rows"
  for uuid in "${order[@]}"; do
    [ -n "${memory[$uuid]:-}" ] || return 1
    printf '%s %s %s\n' "${indices[$uuid]}" "$uuid" "${memory[$uuid]}"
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

kit_card_vram(){
  local readings index uuid mb smallest=""
  readings="$(kit_card_memory "$@")" || return 1
  while read -r index uuid mb; do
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
