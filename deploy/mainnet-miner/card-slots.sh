#!/usr/bin/env bash
# shellcheck disable=SC2034,SC2154  # install.sh shares the slot arrays and installation settings.
# shellcheck disable=SC2004  # SLOT_MODELS and SLOT_VRAM are associative (declared in install.sh): the key needs its dollar sign.
# Slot zero keeps the original keyring and project. Further slots have their own volumes.
select_card_slots(){
  local saved="$1" request="$2" inventory="$3" index uuid mb key prior
  local rows model
  local -a requested=() previous=() candidates=()
  local -A by_index=() wanted=() bound=()
  SLOT_UUIDS=(""); SLOT_MODELS=(); SLOT_VRAM=(); SLOT_CARDS=""
  if [ -z "$saved$request" ]; then
    [ "$NETWORK:$NO_GPU" = mainnet:0 ] && [ "$GPU_N" -gt 1 ] || return 0
    request=all
  fi
  [ "$NETWORK" = mainnet ] && [ "$NO_GPU" = 0 ] || refuse "--gpus needs a mainnet miner with GPU access"
  [ -n "$request" ] || request="$saved"
  [[ $request =~ ^(all|[0-9]+(,[0-9]+)*|GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*)$ ]] || refuse "invalid --gpus selection. Use all, card numbers or card identifiers from nvidia-smi -L"
  if [ -n "$saved" ]; then
    [[ $saved =~ ^GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*$ ]] || refuse "the recorded card list is unreadable"
    IFS=, read -ra previous <<< "$saved"
    for prior in "${previous[@]}"; do
      [ -z "${bound[$prior]:-}" ] || refuse "duplicate card in the recorded slot list"
      bound[$prior]=1; SLOT_MODELS[$prior]=absent
    done
  fi
  if [ "$inventory" = "No devices were found" ] && [ -n "$saved" ]; then rows=""
  elif ! rows="$(kit_card_memory "$inventory" "${saved:+partial}")"; then
    [ -n "$saved" ] || card_refusal "could not select a model because card memory is unread"
    [ "${#previous[@]}" -le 1 ] || [ "$OWNER_SIGNS" = 0 ] || refuse "one signing owner can register only one miner"
    [ "$request" = all ] || [ "$request" = "$saved" ] || refuse "the inventory cannot verify a new card selection"
    SLOT_UUIDS=("${previous[@]}"); SLOT_CARDS="$saved"; slot_readings=""; inventory_unread=1
    local slot dir
    for slot in "${!previous[@]}"; do
      dir="$ROOT_DIR"; [ "$slot" = 0 ] || dir="$dir/gpu/$slot"
      if [ -f "$dir/.env" ] && [ ! -f "$dir/.card-slot-paused" ]; then SLOT_MODELS[${previous[slot]}]=unread; fi
    done
    say "The inventory is unread. Keeping the installed card bindings. Check the driver with nvidia-smi -L and retry when all cards appear."
    return 0
  fi
  slot_readings="$rows"
  while read -r index uuid mb; do
    [ -n "$uuid" ] || continue
    [[ $uuid =~ ^GPU-[0-9a-f-]+$ ]] || refuse "invalid NVIDIA card UUID"
    by_index[$index]="$uuid"
    if [ "$mb" = '?' ]; then
      [ -n "${bound[$uuid]:-}" ] || { say "Card $uuid is waiting for a memory reading. Check the driver with nvidia-smi and retry when memory appears."; continue; }
      SLOT_MODELS[$uuid]=unread
    elif model="$(kit_model_for_mb "$mb")"; then
      SLOT_MODELS[$uuid]="$model"; SLOT_VRAM[$uuid]="$mb"
    else
      say "Card $uuid has no supported model at $mb MiB and will be left out. A work card needs at least 8029 MiB total. Check the installed cards with nvidia-smi."
      SLOT_MODELS[$uuid]=absent
      continue
    fi
    candidates+=("$mb $uuid")
  done <<< "$rows"
  if [ "$request" = all ]; then
    # Slot zero gets the largest card that fits. The UUID breaks ties across reboots.
    if [ "${#candidates[@]}" -gt 0 ]; then
      mapfile -t requested < <(printf '%s\n' "${candidates[@]}" | LC_ALL=C sort -k1,1nr -k2,2 | cut -d' ' -f2)
    fi
  else
    IFS=, read -ra requested <<< "$request"
  fi
  SLOT_UUIDS=("${previous[@]}")
  for key in "${requested[@]}"; do
    uuid="$key"; [[ $key == GPU-* ]] || uuid="${by_index[$key]:-}"
    [ -n "$uuid" ] && [ -n "${SLOT_MODELS[$uuid]:-}" ] || refuse "selected card $key is missing"
    [ -z "${wanted[$uuid]:-}" ] || refuse "card $uuid is selected twice"
    wanted[$uuid]=1
    [ -n "${bound[$uuid]:-}" ] || [ "${SLOT_MODELS[$uuid]}" = absent ] || SLOT_UUIDS+=("$uuid")
  done
  for prior in "${previous[@]}"; do
    [ "$request" = all ] || [ -n "${wanted[$prior]:-}" ] || refuse "existing slot for $prior is missing from this selection"
  done
  if [ "${#SLOT_UUIDS[@]}" = 0 ]; then
    if [ "$request" = all ] && [ "${JUDGE:-}" = on ] && [ "${moving_shared:-0}" = 0 ]; then
      SLOT_UUIDS=(""); GPU_N=0; GPU_STATE=off
      return 0
    fi
    card_refusal "none of the selected cards can serve a supported model"
  fi
  [ "${#SLOT_UUIDS[@]}" -le 64 ] || refuse "the miner supports up to 64 card slots, but ${#SLOT_UUIDS[@]} were selected"
  if [ "${#SLOT_UUIDS[@]}" -gt 1 ] && [ "$OWNER_SIGNS" = 1 ]; then
    card_refusal "one signing owner can register only one miner. Use a payout wallet for multiple cards"
  fi
  # shellcheck disable=SC2034  # read by install.sh, which sources this file
  SLOT_CARDS="$(IFS=,; echo "${SLOT_UUIDS[*]}")"
}

