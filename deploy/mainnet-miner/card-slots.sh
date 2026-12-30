#!/usr/bin/env bash
# shellcheck disable=SC2034,SC2154  # install.sh shares the slot arrays and installation settings.
# shellcheck disable=SC2004  # SLOT_MODELS and SLOT_VRAM are associative (declared in install.sh): the key needs its dollar sign.
# Slot zero keeps the original keyring and project. Further slots have their own volumes.

# A miner for each card is one more key and one more stake for each card. DENDRA_CARDS_AGREED=all in the first card's settings
# is the owner's yes to that. A first installation whose plan names the cards gives it, and so does --gpus all. An update never
# does. Earlier kits recorded the discovery of cards alone. The updates that moved a machine from one miner to several wrote it
# too, beside DENDRA_SLOT_PRIMARY_SIGNER, so that pair is no yes.
recorded_card_agreement(){
  local settings="$1" value
  if [ "${DENDRA_CARDS_AGREED:-}" = all ]; then echo all; return 0; fi
  [ -f "$settings" ] || return 0
  value="$(sed -n 's/^DENDRA_CARDS_AGREED=//p' "$settings")" || return 1
  if [ -z "$value" ] && grep -q '^DENDRA_SLOT_CARDS=GPU-' "$settings" && grep -Fxq DENDRA_SLOT_DISCOVERY=all "$settings" &&
     ! grep -q '^DENDRA_SLOT_PRIMARY_SIGNER=' "$settings"; then value=all; fi
  case "$value" in all) echo all ;; "") ;; *) return 1 ;; esac
}

# The cards of an inventory that a work model fits and that the recorded list does not name, one per line.
cards_without_miner(){ # <inventory rows> <recorded cards>
  local index uuid mb
  while read -r index uuid mb; do
    [ -n "$uuid" ] && [ "$mb" != '?' ] && [[ ",$2," != *",$uuid,"* ]] || continue
    kit_model_for_mb "$mb" >/dev/null && printf '%s\n' "$uuid"
  done <<< "$1"
  return 0
}

# What the chain asks of a miner, as the first card's miner reads it: the stake today and the highest one in DNDR, then the
# days it takes to get a stake back. A figure that could not be read is a question mark.
card_stake_terms(){
  local miner raw=""
  miner="$(docker ps -q --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
    --filter label=com.docker.compose.project=dendra-miner-mainnet --filter label=com.docker.compose.service=miner \
    --filter label=com.docker.compose.oneoff=False 2>/dev/null)" || miner=""
  if [[ $miner =~ ^[0-9a-f]{12}$ ]]; then raw="$(timeout 60 docker exec "$miner" dendra-miner stake read 2>/dev/null)" || raw=""; fi
  python3 -I -c '
import json, sys
try:
    doc = json.load(sys.stdin)
except ValueError:
    doc = None
def number(name, unit):
    value = doc.get(name) if isinstance(doc, dict) else None
    if type(value) is not int or value < 0:
        return "?"
    return f"{value / unit:.6f}".rstrip("0").rstrip(".")
print(number("required_udndr", 1000000), number("role_min_udndr", 1000000), number("unbonding_seconds", 86400))
' <<< "$raw" 2>/dev/null || echo '? ? ?'
}

