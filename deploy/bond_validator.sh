#!/usr/bin/env bash
set -euo pipefail
umask 077

stop() {
  echo "$1" >&2
  exit 1
}

usage="bash deploy/bond_validator.sh [--amount udndr] [--key name] [--moniker alias]"
usage+=" [--accept-statesynced-node] [--accept-halt-risk] [--accept-supermajority] [--yes-bond]"
amount=1000000
key=validator
moniker=
apply=no
accepted=
while (( $# )); do
  case $1 in
    --yes-bond) apply=yes ;;
    --accept-statesynced-node|--accept-halt-risk|--accept-supermajority) accepted+=" $1" ;;
    --amount|--key|--moniker)
      [[ ${2:-} =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$ ]] || stop "$usage"
      printf -v "${1#--}" '%s' "$2"
      shift ;;
    -h|--help)
      echo "$usage"
      echo "The plan creates local keys. Only --yes-bond sends transactions and restarts the node."
      exit 0 ;;
    *) stop "$usage" ;;
  esac
  shift
done
[[ $amount =~ ^[1-9][0-9]{6,16}$ ]] || stop "Use --amount with at least 1000000 whole udndr."

cd "$(dirname "$0")/node-kit" || stop "Restore deploy/node-kit."
exec 9<.
flock -n 9 || stop "Wait for the other validator setup to finish."
command -v jq >/dev/null || stop "Install jq and run again."
# shellcheck source=deploy/networks/declaration.sh
source ../networks/declaration.sh
network_declaration ../networks mainnet || stop "Restore deploy/networks/mainnet.conf."
gas_price_form "$D_min_gas_price" || stop "Restore min_gas_price in deploy/networks/mainnet.conf."
join="Run bash deploy/join.sh --network mainnet --validator."
[[ $(sed -n 's/^DENDRA_NETWORK=//p' .env) == mainnet ]] || stop "$join"
[[ $(sed -n 's/^CHAIN_ID=//p' .env) == "$D_chain_id" ]] || stop "$join"
[[ $(sed -n 's/^DENDRA_MIN_GAS_PRICES=//p' .env) == "$D_min_gas_price" ]] || stop "$join"
export CHAIN_ID="$D_chain_id" DENDRA_MIN_GAS_PRICES="$D_min_gas_price"

node() {
  docker compose exec -T node "$@"
}

ready() {
  node dendrad status --node tcp://localhost:26657 | jq -er --arg id "$CHAIN_ID" '
    select((.node_info // .NodeInfo).network == $id) | (.sync_info // .SyncInfo) |
    select(.catching_up == false) | .latest_block_height | tostring | select(test("^[1-9][0-9]{0,15}$"))'
}

operator() {
  local backup=validator-key-backup.json keys=(dendrad keys --keyring-backend test)
  if ! address=$(node "${keys[@]}" show "$key" -a 2>/dev/null); then
    [[ ! -e $backup ]] || stop "Restore your operator key from $PWD/$backup."
    (set -C
     node "${keys[@]}" add "$key" --output json </dev/null > "$backup" 2>/dev/null) ||
      stop "Check the operator keyring and $PWD/$backup."
    jq -e '.mnemonic | length > 0' "$backup" >/dev/null || stop "Check the recovery phrase in $PWD/$backup."
    echo "The keyring is unencrypted. Move $PWD/$backup to safe offline storage."
    address=$(node "${keys[@]}" show "$key" -a) || stop "Check the operator keyring."
  fi
  [[ $address =~ ^dendra1[a-z0-9]+$ ]] || stop "Check the operator address."
  echo "Operator $address on $CHAIN_ID at $DENDRA_MIN_GAS_PRICES per gas."
}

file=/root/.dendra/config/vrf_key
loaded() {
  local started written
  [[ $(node printenv DENDRA_VRF_KEY_FILE) == "$file" ]] || return 1
  started=$(docker inspect -f '{{.State.StartedAt}}' "$(docker compose ps -q node)") || return 1
  written=$(node stat -c %y "$file") || return 1
  [[ $(date -d "$started" +%s%N) -gt $(date -d "$written" +%s%N) ]]
}

restart() {
  local ref running draft
  ref=$(docker compose config --format json | jq -er .services.node.image) || stop "Check the node image in .env."
  running=$(docker inspect -f '{{.Image}}' "$(docker compose ps -q node)") || stop "$join"
  [[ -n $running && $ref != dendra/node:latest && $(docker image inspect -f '{{.Id}}' "$ref") == "$running" ]] ||
    stop "Pin DENDRA_NODE_IMAGE to the running image $running in $PWD/.env."
  trap 'stop "Check write access to $PWD/.env."' ERR
  draft=$(mktemp .env.XXXXXX)
  sed '/^DENDRA_VRF_KEY_FILE=/d' .env > "$draft"
  echo "DENDRA_VRF_KEY_FILE=$file" >> "$draft"
  mv "$draft" .env
  trap - ERR
  export DENDRA_VRF_KEY_FILE="$file"
  docker compose up -d --no-deps --force-recreate --no-build --pull never node ||
    stop "Check docker compose logs node in $PWD."
  for _ in {1..30}; do
    ready &>/dev/null && loaded && return 0
    sleep 2
  done
  stop "Check docker compose logs node in $PWD before running again."
}

height=$(ready) || stop "Wait for the node to sync with $CHAIN_ID, then run again."
operator
node bash -s -- "$CHAIN_ID" "$DENDRA_MIN_GAS_PRICES" "$key" "$address" "$amount" \
  "${moniker:-dendra-${address: -10}}" "$accepted" "$apply" "$height" < ../shared/anchor_vrf_key.sh
if [[ $apply == yes ]]; then
  loaded || restart
  echo "Validator and VRF key confirmed. Check signing with bash deploy/validator_health.sh."
else
  echo "To proceed, repeat your command with --yes-bond."
fi