# An empty $root/app/stopped-<slot> records an owner stop until the kit starts that miner.
miner_stop_marker(){
  local app="$1/app" slot="$2"
  [[ ! -L $app && $slot =~ ^([0-9]|[1-5][0-9]|6[0-3])$ ]] || return 1
  case "$3" in
    stop)
      [[ -d $app ]] || mkdir -m 700 "$app" || return 1
      [[ ! -L $app/stopped-$slot ]] && touch "$app/stopped-$slot" ;;
    start) rm -f -- "$app/stopped-$slot" ;;
    *) return 1 ;;
  esac
}

# Stop also covers miners that exited before the owner asked.
running_kit_miners(){
  local kit="$1" rows id project slot
  shift
  rows="$(docker ps "$@" --filter "label=com.docker.compose.project.working_dir=$kit" \
    --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False \
    --format '{{.ID}} {{.Label "com.docker.compose.project"}}')" || return 1
  [ -n "$rows" ] || return 0
  while read -r id project; do
    slot=0
    if [[ $project =~ ^dendra-miner-mainnet-g([1-9]|[1-5][0-9]|6[0-3])$ ]]; then
      slot="${BASH_REMATCH[1]}"
    elif [ "$project" != dendra-miner-mainnet ]; then
      continue
    fi
    [[ $id =~ ^[0-9a-f]{12}$ ]] || return 1
    printf '%s %s\n' "$id" "$slot"
  done <<< "$rows"
}

slot_confirmed_absent(){
  local uuid="$1" rows
  [ -n "$uuid" ] && rows="$(kit_card_memory "" partial)" || return 1
  ! awk -v uuid="$uuid" '$2==uuid { found=1 } END { exit !found }' <<< "$rows"
}

