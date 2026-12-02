#!/usr/bin/env bash
# deploy/networks/genesis_pin.sh -- the one reader and writer of the genesis pin, docker/GENESIS_SHA256.
#
# The pin holds one line per network, `<chain_id>=<sha256 of its genesis.json>`, and commentary lines that start
# with `#`. A reader asks for the line of the chain id it joins, never for the first line: a tree that pins the
# testnet and the mainnet answers each network with its own genesis.
#
#   bash genesis_pin.sh get <chain_id> < docker/GENESIS_SHA256
#     0  the line exists: its sha256, lowercase, on stdout
#     1  the file is well formed and pins no genesis for <chain_id>: the reason on stdout
#     2  the file is malformed (a line that is neither commentary nor <chain_id>=<64 hex>, or a chain id pinned
#        twice): the reason, with the line number, on stdout
#     3  <chain_id> is not a chain id: the reason on stdout
#   bash genesis_pin.sh set <chain_id> <sha256> < old > new
#     the line of <chain_id> replaced in place, or added after the last line of a pin; every other line kept as it
#     is. 0 written; 2 the old file is malformed (nothing written); 3 a chain id or a sha256 that is not one.
#
# The chain id is the expression of chain/cmd/dendra-miner/internal/config/config.go (chainID): the miner, the
# installers and this file agree on what a chain id is. A carriage return at the end of a line (a Windows checkout)
# is dropped and the hex may be uppercase; nothing else is repaired: a stray word after the hash is a malformed
# line, never another genesis. Readers: deploy/join.sh::verify_genesis_info, deploy/launch/launch_public.sh (step
# 8c), community/ann_gate.sh, dendra/onchain-staging/dendra_genesis_epingle_garde.py.
set -u
export LC_ALL=C

CHAIN_RE='^[a-z0-9][a-z0-9-]{2,49}$'
PIN_RE='^([a-z0-9][a-z0-9-]{2,49})=([0-9A-Fa-f]{64})$'
SHA_RE='^[0-9A-Fa-f]{64}$'

# scan <chain_id>: reads the pin on stdin. Sets FOUND (the sha256 of <chain_id>, lowercase, or empty), LAST (the
# number of the last pin line, 0 when none), LINES (the lines without their carriage return) and BAD (the reason the
# file is malformed, empty when it is not). Returns 0 always: the caller judges.
scan(){
  local want="$1" n=0 l k v seen=" "
  FOUND=""; LAST=0; BAD=""; LINES=()
  while IFS= read -r l || [ -n "$l" ]; do
    n=$((n + 1)); l="${l%$'\r'}"
    # An editor may put a byte order mark before the first key: it is dropped, as the Python guard decodes utf-8-sig.
    [ "$n" != 1 ] || l="${l#$'\xef\xbb\xbf'}"
    LINES+=("$l")
    [ -z "$BAD" ] || continue
    case "$l" in ''|'#'*) continue ;; esac
    if [[ $l =~ $PIN_RE ]]; then
      k="${BASH_REMATCH[1]}"; v="${BASH_REMATCH[2],,}"
      case "$seen" in *" $k "*) BAD="line $n pins chain '$k' a second time"; continue ;; esac
      seen="$seen$k "; LAST=$n
      [ "$k" != "$want" ] || FOUND="$v"
    else
      BAD="line $n is neither commentary (#) nor <chain_id>=<64 hex>"
    fi
  done
  return 0
}

case "${1:-}" in
  get)
    [ $# = 2 ] || { echo "usage: genesis_pin.sh get <chain_id> < pin"; exit 3; }
    [[ $2 =~ $CHAIN_RE ]] || { echo "'$2' is not a chain id"; exit 3; }
    scan "$2"
    [ -z "$BAD" ] || { echo "$BAD"; exit 2; }
    [ -n "$FOUND" ] || { echo "no genesis is pinned for chain '$2'"; exit 1; }
    echo "$FOUND"; exit 0 ;;
  set)
    [ $# = 3 ] || { echo "usage: genesis_pin.sh set <chain_id> <sha256> < old > new"; exit 3; }
    [[ $2 =~ $CHAIN_RE ]] || { echo "'$2' is not a chain id" >&2; exit 3; }
    [[ $3 =~ $SHA_RE ]] || { echo "'$3' is not a sha256" >&2; exit 3; }
    scan "$2"
    [ -z "$BAD" ] || { echo "the pin is malformed, nothing is written: $BAD" >&2; exit 2; }
    new="$2=${3,,}"; i=0; put=0
    # The line of <chain_id> is replaced where it stands; a chain the file does not pin yet goes after the last pin
    # line, or first when there is none, so that the commentary stays below every pin.
    [ "$LAST" != 0 ] || { printf '%s\n' "$new"; put=1; }
    for l in "${LINES[@]}"; do
      i=$((i + 1))
      if [ "$put" = 0 ] && [[ $l =~ $PIN_RE ]] && [ "${BASH_REMATCH[1]}" = "$2" ]; then
        printf '%s\n' "$new"; put=1; continue
      fi
      printf '%s\n' "$l"
      if [ "$put" = 0 ] && [ "$i" = "$LAST" ] && [ -z "$FOUND" ]; then printf '%s\n' "$new"; put=1; fi
    done
    exit 0 ;;
  *) echo "usage: genesis_pin.sh get <chain_id> < pin | genesis_pin.sh set <chain_id> <sha256> < old > new"; exit 3 ;;
esac
