# shellcheck shell=bash
# The D_ values are the answer, read by the sourcing caller.
# shellcheck disable=SC2034
# deploy/networks/declaration.sh -- sourced, never run: the reader of deploy/networks/<network>.conf for the bash
# kit (deploy/join.sh::resolve_network).
#
# network_declared <directory> <network>: is the network declared (its chain id and the address of its network-info
# file both written)? It is the rule of deploy/install.ps1::Test-Declared, behind the network a run takes by default.
#   0  declared
#   1  not declared yet: the tree carries no declaration of it, or one of the two values is empty
#   2  the declaration cannot be read as one: the reason on stdout (a caller refuses, it never takes a default)
#
# network_declaration <directory> <network>
#   0  the declaration is read: D_chain_id, D_node, D_relay, D_capacity_url, D_config_url, D_hw_report_url,
#      D_min_gas_price, D_statesync_rpc, D_account_url, D_genesis_url, D_genesis_sha256 and D_seeds are set
#      (hw_report_url is the Go miner's hardware registry, internal/hwsend, min_gas_price the price the Go miner pays
#      at, G51, statesync_rpc the servers a node of the Go kit takes its state sync trust point from, account_url the
#      service that opens a new key's account, and genesis_url, genesis_sha256 and seeds the genesis and the first
#      peers such a node starts from: read and checked here, used by no bash reader of this file)
#   2  refused: the reason on stdout, naming the file, the line and the key
#
# The format is the Go miner's (chain/cmd/dendra-miner/internal/config/config.go::LoadNetwork): one key=value
# per line, `#` starts a commentary line, an unknown key, a key given twice or a line without `=` is a refusal, the
# network name and the chain id follow the miner's expressions, and a URL that is given must have the miner's form.
# One rule differs on purpose: node and relay may be empty here. The testnet declares neither (its kit reads them
# from the network-info file it serves, config_url), and the Go miner, which needs both, refuses that declaration
# by itself. A chain id is always required: the network is the chain id it signs for.
# deploy/mainnet-miner/install.sh reads the same files with the miner's full rule; the bench
# dendra/onchain-staging/dendra_network_kit_test.sh holds the two readers to the same answers on the format.

# gas_price_form <value>: the value is a gas price the Go miner takes (chain.go::GasPrice): digits, an optional
# fraction of at most 18 digits, udndr, and not zero.
gas_price_form(){
  [[ $1 =~ ^([0-9]+)(\.([0-9]+))?udndr$ ]] || return 1
  [ "${#BASH_REMATCH[3]}" -le 18 ] || return 1
  [[ ${BASH_REMATCH[1]}${BASH_REMATCH[3]} == *[1-9]* ]]
}