# A scheduled visit can resume only a slot that the installer itself left unfinished or paused.
slot_waiting(){
  local root="$1" slot="$2" uuid="$3" dir="$1" file
  [ "$slot" = 0 ] || dir="$root/gpu/$slot"
  for file in "$root/.card-slot-$slot.pending" "$dir/.card-slot-paused"; do
    [[ -f $file && ! -L $file ]] && [ "$(cat -- "$file")" = "$uuid" ] && return 0
  done
  return 1
}

# Stop work only in the project bound to this installation. The primary miner also serves its CPU judge.
pause_card_slot(){
  local slot="$1" uuid="$2" dir="$ROOT_DIR" project="dendra-miner-mainnet" rows id service
  if [ "$slot" != 0 ]; then dir="$dir/gpu/$slot"; project="$project-g$slot"; fi
  [ ! -L "$ROOT_DIR/gpu" ] && [ ! -L "$dir" ] || refuse "the directory of card slot $slot is a symbolic link"
  if [ -e "$dir/.env" ]; then
    [ "$(installed_setting "$dir/.env" DENDRA_GPU_UUID)" = "$uuid" ] || refuse "slot $slot has a different card binding"
  fi
  mkdir -p "$dir" || return 1
  printf '%s\n' "$uuid" | put_file "$ROOT_DIR/.card-slot-$slot.pending" 0600 || return 1
  rows="$(docker ps --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
    --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.oneoff=False \
    --format '{{.ID}} {{.Label "com.docker.compose.service"}}')" || return 1
  local -a ids=()
  while read -r id service; do
    [ -n "$id" ] || continue
    [[ $id =~ ^[0-9a-f]{12}$ ]] || return 1
    case "$service" in ollama|hw-reader|model-init) ids+=("$id") ;; miner) [ "$slot" = 0 ] || ids+=("$id") ;; esac
  done <<< "$rows"
  [ "${#ids[@]}" = 0 ] || docker stop "${ids[@]}" || return 1
  printf '%s\n' "$uuid" | put_file "$dir/.card-slot-paused" 0600 && rm -f -- "$ROOT_DIR/.card-slot-$slot.pending"
}

card_engine(){
  docker ps -q --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
    --filter "label=com.docker.compose.project=$1" --filter label=com.docker.compose.service=ollama \
    --filter label=com.docker.compose.oneoff=False
}

# Query the running engine independently. An unreachable Docker daemon supplies no card evidence.
card_engine_failed(){
  local project="$1" uuid="$2" id listing
  id="$(card_engine "$project")" || return 1
  [[ $id =~ ^[0-9a-f]{12}$ ]] || return 1
  listing="$(kit_card_list timeout 15 docker exec "$id" nvidia-smi)" || return 1
  [[ $listing == "No devices were found" || $listing == "GPU "* ]] || return 1
  if [ "$listing" = "No devices were found" ]; then return 0; fi
  local row found=0
  while IFS= read -r row; do
    case "$row" in [[:space:]]*MIG" "*) continue ;; esac
    [[ $row =~ ^GPU\ [0-9]+:\ .+\ \(UUID:\ (GPU-[a-fA-F0-9-]+)\)$ ]] || return 1
    [ "${BASH_REMATCH[1]}" != "$uuid" ] || return 1
    found=1
  done <<< "$listing"
  [ "$found" = 1 ]
}

card_disk_fits(){
  check_mainnet_disk
  if [ "$moving_shared" = 1 ] || [ "$card_visit" = 1 ]; then
    [ "$NODE_MODE" != off ] || [ "$(installed_setting "$ROOT_ENV" DENDRA_NODE_MODE)" != on ] ||
      refuse "the disk budget cannot keep the installed node"
  fi
}

# The 8 GiB class was measured during generation. Larger cards have an additional allowance.
slot_ram_mb(){
  local memory="${SLOT_VRAM[$1]:-}"
  if [[ $memory =~ ^[0-9]+$ ]] && (( memory < 16384 )); then echo 2560; else echo 3584; fi
}