# Say what a yes adds, what each new card locks and how to say it. Nothing is registered or spent here. The offer stays in
# .cards-offered beside the first card's settings, where the miner app reads it (internal/minerapp/view.go::offer).
offer_cards(){ # <settings of the first card> <recorded cards> <cards without a miner, one per line> say|once|plan
  local settings="$1" recorded="$2" mode="$4" file="${1%/*}/.cards-offered" more now most days args distro stake yes free
  local -a cards=()
  mapfile -t cards < <(printf '%s' "$3")
  more="${#cards[@]}"
  # A machine with one miner for all its cards already has one of them at work.
  [ -n "$recorded" ] || more=$((more - 1))
  if [ "$more" -le 0 ]; then
    [ "$mode" = plan ] || rm -f -- "$file"
    return 0
  fi
  if [ "$mode" = once ] && grep -Fxq -- "cards=${cards[*]}" "$file" 2>/dev/null; then return 0; fi
  read -r now most days <<< "$(card_stake_terms)"
  if [ "$more" = 1 ]; then say "One more card of this machine is supported and can have a miner of its own."
  else say "$more more cards of this machine are supported and can have a miner each."; fi
  free="$(kit_ram_mb MemAvailable 2>/dev/null)" || free=""
  say "  How many start depends on what is free then. Each one needs 2560 MiB of RAM, or 3584 MiB for a card of 16 GB or more, and room for its model on the disk.${free:+ $free MiB of RAM are free now.}"
  say "  Each miner has its own key to back up and locks its own stake, so the kit adds none without your yes."
  [ -z "$recorded" ] || say "  Without a miner today: ${cards[*]}"
  if [ "$now" != '?' ] && [ "$most" != '?' ]; then
    stake="Each card locks up to $most DNDR, the full stake of a miner. The chain asks for $now DNDR of it today, and the kit gets the next amount ready before its date."
  else
    stake="Each card locks the stake the chain asks of a miner. The amount could not be read here."
  fi
  say "  $stake"
  say "  Automatic staking can use the balance of this card's key, including transfers, above the fee reserve. It takes nothing from your wallet or another card."
  if [[ $days != '?' && $days != 0 ]]; then
    say "  The chain gives this estimate if no open job delays the return and no penalty applies."
    say "  A stake you take back is yours again after $days days."
  else
    say "  The chain's withdrawal delay could not be read. An open job can extend it. Check the Stake page before withdrawing."
  fi
  if [ "$now" != '?' ] && [ "$now" != 0 ]; then
    say "  The key of a new card starts empty. The card starts to work once you have sent $now DNDR and a little for the fee to that key."
  fi
  if [ "${DENDRA_HIVEOS:-}" = 1 ]; then
    yes="add the line GPUS=all to the Extra config of the flight sheet and restart the miner."
    say "  To say yes, $yes"
  else
    args="$(sed -n 's/^DENDRA_INSTALL_ARGS=//p' "$settings" | sed -E 's/(^| )--gpus [^ ]+//')"
    distro="$(sed -n 's/^DENDRA_WSL_DISTRO=//p' "$settings")"
    yes="${distro:+wsl.exe -d $distro --exec }bash $KITDIR/install.sh ${args# } --gpus all --yes"
    say "  To say yes, run: $yes"
    say "  The same command without --yes shows which cards fit and changes nothing."
  fi
  [ "$mode" != plan ] || return 0
  (umask 077; printf 'cards=%s\nmore=%s\nstake=%s\nyes=%s\n' "${cards[*]}" "$more" "$stake" "$yes" > "$file.new") && mv -fT -- "$file.new" "$file" ||
    say "The offer could not be kept in ${file%/*}. Check df -h and the permissions of that folder."
}

