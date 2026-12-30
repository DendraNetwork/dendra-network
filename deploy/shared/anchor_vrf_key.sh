#!/usr/bin/env bash
# Run inside the node so the VRF secret never leaves its volume.
set +x
set -Eeuo pipefail
umask 077

stop() {
  echo "$1" >&2
  exit "${2:-1}"
}

query() {
  dendrad query "$@" --node "$rpc" --output json
}

validator() {
  local data
  if data=$(query staking validator "$operator" 2>&1); then
    jq -e --arg op "$operator" --arg pk "$consensus" '
      (.validator // .) | .operator_address == $op and .consensus_pubkey.value == $pk' <<< "$data" >/dev/null ||
      stop "Check the consensus key for $operator."
    bond=0
  elif [[ $data != *"validator $operator not found"* ]]; then
    stop "Check the staking query for $operator."
  fi
}

bonded() {
  local key="" seen=" " page
  while :; do
    page=$(query staking validators --status BOND_STATUS_BONDED --height "$height" --page-count-total --page-key "$key")
    printf '%s\n' "$page" >> "$work/pages"
    key=$(jq -er 'select(.validators | type=="array") | .pagination | select(type=="object") |
      .next_key | if .==null then "" else select(test("^[A-Za-z0-9+/]*={0,2}$")) end' <<< "$page")
    [[ -n $key ]] || break
    [[ $seen != *" $key "* ]]
    seen+="$key "
  done
  jq -ser --arg op "$operator" '
    .[0].pagination.total as $n | [.[].validators[]] |
    select(length>0 and (length|tostring)==$n and (unique_by(.operator_address)|length)==length) |
    select(all(.status=="BOND_STATUS_BONDED" and (.operator_address|test("^dendravaloper1[a-z0-9]+$")) and
      (.tokens|test("^[1-9][0-9]{6,17}$")))) | map(.power=(.tokens[:-6]|tonumber)) |
    [length, (map(.power)|add), (map(.power)|max), (map(if .operator_address==$op then .power else 0 end)|add)] |
    @tsv' "$work/pages"
}

power() {
  local count total top own after add=$((bond / 1000000)) refused=no
  read -r count total top own < <(bonded 2>/dev/null) || stop "Check the bonded validator list at height $height."
  (( total < 2**53 && !(own && add) )) || stop "Check the voting power at height $height."
  after=$((total + add))
  echo "Before $count bonded, total power $total, largest $top/$total, yours $own/$total."
  echo "After $((count + (add > 0))) bonded, total power $after, largest $((top > add ? top : add))/$after," \
    "yours $((own + add))/$after."
  if (( 3 * add >= after )) && [[ $1 != *--accept-halt-risk* ]]; then
    echo "With at least one third of the power, going offline halts the chain (override with --accept-halt-risk)." >&2
    refused=yes
  fi
  if (( add && 3 * top >= 2 * after )) && [[ $1 != *--accept-supermajority* ]]; then
    echo "With 2/3 or more, another can make blocks without your random seed input (use --accept-supermajority)." >&2
    refused=yes
  fi
  [[ $refused == no ]] || exit 1
}

anchor() {
  query jobs validator-vrf-key "$address" | jq -er --arg a "$address" '
    select(.operator == $a) | (.pubkey_hex // .pubkeyHex // "") as $p |
    if .anchored == true and ($p | test("^[a-f0-9]{64}$")) then $p
    elif (.anchored == false or (has("anchored") | not)) and $p == "" then "absent"
    else empty end'
}

prove() {
  local secret pair challenge="dendra/vrf-pop/$address"
  [[ ! -L $file ]]
  if [[ ! -e $file ]]; then
    [[ $registered == absent ]]
    pair=$(dendra-vrf keygen)
    [[ $pair =~ ^[0-9a-f]{128}$'\t'[0-9a-f]{64}$ ]]
    printf '%s\n' "${pair%$'\t'*}" > "$work/secret"
    ln "$work/secret" "$file"
  fi
  [[ $(stat -c %a "$file") == 600 ]] || chmod 600 "$file"
  secret=$(<"$file")
  [[ $secret =~ ^[0-9a-f]{128}$ ]]
  public=$(DENDRA_VRF_SK="$secret" dendra-vrf pubkey)
  [[ $registered == absent || $registered == "$public" ]]
  proof=$(DENDRA_VRF_SK="$secret" dendra-vrf prove "$challenge")
  dendra-vrf verify "$public" "$challenge" "$proof" >/dev/null
}

simulate() {
  local name=$1
  dendrad tx "${@:3}" "${flags[@]}" --generate-only --gas auto --gas-adjustment "$2" --gas-prices "$price" \
    > "$work/$name" || stop "Check the $name simulation error and run again."
  jq -er '.auth_info.fee | select((.gas_limit | tonumber) > 0) | .amount[0] |
    select(.denom == "udndr") | .amount | select(test("^[1-9][0-9]{0,16}$"))' "$work/$name" ||
    stop "Check the simulated $name fee."
}

funds() {
  local missing=$(($1 - balance))
  if (( missing > 0 )); then
    printf 'Send %d.%06d DNDR to %s. Run again%s.\n' "$((missing/1000000))" "$((missing%1000000))" "$address" "$2"
    exit 1
  fi
}

verdict() {
  local code
  code=$(jq -er --arg hash "$hash" --arg phase "$1" '
    select(.txhash == $hash) | select($phase == "broadcast" or (.height | tonumber) > 0) |
    (if has("code") then .code else 0 end) | tostring | select(test("^(0|[1-9][0-9]*)$"))' 2>/dev/null) || return 1
  if [[ $code != 0 ]]; then
    [[ $1 != execution ]] || rm "$pending"
    stop "$action refused at $1 with code $code. Check transaction $hash on this node."
  fi
  [[ $1 != execution ]] || echo "$action executed in a block ($hash)."
}

broadcast() {
  local reply receipt
  reply=$(dendrad tx broadcast - --node "$rpc" --output json <<< "$signed") || true
  # A retry may be refused while the original is still in the mempool.
  [[ $1 == retry ]] || verdict broadcast <<< "$reply" || true
  for _ in {1..12}; do
    receipt=$(query tx "$hash" 2>/dev/null) && verdict execution <<< "$receipt" && return 0
    sleep 3
  done
  stop "$action not confirmed ($hash). Run again to check this transaction." 2
}

txhash() {
  [[ $timeout =~ ^[1-9][0-9]{0,16}$ && $(jq -er .body.timeout_height <<< "$signed") == "$timeout" ]] || return 1
  dendrad tx encode - <<< "$signed" | base64 -d | sha256sum | cut -d' ' -f1 | tr a-f A-F
}

send() {
  local action=$1 signed hash
  signed=$(dendrad tx sign "$work/$action" "${flags[@]}") || stop "Check the signing key $key."
  hash=$(txhash) || stop "Check the signed $action transaction and timeout height."
  printf '%s %s %s %s\n' "$action" "$hash" "$timeout" "$signed" > "$work/pending"
  ln "$work/pending" "$pending"
  rm "$work/pending"
  broadcast first
}

recover() {
  local hash timeout signed receipt saved
  read -r action hash timeout signed < "$pending" || stop "Check the pending record in $pending." 2
  if receipt=$(query tx "$hash" 2>&1); then
    verdict execution <<< "$receipt" || stop "Check the receipt for $hash on this node." 2
  elif [[ $receipt == *"tx ($hash) not found"* ]] && saved=$(txhash) && [[ $saved == "$hash" ]]; then
    if (( height > timeout )); then
      rm "$pending"
    else
      [[ $1 == yes ]] || stop "Repeat with --yes-bond to resend $hash." 2
      broadcast retry
    fi
  else
    stop "Check transaction $hash on this node before running again." 2
  fi
}

setup() {
  [[ $# == 9 && ${CHAIN_ID:-} == "$1" && ${DENDRA_MIN_GAS_PRICES:-} == "$2" ]] ||
    stop "Run deploy/bond_validator.sh with the declared chain and price."
  local price=$2 key=$3 address=$4 bond=$5 height=$9 rpc=tcp://localhost:26657
  local timeout=$((height + 36))
  flags=(--from "$key" --keyring-backend test --chain-id "$1" --node "$rpc" --output json --timeout-height "$timeout")
  cd "$HOME/.dendra/config"
  file=$PWD/vrf_key
  work=$(mktemp -d .validator.XXXXXX)
  trap 'rm -rf "$work"' EXIT
  pending=".pending-$1-$address"
  [[ ! -e $pending ]] || recover "$8"
  resume "$7"
  plan "$6" "$8"
}

resume() {
  trap 'stop "Check the local validator key and block history."' ERR
  operator=$(dendrad keys show "$key" -a --bech val --keyring-backend test)
  pubkey=$(dendrad tendermint show-validator)
  consensus=$(jq -er '.key' <<< "$pubkey")
  validator
  registered=$(anchor) || stop "Check the VRF key query for $address."
  if [[ -e $pending ]]; then
    [[ $bond == 0 && ( $action == bond || $registered != absent ) ]] || stop "Wait for local state to update." 2
    rm "$pending"
  fi
  power "$1"
  if [[ $bond != 0 && $1 != *--accept-statesynced-node* ]]; then
    first=$(jq -er '[(.initial_height // 1 | tonumber),1] | max' genesis.json)
    earliest=$(dendrad status | jq -er '(.sync_info // .SyncInfo).earliest_block_height | tonumber')
    (( earliest > 0 && earliest <= first )) || stop "For a snapshot, add --accept-statesynced-node."
  fi
  balance=$(query bank spendable-balance "$address" udndr | jq -er '
    .balance | select(.denom == "udndr") | .amount | select(test("^(0|[1-9][0-9]{0,16})$"))') ||
    stop "Check the spendable balance for $address."
  funds "$bond" " to price the fees once the bond is funded"
  trap 'stop "Check or restore the private VRF key at $file." 2>&3' ERR
  prove 3>&2 2>/dev/null
  trap - ERR
}

plan() {
  [[ $bond != 0 || $registered == absent ]] || return 0
  local creation=0 registration=0
  if (( bond )); then
    jq -n --argjson pk "$pubkey" --arg value "${bond}udndr" --arg moniker "$1" '
      {pubkey:$pk, amount:$value, moniker:$moniker, "commission-rate":"0.10", "commission-max-rate":"0.20",
       "commission-max-change-rate":"0.01", "min-self-delegation":"1"}' > "$work/validator.json"
    creation=$(simulate bond 1.4 staking create-validator "$work/validator.json")
  fi
  [[ $registered != absent ]] || registration=$(simulate anchor 2 jobs register-validator-vrf-key "$public" "$proof")
  echo "Bond $bond udndr as $1. Fees in udndr for creation $creation and VRF registration $registration."
  funds "$((bond + creation + registration))" ""
  [[ $2 == yes ]] || return 0
  if (( creation )); then
    send bond
    validator
    (( bond == 0 )) || stop "Wait for the validator to appear and run again." 2
    rm "$pending"
  fi
  if (( registration )); then
    send anchor
    [[ $(anchor) == "$public" ]] || stop "Check the registered VRF key and run again." 2
    rm "$pending"
  fi
}

setup "$@" </dev/null