# Budget the GPU engine, miner, inventory and hardware reader against measured host memory.
fit_card_slots(){
  local -a proposed=("${SLOT_UUIDS[@]}") kept=()
  local -a previous=()
  local card slot available reserve=2048 active=0 added=0 cost reason detail diagnostic judge_reserve=0
  local installed="${1-$saved_cards}"
  [ -z "$installed" ] || IFS=, read -ra previous <<< "$installed"
  kept=("${previous[@]}")
  for card in "${kept[@]}"; do
    [ "${SLOT_MODELS[$card]}" = absent ] || active=$((active + $(slot_ram_mb "$card")))
  done
  if [ "$JUDGE" = on ]; then
    judge_reserve=$((19 * 1024))
    # An installed judge keeps the limit it was already granted.
    if [ "$card_visit" = 1 ] || [ "$INSTALLED_JUDGE" = on ]; then judge_reserve="$JUDGE_AVAILABLE"; fi
    reserve=$((reserve + judge_reserve))
  fi
  [ "$NODE_MODE" != on ] || reserve=$((reserve + 3264))
  available="$(kit_ram_mb MemAvailable)" || available=""
  if [ -n "$available" ] && [ ! -f "$ROOT_ENV" ]; then available=$((available - reserve)); fi
  for ((slot=${#previous[@]}; slot<${#proposed[@]}; slot++)); do
    card="${proposed[slot]}"
    SLOT_UUIDS=("${kept[@]}" "$card")
    cost="$(slot_ram_mb "$card")"
    reason=""; detail=""
    # The reason is kept and compared from one visit to the next: the memory read on this visit stays out of it.
    if [[ -z $available || -z $RAM_MB ]]; then
      reason="system memory could not be read"
      detail="Check free -m for total and available memory; $cost MiB are needed for this card"
    elif (( active + cost + reserve > RAM_MB || added + cost > available )); then
      reason="there is too little available RAM"
      detail="$RAM_MB MiB total, $((active + cost + reserve)) MiB needed, $available MiB after reserves, $((added + cost)) MiB needed for new cards. Close other programs and check free -m"
    elif ! diagnostic="$(card_disk_fits 2>&1)"; then
      # The diagnostic carries its own help lines. Its first line is the reason.
      reason="${diagnostic#install refused: }"; reason="${reason%%$'\n'*}"
    fi
    if [ -n "$reason" ]; then
      if [ "$moving_shared" != 0 ]; then
        [ -z "$detail" ] || say "$detail."
        card_refusal "$reason for card $card"
      fi
      [ "$discover_cards" = all ] || refuse "cannot add card $card because $reason${detail:+ ($detail)}"
      say "Card $card is waiting because $reason${detail:+ ($detail)}."
      continue
    fi
    kept+=("$card"); active=$((active + cost)); added=$((added + cost))
  done
  if [ "${#kept[@]}" = 0 ] && [ "$JUDGE" = on ] && [ -z "$JUDGE_REQUEST" ] && [ "$INSTALLED_JUDGE" != on ]; then
    SLOT_UUIDS=("${proposed[@]}")
    return 1
  fi
  SLOT_UUIDS=("${kept[@]}")
  [ "${#kept[@]}" -gt 0 ] || card_refusal "no selected model fits: $reason"
  SLOT_CARDS="$(IFS=,; echo "${kept[*]}")"
  if [ "$JUDGE" = on ] && [ "$INSTALLED_JUDGE" != on ] && [ "$card_visit" = 0 ] && [ -n "$RAM_MB" ]; then
    local limit=$((RAM_MB - active - reserve + 19 * 1024))
    (( limit >= 19 * 1024 )) || refuse "there is too little RAM for the installed cards and judge"
    (( limit >= JUDGE_AVAILABLE )) || JUDGE_AVAILABLE="$limit"
  fi
}