# hold_card_exchange <settings folder> <recorded cards> <inventory rows> visit|typed -> DENDRA_CARD_HOLD, the new cards that wait.
# When a recorded card is gone and another appears, its owner may have exchanged them, and the new card can take over the miner,
# its key and its stake (--replace-card). A new miner for it would lock a second stake. So the kit says so and leaves the card
# alone: until the visit of the next day, or until --gpus all is typed.
hold_card_exchange(){
  local root="$1" file="$1/.card-exchange" card uuid pair distro args
  local -a gone=() come=()
  shift
  DENDRA_CARD_HOLD=""
  for card in ${1//,/ }; do awk -v card="$card" '$2==card {found=1} END{exit !found}' <<< "$2" || gone+=("$card"); done
  while read -r uuid; do [ -z "$uuid" ] || come+=("$uuid"); done <<< "$(cards_without_miner "$2" "$1")"
  if [ "${#gone[@]}" = 0 ] || [ "${#come[@]}" = 0 ]; then
    [ "$3" = typed ] || rm -f -- "$file"
    return 0
  fi
  pair="${gone[*]} ${come[*]}"
  if [ "$3" = typed ] || [ "$(cat -- "$file" 2>/dev/null)" != "$pair" ]; then
    [ "$3" = typed ] || printf '%s\n' "$pair" > "$file" || return 0
    distro="$(sed -n 's/^DENDRA_WSL_DISTRO=//p' "$root/.env")"
    args="$(sed -n 's/^DENDRA_INSTALL_ARGS=//p' "$root/.env")"
    say "Card ${gone[0]} is gone and card ${come[0]} is new. If you exchanged them, the new card can take over the miner of the old one, with its key and its stake. Run: ${distro:+wsl.exe -d $distro --exec }bash $KITDIR/install.sh $args --replace-card ${gone[0]},${come[0]} --yes"
    say "If you did not, the daily visit of tomorrow gives the new card a miner of its own, with its own stake. To add it now, type the installation again with --gpus all."
  fi
  if [ "$3" = typed ] || [ -z "$(find "$file" -mmin +1200 2>/dev/null)" ]; then DENDRA_CARD_HOLD="${come[*]}"; fi
  export DENDRA_CARD_HOLD
}

select_card_slots(){
  local saved="$1" request="$2" inventory="$3" index uuid mb key prior
  local rows model unread=""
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
  elif ! rows="$(kit_card_memory "$inventory" partial)"; then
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
      if [ -z "${bound[$uuid]:-}" ]; then
        unread=1
        case ",$request," in *",$uuid,"*|*",$index,"*) refuse "the memory of the selected card $uuid could not be read. Check it with nvidia-smi, or select the other cards" ;; esac
        say "Card $uuid is waiting for a memory reading. Check the driver with nvidia-smi and retry when memory appears."
        continue
      fi
      SLOT_MODELS[$uuid]=unread
    elif model="$(kit_model_for_mb "$mb")"; then
      SLOT_MODELS[$uuid]="$model"; SLOT_VRAM[$uuid]="$mb"
    else
      say "Card $uuid has no supported model at $mb MiB and will be left out. A work card needs at least $(kit_smallest_card_mb) MiB total. Check the installed cards with nvidia-smi."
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
    [ -z "${bound[$uuid]:-}" ] && [ "${SLOT_MODELS[$uuid]}" != absent ] || continue
    # A card nobody chose gets a miner only where the owner agreed to one miner per card.
    [ "$request" != all ] || [ "${cards_agreed:-}" = all ] || continue
    # An update replaces the miners that are there. A card that needs a new one waits for the card check ten minutes later: this
    # update may still be undone, and the release it goes back to would refuse a list with one more card.
    if [ "${#previous[@]}" -gt 0 ] && [ "${UPDATE_REPLAY:-0}" = 1 ] && [ -f "${ROOT_DIR:-}/.kit-update.pending" ]; then
      # shellcheck disable=SC2034  # read by install.sh
      card_visit_due=1
      say "Card $uuid gets its miner at the card check that follows this update."
      continue
    fi
    if [ "$request" = all ] && [[ " ${DENDRA_CARD_HOLD:-} " == *" $uuid "* ]]; then continue; fi
    SLOT_UUIDS+=("$uuid")
  done
  for prior in "${previous[@]}"; do
    [ "$request" = all ] || [ -n "${wanted[$prior]:-}" ] || refuse "existing slot for $prior is missing from this selection"
  done
  if [ "${#SLOT_UUIDS[@]}" = 0 ]; then
    # An unread card may be a good one: only cards that were all read turn this machine into a judge without cards.
    [ -z "$unread" ] || [ "${#candidates[@]}" -gt 0 ] || card_refusal "could not select a model because card memory is unread"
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

# What is free on one card in MiB: the driver's reading, and what this installation's own engine holds there.
card_free_mb(){
  local rows uuid total free
  rows="$(kit_available_memory "$KITDIR" dendra-miner-mainnet "$1" paused 2>/dev/null)" || return 1
  read -r uuid total free <<< "$rows"
  [ "$uuid" = "$1" ] && [[ $free =~ ^[0-9]+$ ]] || return 1
  printf '%s\n' "$free"
}

# A card that another program fills gets no miner. The caller names it with busy_reason and busy_detail, and the next visit
# measures it again. The reason carries no reading, since a visit compares it with the one before.
card_busy(){
  local free need
  need="$(kit_smallest_need_mb)"
  if ! free="$(card_free_mb "$1")"; then
    busy_reason="its free memory could not be read"
    busy_detail="$need MiB must be free. Check the card with nvidia-smi"
    return 0
  fi
  [ "$free" -lt "$need" ] || return 1
  busy_reason="another program uses its memory"
  busy_detail="$free MiB free, $need MiB needed. To use the card here, close that program"
  # Under WSL the driver does not say whose memory it is (hardware-policy.sh::kit_local_engine).
  if grep -Eiq 'microsoft|wsl' "${DENDRA_PROC_VERSION:-/proc/version}" 2>/dev/null &&
     [ -n "$(docker ps -q --filter "label=com.docker.compose.project.working_dir=$KITDIR" --filter label=com.docker.compose.service=ollama 2>/dev/null)" ]; then
    busy_reason="its memory is in use"
    busy_detail="$free MiB free, $need MiB needed. On Windows the driver does not say which program holds it, and it can be the engine of this kit. Close games and other programs that use the card"
  fi
}

# Budget the GPU engine, miner, inventory and hardware reader against measured host memory. The cards that fit are kept, and
# each other card waits with what was read, what it needs and what to do.
fit_card_slots(){
  local -a proposed=("${SLOT_UUIDS[@]}") kept=()
  local -a previous=()
  local card slot available reserve=2048 active=0 added=0 cost new reason detail diagnostic limit waiting=0
  local first_reason="" first_busy="" busy_reason="" busy_detail=""
  local installed="${1-$saved_cards}" measure="${2:-1}"
  [ -z "$installed" ] || IFS=, read -ra previous <<< "$installed"
  kept=("${previous[@]}")
  for card in "${kept[@]}"; do
    [ "${SLOT_MODELS[$card]}" = absent ] || active=$((active + $(slot_ram_mb "$card")))
  done
  # The judge needs 19 GiB. The limit recorded for it can be all the memory the machine had free on the day it was installed,
  # so that limit is no measure of what the judge uses. It comes down below when a card is added.
  [ "$JUDGE" != on ] || reserve=$((reserve + 19 * 1024))
  [ "$NODE_MODE" != on ] || reserve=$((reserve + 3264))
  available="$(kit_ram_mb MemAvailable)" || available=""
  if [ -n "$available" ] && [ ! -f "$ROOT_ENV" ]; then available=$((available - reserve)); fi
  for ((slot=${#previous[@]}; slot<${#proposed[@]}; slot++)); do
    card="${proposed[slot]}"
    SLOT_UUIDS=("${kept[@]}" "$card")
    cost="$(slot_ram_mb "$card")"; new="$cost"
    # The first card of a machine that leaves the one-miner layout takes the place of the engine that runs now, whose memory
    # is already out of the available reading.
    if [ "$moving_shared" = 1 ] && [ "${#kept[@]}" = 0 ] && [ -n "$(card_engine dendra-miner-mainnet 2>/dev/null)" ]; then new=0; fi
    reason=""; detail=""
    # The reason is kept and compared from one visit to the next: the memory read on this visit stays out of it.
    if [ "$discover_cards:$measure" = all:1 ] && card_busy "$card"; then
      reason="$busy_reason"; detail="$busy_detail"
      [ -n "$first_busy" ] || first_busy="$card"
    elif [[ -z $available || -z $RAM_MB ]]; then
      reason="system memory could not be read"
      detail="Check free -m for total and available memory; $cost MiB are needed for this card"
    elif (( active + cost + reserve > RAM_MB || added + new > available )); then
      reason="there is too little available RAM"
      detail="$RAM_MB MiB total, $((active + cost + reserve)) MiB needed, $available MiB after reserves, $((added + new)) MiB needed for new cards. Close other programs and check free -m"
    elif ! diagnostic="$(card_disk_fits 2>&1)"; then
      # The diagnostic carries its own help lines. Its first line is the reason.
      reason="${diagnostic#install refused: }"; reason="${reason%%$'\n'*}"
    fi
    if [ -n "$reason" ]; then
      [ -n "$first_reason" ] || first_reason="$reason for card $card"
      if [ "$discover_cards" != all ]; then
        if [ "$moving_shared" = 1 ]; then
          [ -z "$detail" ] || say "$detail."
          card_refusal "$reason for card $card"
        fi
        refuse "cannot add card $card because $reason${detail:+ ($detail)}"
      fi
      say "Card $card is waiting because $reason${detail:+ ($detail)}."
      waiting=$((waiting + 1))
      continue
    fi
    kept+=("$card"); active=$((active + cost)); added=$((added + new))
  done
  if [ "${#kept[@]}" = 0 ] && [ -n "$first_busy" ] && [ ! -f "$ROOT_ENV" ]; then
    # A first installation whose cards are all in use still gets one miner. It starts paused and works once its card is free.
    SLOT_UUIDS=("$first_busy")
    if fit_card_slots "$installed" 0; then return 0; fi
    SLOT_UUIDS=("${proposed[@]}")
    return 1
  fi
  if [ "${#kept[@]}" = 0 ] && [ "$JUDGE" = on ] && [ -z "$JUDGE_REQUEST" ] && [ "$INSTALLED_JUDGE" != on ]; then
    SLOT_UUIDS=("${proposed[@]}")
    return 1
  fi
  SLOT_UUIDS=("${kept[@]}")
  if [ "${#kept[@]}" = 0 ]; then
    [ "$moving_shared" = 0 ] || card_refusal "$first_reason"
    card_refusal "no selected model fits: $first_reason"
  fi
  SLOT_CARDS="$(IFS=,; echo "${kept[*]}")"
  [ "$waiting" = 0 ] || say "${#kept[@]} of $((${#kept[@]} + waiting)) cards get a miner. The next daily visit looks at the others again."
  if [ "$JUDGE" = on ] && [ -n "$RAM_MB" ] && { [ "$INSTALLED_JUDGE" != on ] || [ "${#kept[@]}" -gt "${#previous[@]}" ]; }; then
    limit=$((RAM_MB - active - reserve + 19 * 1024))
    (( limit >= 19 * 1024 )) || refuse "there is too little RAM for the installed cards and judge"
    (( limit >= JUDGE_AVAILABLE )) || JUDGE_AVAILABLE="$limit"
  fi
}
