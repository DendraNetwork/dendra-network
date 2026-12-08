#!/usr/bin/env bash
# Slot zero keeps the original keyring and project. Further slots have their own volumes.
select_card_slots(){
  local saved="$1" request="$2" inventory="$3" index uuid mb key prior
  local -a available=() requested=() selected=() previous=()
  local -A by_index=() wanted=()
  SLOT_UUIDS=(""); SLOT_MODELS=(); SLOT_CARDS=""
  [ -n "$saved$request" ] || return 0
  [ "$NETWORK" = mainnet ] && [ "$NO_GPU" = 0 ] || refuse "--gpus needs a mainnet miner with GPU access"
  [ -n "$request" ] || request="$saved"
  [[ $request =~ ^(all|[0-9]+(,[0-9]+)*|GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*)$ ]] || refuse "invalid --gpus selection"
  local rows
  rows="$(kit_card_memory "$inventory")" || refuse "cannot match the selected cards to their memory readings"
  while read -r index uuid mb; do
    [[ $uuid =~ ^GPU-[0-9a-f-]+$ ]] || refuse "invalid NVIDIA card UUID"
    available+=("$uuid"); by_index[$index]="$uuid"
    # shellcheck disable=SC2004  # SLOT_MODELS is an associative array declared in install.sh: the key is the value of $uuid
    SLOT_MODELS[$uuid]="$(kit_model_for_mb "$mb")"
  done <<< "$rows"
  if [ "$request" = all ]; then requested=("${available[@]}")
  else IFS=, read -ra requested <<< "$request"; fi
  for key in "${requested[@]}"; do
    uuid="$key"; [[ $key == GPU-* ]] || uuid="${by_index[$key]:-}"
    [ -n "$uuid" ] && [ -n "${SLOT_MODELS[$uuid]:-}" ] || refuse "selected card $key is missing or has no supported model"
    [ -z "${wanted[$uuid]:-}" ] || refuse "card $uuid is selected twice"
    wanted[$uuid]=1; selected+=("$uuid")
  done
  SLOT_UUIDS=()
  if [ -n "$saved" ]; then
    [[ $saved =~ ^GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*$ ]] || refuse "the recorded card list is unreadable"
    IFS=, read -ra previous <<< "$saved"
    for prior in "${previous[@]}"; do
      [ "${wanted[$prior]:-}" = 1 ] || refuse "existing slot for $prior is missing from this selection"
      SLOT_UUIDS+=("$prior"); wanted[$prior]=kept
    done
  fi
  for uuid in "${selected[@]}"; do
    [ "${wanted[$uuid]}" = kept ] || SLOT_UUIDS+=("$uuid")
  done
  [ "${#SLOT_UUIDS[@]}" -le 64 ] || refuse "the miner supports up to 64 card slots"
  if [ "${#SLOT_UUIDS[@]}" -gt 1 ] && [ "$OWNER_SIGNS" = 1 ]; then
    refuse "one signing owner can register only one miner. Use a payout wallet for multiple cards"
  fi
  # shellcheck disable=SC2034  # read by install.sh, which sources this file
  SLOT_CARDS="$(IFS=,; echo "${SLOT_UUIDS[*]}")"
}

# List the running mainnet miners created by this clone.
running_kit_miners(){
  local kit="$1" rows id project slot
  rows="$(docker ps --filter "label=com.docker.compose.project.working_dir=$kit" \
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
