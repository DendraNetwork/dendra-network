#!/usr/bin/env bash

hive_mainnet_dir(){
  local env_file root=""
  for env_file in "$HOME"/dendra-miner/*/.env; do
    [ -f "$env_file" ] || continue
    case "$(grep -x 'DENDRA_NETWORK=mainnet' "$env_file"):$?" in
      DENDRA_NETWORK=mainnet:0) [ -z "$root" ] || return 1; root="${env_file%/.env}" ;;
      :1) continue ;;
      *) return 1 ;;
    esac
  done
  printf '%s' "$root"
}

# The installer saves the card order in the primary settings. That order gives each slot its project suffix.
hive_slot_projects(){
  local root="$1" cards slot count=1
  local -a uuids
  if [ -n "$root" ]; then
    cards="$(sed -n 's/^DENDRA_SLOT_CARDS=//p' "$root/.env")" || return 1
    if [ -n "$cards" ]; then
      [[ $cards =~ ^GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*$ ]] || return 1
      IFS=, read -ra uuids <<< "$cards"
      count="${#uuids[@]}"
      [ "$count" -le 64 ] || return 1
    elif grep -q '^DENDRA_GPU_UUID=' "$root/.env" || compgen -G "$root/gpu/[0-9]*/.env" >/dev/null; then
      return 1
    fi
  fi
  printf '%s\n' dendra-miner-mainnet
  for ((slot = 1; slot < count; slot++)); do
    printf 'dendra-miner-mainnet-g%s\n' "$slot"
  done
}

hive_running_miners(){
  timeout 5 docker ps --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False \
    --format '{{.ID}} {{.Label "com.docker.compose.project"}}'
}

hive_backup_hint(){
  local tool="$1" bdir="$2" gpu_mode="$3" root projects project volume archive name last
  if ! root="$(hive_mainnet_dir)" || ! projects="$(hive_slot_projects "$root")"; then
    printf '[dendra] keys: the installed slots could not be read. Check the key volumes and GPU bindings before a reflash.\n'
    return 0
  fi
  if [ "$gpu_mode" = all ] && [ -z "$root" ]; then
    printf '[dendra] keys: the card bindings are missing. Check every key volume and recover the GPU bindings before a reflash.\n'
    return 0
  fi
  while IFS= read -r project; do
    volume="dendra-mainnet${project#dendra-miner-mainnet}-miner-keys"
    last=""
    for archive in "$bdir"/dendra-keys-"$volume"-????????T??????Z.dkb; do
      name="${archive##*/dendra-keys-"$volume"-}"
      [[ $name =~ ^[0-9]{8}T[0-9]{6}Z[.]dkb$ ]] || continue
      [ -f "$archive" ] && [ -s "$archive" ] && [[ $archive > $last ]] && last="$archive"
    done
    if [ -n "$last" ]; then
      printf '[dendra] keys: latest encrypted backup on this rig: %s\n' "$last"
    else
      printf '[dendra] keys: no backup for %s in %s.\n' "$volume" "$bdir"
    fi
    printf '[dendra] keys: Back it up in one encrypted archive and copy that off the rig: bash %q backup --network mainnet --volume %s\n' "$tool" "$volume"
  done <<< "$projects"
  printf '[dendra] keys: a reflash rewrites the system drive. Keep every archive off the rig and restore it before YES=1: bash %q restore <archive> --network mainnet --volume <original volume>\n' "$tool"
  if [[ $projects == *$'\n'* ]]; then
    printf '[dendra] keys: keep %s/.env and %s/gpu/*/.env off the rig for the GPU bindings. Restore those files to the same paths before YES=1.\n' "$root" "$root"
  fi
}