# seeds_form <value>: one to sixteen distinct peers, comma separated, each <node id>@<host>:<port> with a node id
# of 40 lowercase hex digits and a port from 1024 to 65535, as config.go::seedList reads them.
seeds_form(){
  local v seen=" "
  local -a peers
  [[ $1 != *, ]] || return 1
  IFS=',' read -r -a peers <<< "$1"
  [ "${#peers[@]}" -le 16 ] || return 1
  for v in "${peers[@]}"; do
    v="${v#"${v%%[![:space:]]*}"}"; v="${v%"${v##*[![:space:]]}"}"
    [[ $v =~ ^[0-9a-f]{40}@([A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?|\[[a-fA-F0-9:]+\]):([0-9]{1,5})$ ]] || return 1
    [ $((10#${BASH_REMATCH[3]})) -ge 1024 ] && [ $((10#${BASH_REMATCH[3]})) -le 65535 ] || return 1
    if [[ $v == *@\[* ]]; then
      local ipv6="${v#*@\[}"; ipv6="${ipv6%%\]*}"
      python3 -Ic 'import ipaddress,sys; ipaddress.IPv6Address(sys.argv[1])' "$ipv6" 2>/dev/null || return 1
    fi
    case "$seen" in *" ${v%%@*} "*) return 1 ;; esac
    seen="$seen${v%%@*} "
  done
}

network_declaration(){
  local dir="$1" name="$2" f n=0 line k v seen=" " size
  D_chain_id=""; D_node=""; D_relay=""; D_capacity_url=""; D_config_url=""; D_hw_report_url=""; D_min_gas_price=""
  D_statesync_rpc=""; D_account_url=""; D_genesis_url=""; D_genesis_sha256=""; D_seeds=""; D_persistent_peers=""; D_p2p_witnesses=""
  local -a ss
  [[ $name =~ ^[a-z0-9][a-z0-9-]{0,49}$ ]] || { echo "'$name' is not a network name (lowercase letters, digits and -)"; return 2; }
  f="$dir/$name.conf"
  [ -f "$f" ] && [ -r "$f" ] || { echo "network '$name' has no declaration in this clone: $f is not readable"; return 2; }
  size="$(wc -c < "$f" | tr -dc '0-9')"
  [ "${size:-0}" -le 65536 ] || { echo "$f exceeds 65536 bytes"; return 2; }
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1)); line="${line%$'\r'}"
    line="${line#"${line%%[![:space:]]*}"}"; line="${line%"${line##*[![:space:]]}"}"
    case "$line" in ''|'#'*) continue ;; esac
    case "$line" in *=*) ;; *) echo "$name.conf:$n: line is not key=value"; return 2 ;; esac
    k="${line%%=*}"; v="${line#*=}"
    k="${k%"${k##*[![:space:]]}"}"; v="${v#"${v%%[![:space:]]*}"}"
    case "$k" in
      chain_id|node|relay|capacity_url|config_url|hw_report_url|min_gas_price|statesync_rpc|account_url) ;;
      genesis_url|genesis_sha256|seeds|persistent_peers|p2p_witnesses) ;;
      '') echo "$name.conf:$n: line is not key=value"; return 2 ;;
      *) echo "$name.conf:$n: $k: unknown key"; return 2 ;;
    esac
    case "$seen" in *" $k "*) echo "$name.conf:$n: $k: given twice"; return 2 ;; esac
    seen="$seen$k "
    printf -v "D_$k" '%s' "$v"
  done < "$f"
  while [ "${D_relay%/}" != "$D_relay" ]; do D_relay="${D_relay%/}"; done
  [ -n "$D_chain_id" ] || { echo "network '$name' is not declared yet: chain_id is empty in $f"; return 2; }
  [[ $D_chain_id =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || { echo "$name.conf: chain_id: not a chain id"; return 2; }
  if [ -n "$D_node" ] && ! [[ $D_node =~ ^(tcp|http|https)://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]]; then
    echo "$name.conf: node: not a tcp, http or https node address"; return 2
  fi
  for k in relay capacity_url config_url hw_report_url account_url; do
    v="D_$k"
    if [ -n "${!v}" ] && ! [[ ${!v} =~ ^https?://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]]; then
      echo "$name.conf: $k: not an http(s) URL"; return 2
    fi
  done
  # config_url names the network-info file (the kit's addresses, its floor, the consensus epoch): https only (G33),
  # as config.go::LoadNetwork reads it.
  if [ -n "$D_config_url" ] && [[ $D_config_url != https://* ]]; then
    echo "$name.conf: config_url: not an https URL: the network-info file is read over TLS only"; return 2
  fi
  # min_gas_price is the minimum gas price the Go miner pays at (G51), in the node's grammar as the miner reads it
  # (config.go::parseNetwork, chain.go::GasPrice): a plain decimal of at most 18 decimals, then udndr, above zero.
  # None declared is the running testnet's, which pays nothing.
  if [ -n "$D_min_gas_price" ] && ! gas_price_form "$D_min_gas_price"; then
    echo "$name.conf: min_gas_price: not a price above zero of the form <decimal>udndr, at most 18 decimals"; return 2
  fi
  # statesync_rpc: one to four https URLs, comma separated, as config.go::parseNetwork reads them (a trust point is
  # read over TLS only).
  if [ -n "$D_statesync_rpc" ]; then
    [[ $D_statesync_rpc != *, ]] || { echo "$name.conf: statesync_rpc: not a list of https URLs"; return 2; }
    IFS=',' read -r -a ss <<< "$D_statesync_rpc"
    [ "${#ss[@]}" -le 4 ] || { echo "$name.conf: statesync_rpc: more than four servers"; return 2; }
    for v in "${ss[@]}"; do
      v="${v#"${v%%[![:space:]]*}"}"; v="${v%"${v##*[![:space:]]}"}"
      [[ $v =~ ^https://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]] || { echo "$name.conf: statesync_rpc: not a list of https URLs"; return 2; }
    done
  fi
  # The genesis a node starts from (config.go::parseNetwork): https only, its digest in 64 lowercase hex digits,
  # the two together or not at all; then the first peers it dials.
  if [ -n "$D_genesis_url" ] && ! [[ $D_genesis_url =~ ^https://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]]; then
    echo "$name.conf: genesis_url: not an https URL: the genesis is read over TLS only"; return 2
  fi
  if [ -n "$D_genesis_sha256" ] && ! [[ $D_genesis_sha256 =~ ^[0-9a-f]{64}$ ]]; then
    echo "$name.conf: genesis_sha256: not a sha256 in 64 lowercase hex digits"; return 2
  fi
  if [ "${D_genesis_url:+given}" != "${D_genesis_sha256:+given}" ]; then
    echo "$name.conf: genesis_url and genesis_sha256 are declared together or not at all"; return 2
  fi
  local witness witness_keys witness_format
  local -a witnesses
  if [ -n "$D_p2p_witnesses" ]; then
    [[ $D_p2p_witnesses != *, ]] || { echo "$name.conf: invalid p2p_witnesses"; return 2; }
    IFS=',' read -r -a witnesses <<< "$D_p2p_witnesses"
    [ "${#witnesses[@]}" -le 4 ] || { echo "$name.conf: invalid p2p_witnesses"; return 2; }
    witness_keys=" "
    witness_format='^https://(\[[a-fA-F0-9:]+\]|[a-zA-Z0-9.-]+)(:[0-9]{1,5})?/[a-zA-Z0-9_./-]+#[a-f0-9]{64}$'
    for witness in "${witnesses[@]}"; do
      case "$witness_keys" in *" ${witness##*#} "*) { echo "$name.conf: invalid p2p_witnesses"; return 2; } ;; esac
      witness_keys+="${witness##*#} "
      [[ $witness =~ $witness_format ]] || { echo "$name.conf: invalid p2p_witnesses"; return 2; }
    done
  fi

  if { [ -n "$D_seeds" ] && ! seeds_form "$D_seeds"; } || { [ -n "$D_persistent_peers" ] && ! seeds_form "$D_persistent_peers"; }; then
    echo "$name.conf: seeds: not a list of distinct <node id>@<host>:<port> peers, sixteen at most"; return 2
  fi
  return 0
}

network_declared(){
  local why
  [ -e "$1/$2.conf" ] || return 1
  if why="$(network_declaration "$1" "$2")"; then
    network_declaration "$1" "$2" > /dev/null
    [ -n "$D_config_url" ] || return 1
    return 0
  fi
  case "$why" in "network '$2' is not declared yet: chain_id is empty in "*) return 1 ;; esac
  printf '%s\n' "$why"
  return 2
}
