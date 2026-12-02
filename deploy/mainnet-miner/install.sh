#!/usr/bin/env bash
# deploy/mainnet-miner/install.sh -- install the Go miner for one network, on this host.
#
# Run it from the clone, never piped from the network. It prints a plan first and writes or starts nothing
# without --yes. With --yes it writes, under <dir>/<chain id>/, the miner's settings file
# (dendra-miner.conf), the keyring passphrase (secrets/keyring-passphrase) and the .env of the compose file
# beside it (deploy/mainnet-miner/docker-compose.yml), then pulls the pinned image and starts the project of
# that network. Two networks share no directory, no passphrase and no volume.
#
# The image is the one the release signs (G33), never a pin committed to the clone. Before anything is written,
# --yes checks, and refuses on any doubt:
#   - the consensus epoch the chain answers, read over https from the declaration's config_url (the
#     CONSENSUS_EPOCH line of network-info.txt): the clone's docker/CONSENSUS_EPOCH must be that epoch, never an
#     older one, and the image is pinned with that epoch as its floor;
#     (a limit: after an upgrade, network-info.txt declares the old epoch until it is republished, and a clone of
#     the old epoch then installs; a reading of the chain itself is follow-up work);
#   - the clone sits on one release tag vX.Y.Z, named so by its own signed object, whose SSH signature verifies with
#     the clone's docker/RELEASE_SIGNERS (git verify-tag, as deploy/join.sh does). On a first install that file
#     vouches for itself (the HTTPS clone is trusted for it, as for the genesis pin): its fingerprints are printed to
#     be compared with the project's published keys, and its SHA-256 is recorded, so that a later run over another
#     file is refused unless --accept-new-signers;
#   - the signed revocations (tags revoke-<n>) are fetched from origin into the clone, and read on every run;
#   - dendra-updater is built from this clone (chain/cmd/dendra-updater) in the Go image that
#     docker/Dockerfile.miner-go pins by digest, and its verb image-pin reads miner-go-image.txt from the
#     release's signed files: SHA256SUMS signed by a key of docker/RELEASE_SIGNERS, neither the tag nor the key
#     revoked, built for that tag and for an epoch at least the chain's (chain/cmd/dendra-updater/imagepin.go).
# --image skips all of that, for a testnet image built from this tree only; the mainnet refuses it.
# A fresh install applies no minimum age to a release: the delay of the automatic update (dendra-updater,
# schedule.go) protects a fleet that updates by itself, an install is one machine and a person.
#
# Exit codes: 0 done (or the plan only), 2 refused with the reason named (nothing changed), 1 failure.
#
# Usage: bash deploy/mainnet-miner/install.sh --network mainnet|testnet --model <id> --judge on|off [options] [--yes]
#   --network    the network to join; its declaration is deploy/networks/<network>.conf of this clone
#   --model      the served model id (the miner refuses models=auto)
#   --judge      on or off, stated; the judge's automatic role is not ported
#   --owner      the owner's wallet (dendra1...): the address the chain pays this miner's income to, the
#                payout_address its registration writes. This machine's own key registers the miner (it needs no
#                coin: the account service opens its account, and the chain asks no stake in the first 30 days of
#                the welcome). Checked before anything is written (checksum, length, no module account)
#   --wallet     the same as --owner when --owner is not given. Without either, the environment's
#                DENDRA_PAYOUT_ADDRESS is taken (the name a rented pod sets). --wallet new makes a new wallet at --yes,
#                on this terminal only: its 24 words are shown once and three are asked back, and only its address is
#                kept (refused on a rented host, where DENDRA_RENTED_HOST or /etc/dendra/rented-host is set). One of
#                --wallet or --owner is required (one miner, one wallet): a miner whose income goes to this
#                machine's key is lost with the machine
#   --owner-signs  the owner mode: the owner's wallet, not this machine, signs the registration and bonds the stake
#                (dendra-miner wallet sign), and alone updates or deletes the miner
#   --node URL   a node address for the settings file: https://, or tcp:// and http:// to this machine only
#   --stake-max  the stake cap, in udndr, a whole number, or auto (the default): the stake the chain requires of the
#                role, never more than the role's minimum
#   --no-auto-stake  the kit does not complete the stake out of this machine's balance: the income goes to the
#                wallet from the registration on, and a stake under the one the chain requires receives no work
#   --no-node    no node on this machine: the miner reads the network's node. By default a node runs beside the
#                miner (about two weeks of blocks, at most 3 GB of memory), and with --judge on only from 29 GB of
#                system memory: under that the judge comes first and no node runs
#   --no-upnp    the node asks the router for no port (TCP 26656): it reaches its peers but receives none
#   --no-gpu     give the engine no NVIDIA card, though this host has one. A card nvidia-smi lists is given to the engine
#                (docker-compose.gpu.yml) after a test that Docker hands it to a container (docker run --gpus all, before
#                anything is written); a card Docker cannot hand over is a refusal that names the fix. A model that runs
#                on the CPU is refused by the miner (selftest/guard.go): with no card, --judge off is refused, and a
#                card recorded by an earlier run is never dropped but by --no-gpu (a machine that only judges: --judge on)
#   --image      <ref>@sha256:<64 hex>, testnet only: an image built from this tree, not verified by a release
#                signature (by default the image is read from the signed files of the release the clone sits on)
#   --dir        where the per-chain-id directories go (default $HOME/dendra-miner)
#   --accept-new-signers   take a docker/RELEASE_SIGNERS other than the one recorded at the first install of this
#                chain id (a key rotation you have checked against the project's published keys)
#   --yes        write the files and start the miner
# Environment, set by deploy/install.ps1 under WSL:
#   DENDRA_WINDOWS_PORT_FORWARD  nat or mirrored: Windows forwards TCP 26656 to WSL and asks the router itself, so no
#                UPnP request is made from Linux
#   DENDRA_EXTERNAL_ADDRESS      host:port the node announces to its peers
set -u
export LC_ALL=C

KITDIR="$(cd "${BASH_SOURCE[0]%/*}" 2>/dev/null && pwd -P)" || { printf 'install failed: cannot resolve the directory of this script\n' >&2; exit 1; }
REPO="${KITDIR%/deploy/mainnet-miner}"
[ "$REPO" != "$KITDIR" ] || { printf 'install refused: this script must run from deploy/mainnet-miner/ of the clone (%s)\n' "$KITDIR" >&2; exit 2; }

say(){ printf '%s\n' "$*"; }
refuse(){ printf 'install refused: %s\n' "$*" >&2; exit 2; }
fail(){ printf 'install failed: %s\n' "$*" >&2; exit 1; }
# transport_ok <url>: the miner's transport rule for a network address (G76,
# chain/cmd/dendra-miner/internal/wire/transport.go::CheckTransport): https, or http and tcp to a local host only,
# a loopback address or localhost (transport.go::LocalHost). Any other name, a one-label one such as dendra-node
# included, goes to the host's DNS, and a private address is a path. The port, when given, is digits.
transport_ok(){
  local u="$1" auth host rest o
  case "$u" in https://*) return 0 ;; http://*|tcp://*) ;; *) return 1 ;; esac
  auth="${u#*://}"; auth="${auth%%[/?#]*}"
  if [[ $auth == \[* ]]; then
    [[ $auth == *\]* ]] || return 1
    host="${auth#\[}"; rest="${host#*\]}"; host="${host%%\]*}"
  else
    host="${auth%%:*}"; rest="${auth#"$host"}"
  fi
  [[ -z $rest || $rest =~ ^:[0-9]{1,5}$ ]] || return 1
  host="${host,,}"
  case "$host" in localhost|::1) return 0 ;; esac
  [[ $host =~ ^127\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || return 1
  for o in "${BASH_REMATCH[@]:1}"; do
    [[ $o =~ ^(0|[1-9][0-9]{0,2})$ ]] && [ "$o" -le 255 ] || return 1
  done
  return 0
}
CLEAR="is read unencrypted from a host that is not local: use https (plain http or tcp only for a loopback address or localhost)"

usage(){
  sed -n '/^# Usage:/,/^set -u/p' "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//'
}

# --- the options ------------------------------------------------------------------------------------------------
NETWORK=""; MODEL=""; JUDGE=""; OWNER=""; WALLET=""; NODE=""; STAKE=""; IMAGE=""; DIR=""; YES=0; ACCEPT_NEW_SIGNERS=0
OWNER_SIGNS=0; NO_AUTO_STAKE=0; NO_NODE=0; NO_UPNP=0; NO_GPU=0

# take <variable> <option> <value> -> sets the variable; an option given twice or empty is a refusal.
take(){
  [ -n "$3" ] || refuse "$2 needs a value"
  [ -z "${!1}" ] || refuse "$2 is given twice"
  printf -v "$1" '%s' "$3"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --yes) YES=1; shift ;;
    --accept-new-signers) ACCEPT_NEW_SIGNERS=1; shift ;;
    --owner-signs) OWNER_SIGNS=1; shift ;;
    --no-auto-stake) NO_AUTO_STAKE=1; shift ;;
    --no-node) NO_NODE=1; shift ;;
    --no-upnp) NO_UPNP=1; shift ;;
    --no-gpu) NO_GPU=1; shift ;;
    -h|--help) usage; exit 0 ;;
    --network|--model|--judge|--owner|--wallet|--node|--stake-max|--image|--dir)
      [ $# -ge 2 ] || refuse "$1 needs a value"
      case "$1" in
        --network)   take NETWORK "$1" "$2" ;;
        --model)     take MODEL "$1" "$2" ;;
        --judge)     take JUDGE "$1" "$2" ;;
        --owner)     take OWNER "$1" "$2" ;;
        --wallet)    take WALLET "$1" "$2" ;;
        --node)      take NODE "$1" "$2" ;;
        --stake-max) take STAKE "$1" "$2" ;;
        --image)     take IMAGE "$1" "$2" ;;
        --dir)       take DIR "$1" "$2" ;;
      esac
      shift 2 ;;
    -*) refuse "unknown option $(printf '%s' "$1" | cut -c1-40) (see --help)" ;;
    # A word that is no option is never printed: it may be the second word of a recovery phrase given to --wallet
    # without quotes.
    *) refuse "an argument that is no option was given (its value is not printed: if a phrase was typed after --wallet, treat it as exposed and move what it holds; see --help)" ;;
  esac
done

# --- the values: the same expressions the miner applies (chain/cmd/dendra-miner/internal/config/config.go) -----
[ -n "$NETWORK" ] || refuse "--network is required: mainnet or testnet"
case "$NETWORK" in mainnet|testnet) ;; *) refuse "--network $NETWORK is not mainnet or testnet" ;; esac

[ -n "$MODEL" ] || refuse "--model is required: the served model id (the miner refuses models=auto)"
[ "$MODEL" != auto ] || refuse "--model auto is refused: the miner needs the served model named"
[[ $MODEL =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ ]] || refuse "--model $MODEL is not a model id (one id, letters, digits and ._:/-)"

case "$JUDGE" in
  on|off) ;;
  auto) refuse "--judge auto is refused: the automatic role of the judge (G103) is not ported; choose --judge on or --judge off" ;;
  '') refuse "--judge is required and explicit: --judge on or --judge off" ;;
  *) refuse "--judge $JUDGE is not on or off" ;;
esac

# The module accounts of the chain (x/jobs/types/payee.go::ChainModuleAccounts, in its order), each the first 20 bytes
# of the SHA-256 of its name: the chain never pays a miner there. TestInstallerModuleAccountsAreTheChains derives them
# again from the chain's list and fails when the two differ.
PAYOUT_MODULES="dendra17xpfvakm2amg962yls6f84z3kell8c5l27cvat dendra1jv65s3grqf6v6jl3dp4t6c9t9rk99cd8aclslf dendra1fl48vsnmsdzcv85q5d2q4z5ajdha8yu30ujr0p dendra1tygms3xhhs3yv487phx3dw4a95jn7t7lmuwje4 dendra10d07y265gmmuvt4z0w9aw880jnsr700jq9gfq9 dendra1yl6hdjhmkf37639730gffanpzndzdpmh5cd9p4 dendra1vlthgax23ca9syk7xgaz347xmf4nunefa0dm6x dendra1tkdp0jmsh9en4twqwwjycgvgn5enykr5qshcfw dendra1q6tym5h6cd3cxcqua9eflkf5rct8c6rsn92wrf"
# payout_check <address> -> 0 when the chain records it as a payout address, else 1 and the reason on stdout: the
# miner's rule (chain/cmd/dendra-miner/internal/config/payout.go::PayoutAddressWhy, the chain's payoutAccount):
# lowercase dendra1, a bech32 checksum that holds (BIP-173: an address one character off is a refusal, not pay sent
# to an account nobody holds), the 20 bytes of a key or the 32 of a derived account, and no module account.
payout_check(){
  local a="$1" cs="qpzry9x8gf2tvdw0s3jn54khce6mua7l" hrp="dendra" d c p i b v n chk=1
  local -a gen=(0x3b6a57b2 0x26508e6d 0x1ea119fa 0x3d4233dd 0x2a1462b3) vals=()
  [[ $a =~ ^dendra1([02-9ac-hj-np-z]{7,})$ ]] || { echo "not a dendra1 address in lowercase"; return 1; }
  d="${BASH_REMATCH[1]}"
  for ((i = 0; i < ${#hrp}; i++)); do printf -v c '%d' "'${hrp:i:1}"; vals+=($((c >> 5))); done
  vals+=(0)
  for ((i = 0; i < ${#hrp}; i++)); do printf -v c '%d' "'${hrp:i:1}"; vals+=($((c & 31))); done
  for ((i = 0; i < ${#d}; i++)); do p="${cs%%"${d:i:1}"*}"; vals+=(${#p}); done
  for v in "${vals[@]}"; do
    b=$((chk >> 25)); chk=$((((chk & 0x1ffffff) << 5) ^ v))
    for i in 0 1 2 3 4; do (( (b >> i) & 1 )) && chk=$((chk ^ gen[i])); done
  done
  [ "$chk" = 1 ] || { echo "not a dendra1 address: its checksum does not hold (a character is wrong or missing)"; return 1; }
  n=$((${#d} - 6))
  if [ "$n" != 32 ] && { [ "$n" != 52 ] || (( ${vals[${#vals[@]} - 7]} & 15 )); }; then
    echo "not an account address: an account holds 20 or 32 bytes"; return 1
  fi
  case " $PAYOUT_MODULES " in *" $a "*) echo "the account of a module, which the chain never pays a miner"; return 1 ;; esac
  return 0
}
# The owner's wallet is paid: an address of this chain whose checksum holds (an owner one character off is income
# sent to an account nobody holds). With --owner-signs it signs the registration as well: the 20 bytes of a key, not
# a derived account (chain/cmd/dendra-miner/internal/config/payout.go::OwnerAddressWhy).
if [ -n "$OWNER" ]; then
  [[ $OWNER =~ ^dendra1[02-9ac-hj-np-z]{38,90}$ ]] || refuse "--owner is not a dendra1 address"
  why="$(payout_check "$OWNER")" || refuse "--owner $OWNER is refused: $why"
  if [ "$OWNER_SIGNS" = 1 ]; then
    [[ $OWNER =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] || refuse "--owner $OWNER is the address of a derived account, which holds no key and cannot sign the registration (--owner-signs): pass the wallet that owns the miner"
  fi
fi
# A rented host (a pod, a HiveOS rig) is not the miner's own machine: its image or its package sets the flag, and no
# wallet is made or typed there (no wallet words on a rented machine; the kit reads the same flag,
# chain/cmd/dendra-miner/internal/wallet/terminal.go::RentedHost). A file that cannot be read sets it too.
RENTED=""
if [ -n "${DENDRA_RENTED_HOST:-}" ] && [ "${DENDRA_RENTED_HOST}" != 0 ]; then
  RENTED="DENDRA_RENTED_HOST is set"
elif [ -e /etc/dendra/rented-host ] || [ -L /etc/dendra/rented-host ]; then
  RENTED="/etc/dendra/rented-host exists"
elif [ -e /etc/dendra ] && ! [ -r /etc/dendra ]; then
  RENTED="/etc/dendra cannot be read, so a rented host cannot be ruled out"
fi
# --wallet new: a new wallet, made at --yes by the image on this terminal (wallet_create below).
WALLET_NEW=0
if [ "$WALLET" = new ]; then
  WALLET=""; WALLET_NEW=1
  [ -z "$OWNER" ] || refuse "--wallet new makes the wallet that owns this miner: --owner is not given with it (pass --owner and --wallet dendra1..., or --wallet new alone)"
  [ -z "$RENTED" ] || refuse "--wallet new is refused on a rented host ($RENTED): no wallet is made or typed on a machine that is not yours. Create the wallet on your own computer (the site's wallet, https://app.dendranetwork.com/wallet/) and pass its address with --wallet dendra1..."
  { [ -t 0 ] && [ -t 1 ]; } || refuse "--wallet new needs an interactive terminal: the 24 words are shown on this terminal only, never through a pipe, a file or a log. Run it from a terminal, or pass an existing wallet with --wallet dendra1..."
fi
# The wallet: --wallet, else DENDRA_PAYOUT_ADDRESS, the name a rented pod sets. A value with spaces is never printed:
# it may be a recovery phrase pasted in the wrong field.
WALLET_FROM="--wallet"
if [ -z "$WALLET" ] && [ "$WALLET_NEW" = 0 ] && [ -n "${DENDRA_PAYOUT_ADDRESS:-}" ]; then WALLET="$DENDRA_PAYOUT_ADDRESS"; WALLET_FROM="DENDRA_PAYOUT_ADDRESS"; fi
if [ -n "$WALLET" ]; then
  case "$WALLET" in
    *[[:space:]]*) refuse "$WALLET_FROM holds several words: it looks like a recovery phrase, which never belongs here; its value is not printed. If it is a real phrase, treat it as exposed and move what it holds" ;;
  esac
  if [[ $WALLET =~ ^(0[xX])?[0-9A-Fa-f]{64}$ ]]; then
    refuse "$WALLET_FROM looks like a private key, which never belongs here; its value is not printed. If it is a real key, treat it as exposed and move what it holds"
  fi
  # The refused value is printed only when it is plainly an address (dendra1 and the bech32 characters): anything
  # else may be a secret pasted in the wrong field (words joined by other separators, a key in another encoding).
  shown="the value (not printed: it is not written like an address)"
  [[ $WALLET =~ ^dendra1[02-9ac-hj-np-z]{1,100}$ ]] && shown="$WALLET"
  why="$(payout_check "$WALLET")" || refuse "$WALLET_FROM $shown is refused: $why"
fi
# One miner, one wallet (R257): the miner pays a wallet that is not this machine's key, so that the machine, its
# backup or its passphrase lost or taken loses no income. The machine's key registers the miner by default (R273);
# with --owner-signs the owner's wallet signs it and owns the miner.
if [ -z "$OWNER" ] && [ -z "$WALLET" ] && [ "$WALLET_NEW" = 0 ]; then
  refuse "a wallet is required (one miner, one wallet): pass --wallet dendra1... (your wallet's address, from the site's wallet, https://app.dendranetwork.com/wallet/, or another computer), --owner dendra1..., or --wallet new to make one on this terminal"
fi
OWNER_FROM="--owner"
if [ "$OWNER_SIGNS" = 1 ]; then
  if [ -z "$OWNER" ] && [ -n "$WALLET" ]; then
    # An address the chain can pay is an account; the owner signs, so it is the 20 bytes of a key.
    [[ $WALLET =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] || refuse "$WALLET_FROM is the address of a derived account, which cannot sign the registration: pass the wallet that owns the miner with --owner dendra1..."
    OWNER="$WALLET"; OWNER_FROM="the wallet ($WALLET_FROM)"
  fi
  [ -n "$OWNER" ] || [ "$WALLET_NEW" = 1 ] || refuse "--owner-signs needs the owner's wallet: pass --owner dendra1..."
else
  # Self-registration (R273): this machine's key registers the miner, and the owner's wallet is the one paid.
  # --owner and --wallet then name the same thing: two different addresses are a mistake, not a choice.
  if [ -n "$OWNER" ] && [ -n "$WALLET" ] && [ "$OWNER" != "$WALLET" ]; then
    refuse "--owner $OWNER and $WALLET_FROM $WALLET name two wallets: the owner's wallet is the one paid, so pass one of them (or --owner-signs, for the owner to sign the registration and $WALLET_FROM to be paid)"
  fi
  if [ -z "$WALLET" ] && [ -n "$OWNER" ]; then WALLET="$OWNER"; WALLET_FROM="--owner"; fi
  OWNER=""
fi
if [ -n "$NODE" ]; then
  [[ $NODE =~ ^(tcp|http|https)://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]] || refuse "--node is not a tcp, http or https node address"
  transport_ok "$NODE" || refuse "--node $CLEAR"
fi
# auto is the miner's default (config.go: stake_max=auto): no line is written for it.
[ "$STAKE" != auto ] || STAKE=""
if [ -n "$STAKE" ]; then
  [[ $STAKE =~ ^(0|[1-9][0-9]*)$ ]] || refuse "--stake-max is not a whole number of udndr, nor auto"
  [ "${#STAKE}" -le 20 ] || refuse "--stake-max does not fit in 64 bits"
  # Same length, so the string comparison is the numeric one (2^64 - 1 is the largest the miner parses).
  # shellcheck disable=SC2071
  if [ "${#STAKE}" -eq 20 ] && [[ $STAKE > 18446744073709551615 ]]; then refuse "--stake-max does not fit in 64 bits"; fi
fi

if [ -z "$DIR" ]; then
  [ -n "${HOME:-}" ] || refuse "HOME is not set: pass --dir"
  DIR="$HOME/dendra-miner"
fi
case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac
while [ "${#DIR}" -gt 1 ] && [ "${DIR%/}" != "$DIR" ]; do DIR="${DIR%/}"; done
[[ $DIR =~ ^/[A-Za-z0-9._/-]+$ ]] || refuse "the directory $DIR has characters the compose file cannot carry: use letters, digits and ._/- (pass --dir)"
case "$DIR/" in */../*) refuse "the directory $DIR has a .. component" ;; esac

# --- the network's declaration, read as the miner reads it (config::LoadNetwork) ------------------------------------
trim(){ local s="$1"; s="${s#"${s%%[![:space:]]*}"}"; s="${s%"${s##*[![:space:]]}"}"; printf '%s' "$s"; }

DECL="$REPO/deploy/networks/$NETWORK.conf"
D_chain_id=""; D_node=""; D_relay=""; D_capacity_url=""; D_config_url=""; D_hw_report_url=""; D_min_gas_price=""
D_statesync_rpc=""; D_account_url=""; D_genesis_url=""; D_genesis_sha256=""; D_seeds=""
[ -f "$DECL" ] && [ -r "$DECL" ] || refuse "the declaration of network $NETWORK is not readable: $DECL"
[ "$(wc -c < "$DECL" | tr -dc '0-9')" -le 65536 ] || refuse "$DECL exceeds 65536 bytes"
n=0; seen=" "
while IFS= read -r line || [ -n "$line" ]; do
  n=$((n + 1)); line="${line%$'\r'}"; line="$(trim "$line")"
  case "$line" in ''|'#'*) continue ;; esac
  case "$line" in *=*) ;; *) refuse "$NETWORK.conf:$n: line is not key=value" ;; esac
  k="$(trim "${line%%=*}")"; v="$(trim "${line#*=}")"
  case "$k" in
    chain_id|node|relay|capacity_url|config_url|hw_report_url|min_gas_price|statesync_rpc|account_url) ;;
    genesis_url|genesis_sha256|seeds) ;;
    '') refuse "$NETWORK.conf:$n: line is not key=value" ;;
    *) refuse "$NETWORK.conf:$n: $k: unknown key" ;;
  esac
  case "$seen" in *" $k "*) refuse "$NETWORK.conf:$n: $k: given twice" ;; esac
  seen="$seen$k "
  printf -v "D_$k" '%s' "$v"
done < "$DECL"
while [ "${D_relay%/}" != "$D_relay" ]; do D_relay="${D_relay%/}"; done

[ -n "$D_chain_id" ] || refuse "network $NETWORK is not declared yet: chain_id is empty in $DECL (it is filled at genesis)"
[[ $D_chain_id =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || refuse "chain_id in $DECL is not a chain id"
[ -n "$D_relay" ] || refuse "network $NETWORK is not declared yet: relay is empty in $DECL"
http_url(){ [[ $1 =~ ^https?://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]]; }
http_url "$D_relay" || refuse "relay in $DECL is not an http(s) URL"
transport_ok "$D_relay" || refuse "relay in $DECL $CLEAR"
[ -z "$D_capacity_url" ] || http_url "$D_capacity_url" || refuse "capacity_url in $DECL is not an http(s) URL"
[ -z "$D_capacity_url" ] || transport_ok "$D_capacity_url" || refuse "capacity_url in $DECL $CLEAR"
# config_url names the network-info file the consensus epoch is read from (G33): https only, as the miner reads it.
[ -z "$D_config_url" ] || { [[ $D_config_url == https://* ]] && http_url "$D_config_url"; } || refuse "config_url in $DECL is not an https URL: the network-info file is read over TLS only"
[ -z "$D_hw_report_url" ] || http_url "$D_hw_report_url" || refuse "hw_report_url in $DECL is not an http(s) URL"
[ -z "$D_hw_report_url" ] || transport_ok "$D_hw_report_url" || refuse "hw_report_url in $DECL $CLEAR"
# account_url is the account service that opens a new key's account (R273 e), a network address as the miner reads it.
[ -z "$D_account_url" ] || http_url "$D_account_url" || refuse "account_url in $DECL is not an http(s) URL"
[ -z "$D_account_url" ] || transport_ok "$D_account_url" || refuse "account_url in $DECL $CLEAR"
# statesync_rpc lists the servers a node takes its state sync trust point from (config.go::LoadNetwork): https only,
# one to four, comma-separated. The node of this machine needs it: without it no node is started here.
SS_N=0
if [ -n "$D_statesync_rpc" ]; then
  IFS=',' read -r -a ss_list <<< "$D_statesync_rpc"
  [[ $D_statesync_rpc != *, ]] || refuse "statesync_rpc in $DECL is not a list of https URLs"
  for u in "${ss_list[@]}"; do
    u="$(trim "$u")"
    { [[ $u == https://* ]] && http_url "$u"; } || refuse "statesync_rpc in $DECL is not a list of https URLs: a trust point is read over TLS only"
    SS_N=$((SS_N + 1))
  done
  [ "$SS_N" -le 4 ] || refuse "statesync_rpc in $DECL names more than four servers"
fi
# min_gas_price is the price the miner pays at (G51), in the node's grammar as the miner reads it
# (config.go::parseNetwork, chain.go::GasPrice): a plain decimal of at most 18 decimals, then udndr, above zero.
if [ -n "$D_min_gas_price" ]; then
  [[ $D_min_gas_price =~ ^([0-9]+)(\.([0-9]+))?udndr$ ]] && [ "${#BASH_REMATCH[3]}" -le 18 ] \
    && [[ ${BASH_REMATCH[1]}${BASH_REMATCH[3]} == *[1-9]* ]] \
    || refuse "min_gas_price in $DECL is not a price above zero of the form <decimal>udndr, at most 18 decimals"
fi
# The miner refuses a declaration without node even when the settings file names one (config.go::LoadNetwork):
# --node cannot stand in for it here either.
[ -n "$D_node" ] || refuse "network $NETWORK is not declared yet: node is empty in $DECL (--node does not replace it)"
[[ $D_node =~ ^(tcp|http|https)://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]] || refuse "node in $DECL is not a tcp, http or https node address"
transport_ok "$D_node" || refuse "node in $DECL $CLEAR"
CHAIN="$D_chain_id"
# genesis_url, genesis_sha256 and seeds are what a node of the kit starts from, written at genesis: this script
# uses none of them and holds the file to the miner's rules for them (config.go::parseNetwork, seedList).
if [ -n "$D_genesis_url" ] && ! { [[ $D_genesis_url == https://* ]] && http_url "$D_genesis_url"; }; then
  refuse "genesis_url in $DECL is not an https URL: the genesis is read over TLS only"
fi
[[ -z $D_genesis_sha256 || $D_genesis_sha256 =~ ^[0-9a-f]{64}$ ]] || refuse "genesis_sha256 in $DECL is not a sha256 in 64 lowercase hex digits"
[ "${D_genesis_url:+given}" = "${D_genesis_sha256:+given}" ] || refuse "genesis_url and genesis_sha256 are declared together or not at all in $DECL"
if [ -n "$D_seeds" ]; then
  BAD_SEEDS="seeds in $DECL is not a list of distinct <node id>@<host>:<port> peers, sixteen at most"
  [[ $D_seeds != *, ]] || refuse "$BAD_SEEDS"
  IFS=',' read -r -a seed_peers <<< "$D_seeds"
  [ "${#seed_peers[@]}" -le 16 ] || refuse "$BAD_SEEDS"
  seen=" "
  for u in "${seed_peers[@]}"; do
    u="$(trim "$u")"
    [[ $u =~ ^[0-9a-f]{40}@[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?:([0-9]{1,5})$ ]] || refuse "$BAD_SEEDS"
    [ $((10#${BASH_REMATCH[2]})) -ge 1 ] && [ $((10#${BASH_REMATCH[2]})) -le 65535 ] || refuse "$BAD_SEEDS"
    case "$seen" in *" $u "*) refuse "$BAD_SEEDS" ;; esac
    seen="$seen$u "
  done
fi

# --- an amount for a person: DNDR only (R277), from a whole number of udndr (1 DNDR = 1 000 000 udndr) --------------
dndr(){
  local u="$1" w f
  [ "${#u}" -gt 6 ] && { w="${u:0:${#u}-6}"; f="${u: -6}"; } || { w=0; f="$(printf '%06d' "$((10#$u))")"; }
  while [ -n "$f" ] && [ "${f%0}" != "$f" ]; do f="${f%0}"; done
  printf '%s%s DNDR' "$w" "${f:+.$f}"
}

# --- the memory, the node and its port ---------------------------------------------------------------------------------
# The memory is the system total (MemTotal), as deploy/hw_probe.sh reads it for the judge's gate; DENDRA_MEMINFO names
# another file for a bench. The judge on the CPU needs MOE_CPU_MIN_RAM_MB
# (chain/cmd/dendra-miner/internal/judgerole/gate.go::DefaultMinRAMMB, never under HardMinRAMMB), and the judge and
# the node together NODE_JUDGE_MIN_MB, 29 GB: the node is capped at 3 GB (docker-compose.node.yml), and a machine under
# that keeps the judge and runs no node.
NODE_JUDGE_MIN_MB=$((29 * 1024))
JUDGE_MIN_MB="${DENDRA_MOE_CPU_MIN_RAM_MB:-26000}"
[[ $JUDGE_MIN_MB =~ ^[1-9][0-9]{0,8}$ ]] && [ "$JUDGE_MIN_MB" -ge 24000 ] || JUDGE_MIN_MB=24000
RAM_MB=""
if kb="$(sed -n 's/^MemTotal:[[:space:]]*\([0-9]\{1,12\}\) kB$/\1/p' "${DENDRA_MEMINFO:-/proc/meminfo}" 2>/dev/null | head -1)" && [ -n "$kb" ]; then
  RAM_MB=$((kb / 1024))
fi
if [ "$JUDGE" = on ]; then
  [ -n "$RAM_MB" ] || refuse "--judge on: the system memory could not be read (MemTotal of ${DENDRA_MEMINFO:-/proc/meminfo}), and an unread gate is not a pass: the judge needs $JUDGE_MIN_MB MB. Pass --judge off, or run this where the memory can be read"
  [ "$RAM_MB" -ge "$JUDGE_MIN_MB" ] || refuse "--judge on: this machine has $RAM_MB MB of system memory, and the judge on the CPU needs $JUDGE_MIN_MB MB (its model is loaded in memory): pass --judge off"
fi
# The node of this machine: on by default, with the trust point of its state sync read from statesync_rpc.
NODE_MODE=on; NODE_WHY=""
if [ "$NO_NODE" = 1 ]; then
  NODE_MODE=off; NODE_WHY="--no-node"
elif [ "$SS_N" = 0 ]; then
  NODE_MODE=off; NODE_WHY="the declaration names no statesync_rpc, so a node of this machine has no trust point to start from"
elif [ "$JUDGE" = on ] && [ "$RAM_MB" -lt "$NODE_JUDGE_MIN_MB" ]; then
  NODE_MODE=off; NODE_WHY="this machine has $RAM_MB MB of system memory, under the $NODE_JUDGE_MIN_MB MB the judge and a node need together: the judge comes first"
fi
NODE_COMPOSE="$KITDIR/docker-compose.node.yml"
if [ "$NODE_MODE" = on ] && ! [ -r "$NODE_COMPOSE" ]; then
  refuse "the node's compose file $NODE_COMPOSE is not in this clone: pass --no-node, or use a clone of a release that ships it"
fi
# Under WSL, install.ps1 forwards the node's port from Windows (DENDRA_WINDOWS_PORT_FORWARD, nat or mirrored) and asks
# the router itself: no UPnP request is made from Linux then. An external address it learned comes in
# DENDRA_EXTERNAL_ADDRESS, host:port, written for the node as its external_address.
WPF="${DENDRA_WINDOWS_PORT_FORWARD:-}"
case "$WPF" in ''|nat|mirrored) ;; *) refuse "DENDRA_WINDOWS_PORT_FORWARD is '${WPF//[^A-Za-z0-9._-]/?}', not nat or mirrored" ;; esac
EXT="${DENDRA_EXTERNAL_ADDRESS:-}"
if [ -n "$EXT" ]; then
  [[ $EXT =~ ^([A-Za-z0-9.-]{1,253}|\[[0-9A-Fa-f:]{2,39}\]):([1-9][0-9]{0,4})$ ]] && [ "${BASH_REMATCH[2]}" -le 65535 ] \
    || refuse "DENDRA_EXTERNAL_ADDRESS is not host:port"
fi
UPNP=on; UPNP_WHY=""
if [ "$NODE_MODE" = off ]; then
  UPNP=off; UPNP_WHY="no node on this machine"
elif [ "$NO_UPNP" = 1 ]; then
  UPNP=off; UPNP_WHY="--no-upnp: the node reaches its peers and receives none"
elif [ -n "$WPF" ]; then
  UPNP=off; UPNP_WHY="Windows forwards the port ($WPF mode, install.ps1), and asks the router itself"
fi

# --- the card ------------------------------------------------------------------------------------------------------------
# The host's reading only: the cards nvidia-smi -L lists (a failing or absent nvidia-smi is no card, and a listing with
# no "GPU n:" line is none). Whether Docker can hand a card to a container is tested at --yes (gpu_check below), with the
# engine's own image. DENDRA_GPU in the .env says what this run decided: on, off (--no-gpu) or none.
# nvidia-smi is looked for on PATH and then in the directories where the NVIDIA tools live outside it (under WSL they
# are in /usr/lib/wsl/lib), as deploy/install.sh does for its own run: kit_update.sh --cron replays this file under a
# bare PATH, and an update that found no tool would read no card and put a working engine back on the CPU.
# DENDRA_NVIDIA_DIRS names other directories (empty: none), for a bench that must read no real card.
GPU_COMPOSE="$KITDIR/docker-compose.gpu.yml"
NVIDIA_DIRS="${DENDRA_NVIDIA_DIRS-/usr/lib/wsl/lib:/usr/local/nvidia/bin:/opt/nvidia/bin}"
GPU_N=0; GPU_NAME=""; GPU_ON=0; GPU_STATE=none
SMI="$( PATH="$PATH${NVIDIA_DIRS:+:$NVIDIA_DIRS}"; command -v nvidia-smi 2>/dev/null )" || SMI=""
if [ -n "$SMI" ]; then
  TMO=(); command -v timeout >/dev/null 2>&1 && TMO=(timeout -k 2 30)
  if gl="$("${TMO[@]}" "$SMI" -L 2>/dev/null)"; then
    GPU_N="$(printf '%s\n' "$gl" | grep -c '^GPU [0-9][0-9]*:')" || true
    [[ $GPU_N =~ ^[0-9]+$ ]] || GPU_N=0
    [ "$GPU_N" -le 0 ] || GPU_NAME="$(printf '%s\n' "$gl" | sed -n '1s/^GPU [0-9]*: //;1s/ (UUID.*//p' | tr -cd '[:print:]' | cut -c1-80)"
  fi
fi
[ "$GPU_N" -le 0 ] || GPU_STATE=seen
[ "$NO_GPU" != 1 ] || [ "$GPU_STATE" != seen ] || GPU_STATE=off

# --- the image, pinned by digest ------------------------------------------------------------------------------------
# image_form <reference> <where it comes from>: a name and a full digest, never a tag, never a rehearsal reference.
image_form(){
  case "$1" in rehearsal-not-pushed/*) refuse "the image $1 was never pushed (a rehearsal reference)" ;; esac
  [[ $1 =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] || refuse "the image $1 ($2) is not <ref>@sha256:<64 lowercase hex>: a tag is not a pin"
}
if [ -n "$IMAGE" ]; then
  [ "$NETWORK" != mainnet ] || refuse "--image is refused on the mainnet: its image is the one the release signs (miner-go-image.txt), read at --yes"
  IMAGE_FROM="--image, not verified by a release signature"
  image_form "$IMAGE" "--image"
else
  IMAGE_FROM=release
fi

# --- the directory of this chain id ------------------------------------------------------------------------------------
CHAINDIR="$DIR/$CHAIN"
SEC="$CHAINDIR/secrets"
PF="$SEC/keyring-passphrase"
CONF="$CHAINDIR/dendra-miner.conf"
ENVF="$CHAINDIR/.env"

# The volumes are named by the network, not by the chain id: another chain id under the same network name in
# this directory would open the same keyring with another passphrase.
for other in "$DIR"/*/.env; do
  [ -f "$other" ] || continue
  [ "${other%/.env}" != "$CHAINDIR" ] || continue
  if [ "$(sed -n 's/^DENDRA_NETWORK=//p' "$other" | head -1 | tr -d '\r[:space:]')" = "$NETWORK" ]; then
    refuse "network $NETWORK is already installed for another chain id in ${other%/.env}: its volumes are named by the network and would be shared"
  fi
done

# MINER_ID, as deploy/join.sh derives it (a pseudonym of the machine id, never the hostname), kept when this
# directory's .env already has one: the identity on the chain is that name.
# A card this miner was installed with is never lost in silence: the .env of the earlier run says on, and a host that
# lists no card now (a driver waiting for a reboot, a tool out of reach) would have the engine recreated on the CPU,
# where the miner serves no model. That is a refusal, as when Docker loses the card; --no-gpu alone removes the card.
PREV_GPU=""
[ ! -f "$ENVF" ] || PREV_GPU="$(sed -n 's/^DENDRA_GPU=//p' "$ENVF" | head -1 | tr -d '[:space:]')"
if [ "$PREV_GPU" = on ] && [ "$GPU_STATE" = none ] && [ "$NO_GPU" != 1 ]; then
  refuse "this miner was installed with its NVIDIA card given to the engine (DENDRA_GPU=on in $ENVF), and this host lists no card now (nvidia-smi: ${SMI:-not found}; also looked for in ${NVIDIA_DIRS:-no other directory}). Going on would recreate the engine on the CPU, where the miner serves no model; nothing was changed. Check by hand: nvidia-smi -L (after a driver update the host may need a reboot). To go without the card on purpose, run this again with --no-gpu"
fi
MINER_ID=""; ID_STATE=generated
if [ -f "$ENVF" ]; then
  MINER_ID="$(sed -n 's/^DENDRA_MINER_ID=//p' "$ENVF" | head -1 | tr -d '\r[:space:]')"
  if [ -n "$MINER_ID" ]; then
    [[ $MINER_ID =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]] || refuse "DENDRA_MINER_ID in $ENVF is not a key name"
    ID_STATE=kept
  fi
fi
if [ -z "$MINER_ID" ]; then
  command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is not available to derive the miner's key name"
  MINER_ID="m-$( { cat /etc/machine-id 2>/dev/null || hostname 2>/dev/null || echo machine; } | tr -d '\n' | head -c 64 | sha256sum | cut -c1-10)"
  [[ $MINER_ID =~ ^m-[0-9a-f]{10}$ ]] || fail "the derived miner key name is malformed"
fi

# The judge's settings an operator writes in this .env (the compose file passes them to the judge from it,
# docker-compose.yml, service miner): every run rewrites the file and keeps them. A value is kept only in the plain form
# a compose .env carries unquoted (letters, digits and ._-, at most 32 characters); its meaning is the judge's to read.
JUDGE_KEYS="DENDRA_JUDGE_DIVERGENCE_SLASH DENDRA_JUDGE_ABSTAIN_VOTE DENDRA_JUDGE_TIMEOUT_S"
JUDGE_KEPT=""
if [ -f "$ENVF" ]; then
  for k in $JUDGE_KEYS; do
    n="$(grep -c "^$k=" "$ENVF")"
    [ "$n" -le 1 ] || refuse "$k is given $n times in $ENVF: keep one line; nothing was written"
    [ "$n" = 1 ] || continue
    v="$(sed -n "s/^$k=//p" "$ENVF" | tr -d '\r')"
    [[ $v =~ ^[A-Za-z0-9._-]{0,32}$ ]] || refuse "$k in $ENVF is not a value this file keeps (letters, digits and ._-, at most 32 characters): nothing was written"
    JUDGE_KEPT="$JUDGE_KEPT$k=$v"$'\n'
  done
fi

if [ "$(id -u)" = 0 ]; then SUDO_NOTE="running as root"; else SUDO_NOTE="through sudo"; fi

# --- the plan ----------------------------------------------------------------------------------------------------------
say "Plan: the Go miner for network $NETWORK"
say "  chain id         $CHAIN (declaration: $DECL)"
say "  node             ${NODE:-$D_node}"
say "  relay            $D_relay"
say "  model            $MODEL"
say "  judge            $JUDGE"
if [ "$WALLET_NEW" = 1 ]; then
  say "  paid to          a new wallet, made at --yes on this terminal: its 24 words are shown once, three are asked"
  say "                   back, and only its address is kept. No word and no key of it is written on this machine."
elif [ "$OWNER_SIGNS" = 1 ]; then
  say "  owner            $OWNER (from $OWNER_FROM): bonds the stake, alone updates or deletes the miner"
  if [ -n "$WALLET" ]; then
    say "  paid to          $WALLET (the payout_address the registration writes, from $WALLET_FROM)"
  else
    say "  paid to          the owner $OWNER (no --wallet: the registration writes the owner as payout_address)"
  fi
else
  say "  paid to          $WALLET (from $WALLET_FROM): the payout_address the registration writes"
fi
if [ "$OWNER_SIGNS" = 1 ]; then
  say "  registration     signed by the owner's wallet, not by this machine: on this terminal with its 24 words"
  say "                   (dendra-miner wallet sign, the key held in memory only), or offline as the miner's log shows"
else
  say "  registration     by this machine's key, which needs no word of the wallet: the account service opens its"
  say "                   account (it holds 0 DNDR before), then the miner registers with the stake the chain requires"
fi
if [ -n "$STAKE" ]; then
  say "  stake cap        $(dndr "$STAKE") ($STAKE udndr)"
else
  say "  stake cap        auto: the stake the chain requires of the role, read at registration"
fi
if [ "$NO_AUTO_STAKE" = 1 ]; then
  say "  auto-stake       off (--no-auto-stake): the stake is raised by hand when the chain requires more"
else
  say "  auto-stake       on: while the stake is under the role's minimum, income tops it up, a fee kept aside"
fi
if [ "$NODE_MODE" = on ]; then
  say "  full node        on: state sync from $D_statesync_rpc, pruned to about two weeks, capped at 3 GB of memory;"
  say "                   the miner reads the project's node until its own has caught up"
else
  say "  full node        off: $NODE_WHY"
fi
if [ "$UPNP" = on ]; then
  say "  port 26656       opened on the router by UPnP for the node's peers (--no-upnp to keep it closed)"
else
  say "  port 26656       no UPnP request: $UPNP_WHY"
fi
[ -z "$EXT" ] || say "  external address $EXT (DENDRA_EXTERNAL_ADDRESS), announced by the node"
case "$GPU_STATE" in
  seen) say "  NVIDIA card      $GPU_N seen ($GPU_NAME): given to the engine by $GPU_COMPOSE, once --yes has tested"
        say "                   that Docker hands it to a container (docker run --gpus all, in the engine's image);"
        say "                   a card Docker cannot hand over is a refusal that names the fix (--no-gpu goes without it)" ;;
  off)  say "  NVIDIA card      $GPU_N seen ($GPU_NAME), not given to the engine: --no-gpu. The engine runs on the CPU and the"
        say "                   miner refuses a model that runs entirely there: only the judge (--judge on) works" ;;
  *)    say "  NVIDIA card      none seen (nvidia-smi absent, failing or listing no card): the engine runs on the CPU, and the"
        say "                   miner refuses a model that runs entirely there, so this machine serves no model; the judge"
        say "                   (--judge on) runs on the CPU and is not affected" ;;
esac
if [ "$GPU_STATE" != seen ] && [ "$JUDGE" = off ]; then
  say "                   with --judge off nothing would serve on this machine: --yes refuses this install"
fi
if [ "$IMAGE_FROM" = release ]; then
  say "  image            miner-go-image.txt of the release tag this clone sits on, read at --yes from the"
  say "                   release's signed files, never below the consensus epoch of ${D_config_url:-config_url (empty)}"
else
  say "  image            $IMAGE ($IMAGE_FROM)"
fi
say "  miner key name   $MINER_ID ($ID_STATE)"
say "  directory        $CHAINDIR"
say "  compose project  dendra-miner-$NETWORK, volumes dendra-$NETWORK-*"
say "Files, rewritten on every run from these options:"
say "  $CONF"
say "  $ENVF"
[ -z "$JUDGE_KEPT" ] || say "  judge settings kept from $ENVF: $(printf '%s' "$JUDGE_KEPT" | tr '\n' ' ')"
say "Keyring passphrase: $PF is created when absent (32 random bytes, 64 hex digits, mode 0400) and never rewritten:"
say "  the keys depend on it. The directory $SEC is made 0700; both belong to 65532:65532, the image's user, and"
say "  that chown needs root ($SUDO_NOTE). The passphrase is never printed."
say "Then: docker compose pull, docker compose up -d --no-build, for the project of this network. No image is built here."
[ "$IMAGE_FROM" != release ] || say "  (dendra-updater, the verifier, is compiled in a throwaway container of the pinned Go image, and removed after use.)"
if [ "$IMAGE_FROM" = release ]; then
  say "Before any file is written, --yes reads the chain's consensus epoch over https, verifies the release tag of this"
  say "  clone, fetches the signed revocations from origin into it, builds dendra-updater from it in the pinned Go image,"
  say "  and takes the image dendra-updater image-pin verifies. Any doubt is a refusal, with nothing written."
  [ -n "$D_config_url" ] || say "Note: config_url is empty in $DECL: the chain's epoch cannot be read, and --yes refuses."
fi

if [ "$YES" != 1 ]; then
  say "Nothing was written and nothing was started. Run it again with --yes to apply this plan."
  exit 0
fi

# --- apply -------------------------------------------------------------------------------------------------------------
command -v docker >/dev/null 2>&1 || refuse "docker is not installed: nothing was written"
priv(){ if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi; }
if [ "$(id -u)" != 0 ]; then
  command -v sudo >/dev/null 2>&1 || refuse "chown of the passphrase to 65532:65532 needs root and sudo is not installed: run as root; nothing was written"
fi

# put_file <path> <mode>: the content is read from the standard input; written aside and moved into place.
put_file(){
  local t
  t="$(umask 077; mktemp "$1.XXXXXX")" || return 1
  if ! cat > "$t" || ! chmod "$2" "$t" || ! mv -f "$t" "$1"; then rm -f "$t"; return 1; fi
}

# The passphrase and its directory are plain: a symbolic link would have root change the mode and the owner of
# whatever it points at.
for p in "$SEC" "$PF"; do
  if priv test -L "$p"; then refuse "$p is a symbolic link: it is left as it is; nothing was written"; fi
done
if priv test -e "$SEC" && ! priv test -d "$SEC"; then refuse "$SEC exists and is not a directory: it is left as it is; nothing was written"; fi

# A keys volume of this network with no passphrase in this directory: a new passphrase would not open those keys
# (another --dir, or a run under sudo, whose HOME is root's). Refused before anything is written.
if ! priv test -e "$PF"; then
  VOLS="$(docker volume ls -q)" || refuse "cannot list the Docker volumes, so a keyring of this network cannot be ruled out: nothing was written"
  for v in $VOLS; do
    if [ "$v" = "dendra-$NETWORK-miner-keys" ]; then
      refuse "the volume $v exists but $PF does not: a new passphrase would not open those keys. Run this with the --dir that holds its passphrase, or back the volume up and remove it; nothing was written"
    fi
  done
fi

# --- the release, verified before anything is written (G33) -------------------------------------------------------------
# verify_release -> TAG, CHAIN_EPOCH and IMAGE, or a refusal (2) or a failure (1) with nothing written. The steps are the
# ones the header of this file lists, in that order.
verify_release(){
  local t n tags why clone_epoch goimg pin rc
  # An exported GIT_DIR, GIT_WORK_TREE or GIT_CONFIG_* would have git read or verify another clone than this one.
  for t in $(compgen -e); do case "$t" in GIT_*) unset "$t" ;; esac; done
  for t in git curl ssh-keygen; do
    command -v "$t" >/dev/null 2>&1 || refuse "$t is not installed: the release cannot be verified, and not measured is not a pass; nothing was written"
  done
  [ -n "$D_config_url" ] || refuse "config_url is empty in $DECL: the consensus epoch of the chain cannot be read, and an image is never pinned below it; nothing was written"
  UPD="$(mktemp -d "${TMPDIR:-/tmp}/dendra-install.XXXXXX")" || fail "cannot create a temporary directory"
  trap 'rm -rf "$UPD"' EXIT

  # 1. The consensus epoch the chain answers, over https only (redirects included), at most 65536 bytes.
  # -q first: no ~/.curlrc of the operator changes these options.
  curl -q --proto '=https' --proto-redir '=https' --max-redirs 5 -fsSL -m 30 --max-filesize 65536 \
      -o "$UPD/network-info.txt" -- "$D_config_url" 2>"$UPD/curl.err" \
    || fail "the network-info file $D_config_url could not be read over https ($(head -1 "$UPD/curl.err")): the chain's epoch is not known; nothing was written"
  [ "$(wc -c < "$UPD/network-info.txt" | tr -dc '0-9')" -le 65536 ] || refuse "$D_config_url serves more than 65536 bytes; nothing was written"
  n="$(tr -d '\r' < "$UPD/network-info.txt" | grep -c '^CONSENSUS_EPOCH=')"
  [ "$n" = 1 ] || refuse "$D_config_url declares CONSENSUS_EPOCH $n times where once is required: the chain's epoch is not known; nothing was written"
  CHAIN_EPOCH="$(tr -d '\r' < "$UPD/network-info.txt" | sed -n 's/^CONSENSUS_EPOCH=//p')"
  [[ $CHAIN_EPOCH =~ ^[1-9][0-9]{0,8}$ ]] || refuse "the CONSENSUS_EPOCH that $D_config_url declares is not a positive whole number ('${CHAIN_EPOCH//[^A-Za-z0-9._ -]/?}'); nothing was written"

  # 2. The clone's tree: of that epoch, never an older one (and not one ahead of the chain, which applies after an upgrade).
  clone_epoch="$(head -1 "$REPO/docker/CONSENSUS_EPOCH" 2>/dev/null | tr -d '\r[:space:]')"
  [[ $clone_epoch =~ ^[1-9][0-9]{0,8}$ ]] || refuse "the first line of docker/CONSENSUS_EPOCH in this clone is not an epoch; nothing was written"
  if [ "$clone_epoch" -lt "$CHAIN_EPOCH" ]; then
    refuse "this clone is the tree of consensus epoch $clone_epoch, older than the epoch $CHAIN_EPOCH the chain answers: place it on the newest release tag of epoch $CHAIN_EPOCH, then run this again; nothing was written"
  fi
  if [ "$clone_epoch" -gt "$CHAIN_EPOCH" ]; then
    refuse "this clone is the tree of consensus epoch $clone_epoch, ahead of the epoch $CHAIN_EPOCH that $D_config_url declares: if the network has passed its upgrade to epoch $clone_epoch, its network-info file is not republished yet, so wait for it and run this again (never install an older release for it); otherwise this tree applies after the upgrade. Nothing was written"
  fi

  # 3. The release tag the clone sits on, verified with the clone's signers file (deploy/join.sh::release_tag_here).
  [ "$(git -C "$REPO" rev-parse --show-toplevel 2>/dev/null)" = "$REPO" ] || refuse "$REPO is not the root of a git clone: the release cannot be verified; nothing was written"
  tags="$(git -C "$REPO" tag --points-at HEAD --list 'v*' 2>/dev/null | grep -E '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$')"
  n="$(printf '%s' "$tags" | grep -c .)"
  [ "$n" = 1 ] || refuse "this clone sits on $n release tags vX.Y.Z where exactly one is required: check out a release tag (git checkout --detach refs/tags/vX.Y.Z); nothing was written"
  TAG="$tags"
  [ -f "$REPO/docker/RELEASE_SIGNERS" ] && [ -r "$REPO/docker/RELEASE_SIGNERS" ] || refuse "docker/RELEASE_SIGNERS is not readable in this clone: the release tag $TAG cannot be verified; nothing was written"
  # The ref's name is the one the signed object names (a ref v1.2.9 on the object of v1.2.3 would dodge a revocation
  # of v1.2.3), and its signature is an SSH one (deploy/join.sh::verify_tag_signature): no gpg or x509 program runs.
  t="$(git -C "$REPO" cat-file tag "refs/tags/$TAG" 2>/dev/null | sed -n '/^$/q;s/^tag //p' | head -1)"
  [ "$t" = "$TAG" ] || refuse "the ref refs/tags/$TAG points at a tag object that names '${t:-nothing}': it is not the signed release $TAG; nothing was written"
  # The dashes of a block line are composed here, so that no key-block marker is written in this file (as join.sh).
  local d='-----'
  t="$(git -C "$REPO" cat-file tag "refs/tags/$TAG" 2>/dev/null | grep "^${d}BEGIN " | tail -1)"
  [ "$t" = "${d}BEGIN SSH SIGNATURE${d}" ] || refuse "the release tag $TAG carries ${t:-no signature block}: the project signs its releases with an SSH key of docker/RELEASE_SIGNERS, and nothing else is verified; nothing was written"
  why="$(git -C "$REPO" -c gpg.program=/bin/false -c gpg.x509.program=/bin/false -c gpg.ssh.allowedSignersFile="$REPO/docker/RELEASE_SIGNERS" verify-tag "refs/tags/$TAG" 2>&1)" \
    || refuse "the release tag $TAG does not verify with docker/RELEASE_SIGNERS of this clone ($(printf '%s' "$why" | head -1)); nothing was written"
  # The signers file vouches for itself on a first install (the HTTPS clone is trusted for it, as for the genesis pin):
  # its fingerprints are printed to be compared with the project's published keys, and its SHA-256 is recorded in the
  # .env of this chain id, so that a later run over another signers file is refused unless --accept-new-signers.
  SIGNERS_SHA="$(sha256sum "$REPO/docker/RELEASE_SIGNERS" | cut -d' ' -f1)"
  [[ $SIGNERS_SHA =~ ^[0-9a-f]{64}$ ]] || fail "the SHA-256 of docker/RELEASE_SIGNERS cannot be read"
  t=""
  [ ! -f "$ENVF" ] || t="$(sed -n 's/^DENDRA_RELEASE_SIGNERS_SHA256=//p' "$ENVF" | head -1 | tr -d '\r[:space:]')"
  if [ -n "$t" ] && [ "$t" != "$SIGNERS_SHA" ] && [ "$ACCEPT_NEW_SIGNERS" != 1 ]; then
    refuse "docker/RELEASE_SIGNERS of this clone (sha256 $SIGNERS_SHA) is not the one recorded at the first install of $CHAIN (sha256 $t): a release signed by another key is not taken silently. Compare its keys (ssh-keygen -lf docker/RELEASE_SIGNERS) with the project's published keys, then run this again with --accept-new-signers; nothing was written"
  fi
  say "[ok] release tag $TAG signed by a key of docker/RELEASE_SIGNERS (sha256 $SIGNERS_SHA); its keys, to compare with the project's published ones:"
  # ssh-keygen -lf does not read the allowed_signers form: each key is read alone (deploy/join.sh::signers_fingerprints).
  while IFS= read -r t || [ -n "$t" ]; do
    case "$t" in ''|'#'*) continue ;; esac
    t="$(printf '%s\n' "$t" | grep -oE '(ssh|sk|ecdsa)-[A-Za-z0-9@.-]+ [A-Za-z0-9+/=]+' | head -1)"
    [ -n "$t" ] || continue
    printf '%s\n' "$t" > "$UPD/key.pub" && ssh-keygen -lf "$UPD/key.pub" 2>/dev/null | sed 's/^/       /'
  done < "$REPO/docker/RELEASE_SIGNERS"

  # 4. The signed revocations, fetched from origin into this clone; dendra-updater reads them (step 6). Never forced:
  #    a revocation already here is never replaced by another object under its name (that is a refusal to read).
  git -C "$REPO" fetch --no-tags origin 'refs/tags/revoke-*:refs/tags/revoke-*' >/dev/null 2>"$UPD/fetch.err" \
    || fail "the signed revocations could not be fetched from origin into this clone ($(grep -vE '^[[:space:]]*$' "$UPD/fetch.err" | tail -2 | tr '\n' ' ')): a revoked release cannot be ruled out; a revoke-<n> that origin now names differently is left as it is and needs a look; nothing was written"

  # 5. dendra-updater, built from this clone in the Go image docker/Dockerfile.miner-go pins: the verifier is the
  #    installed kit's own code, never a binary of the release being verified.
  goimg="$(sed -n 's/^FROM \(golang:[^ ]*@sha256:[0-9a-f]\{64\}\) AS build$/\1/p' "$REPO/docker/Dockerfile.miner-go" 2>/dev/null | head -1)"
  [ -n "$goimg" ] || refuse "docker/Dockerfile.miner-go names no Go image pinned by digest for its build stage (golang:<version>@sha256:<64 hex>): dendra-updater cannot be built; nothing was written"
  say "[..] building dendra-updater from this clone in $goimg (the first run downloads that image and the Go modules)"
  docker run --rm -u "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOMODCACHE=/tmp/go-mod \
      -e GOTOOLCHAIN=local -e CGO_ENABLED=0 -e GOFLAGS=-mod=readonly \
      -v "$REPO/chain:/src:ro" -v "$UPD:/out" -w /src "$goimg" \
      go build -trimpath -buildvcs=false -o /out/dendra-updater ./cmd/dendra-updater > "$UPD/build.log" 2>&1 \
    || fail "dendra-updater could not be built from this clone (last lines: $(tail -3 "$UPD/build.log" | tr '\n' ' ')); nothing was written"
  [ -x "$UPD/dendra-updater" ] || fail "the build left no dendra-updater; nothing was written"

  # 6. The image the release signs (chain/cmd/dendra-updater/imagepin.go): 0 pinned, 2 refused, 3 not measured.
  pin="$("$UPD/dendra-updater" image-pin --tag "$TAG" --file miner-go-image.txt --kit "$REPO" --min-epoch "$CHAIN_EPOCH" 2>"$UPD/pin.err")"; rc=$?
  why="$(head -1 "$UPD/pin.err" | tr -d '\r')"
  case "$rc" in
    0) ;;
    2) refuse "the image of release $TAG is refused: ${why:-no reason given}; nothing was written" ;;
    *) fail "the image of release $TAG could not be verified: ${why:-exit $rc}; nothing was written" ;;
  esac
  IMAGE="$pin"
  image_form "$IMAGE" "miner-go-image.txt of release $TAG"
  say "[ok] release $TAG verified at consensus epoch $CHAIN_EPOCH: image $IMAGE"
}
TAG=""; CHAIN_EPOCH=""; UPD=""; SIGNERS_SHA=""
[ "$IMAGE_FROM" != release ] || verify_release

# --- the card, tested before anything is written -----------------------------------------------------------------------
# A card the host lists is given to the engine only when Docker can hand it to a container, tested the way compose asks
# for it (the reservation of docker-compose.gpu.yml is driver nvidia, count all, capability gpu: docker run --gpus all),
# in the engine's own pinned image (x-ollama-image of docker-compose.yml): --entrypoint is required, for the image's
# entrypoint is ollama. A card that is seen and not handed over is a refusal, not a warning: a miner without its card
# serves no model (selftest/guard.go), and an update that started it without one would put a working engine back on the
# CPU. --no-gpu is the stated way to go without.
case "$GPU_STATE" in
  seen)
    [ -r "$GPU_COMPOSE" ] || refuse "this host has an NVIDIA card, and $GPU_COMPOSE, which gives it to the engine, is not in this clone: use a clone of a release that ships it (or pass --no-gpu, for a machine that only judges); nothing was written"
    OLLAMA_IMAGE="$(sed -n 's/^x-ollama-image: &ollama-image "\(.*\)"$/\1/p' "$KITDIR/docker-compose.yml" | head -1)"
    [[ $OLLAMA_IMAGE =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] \
      || refuse "the engine's image that docker-compose.yml pins (its x-ollama-image line) cannot be read, so whether Docker hands the card to a container was not measured; nothing was written"
    say "[..] testing that Docker hands the card to a container, in the engine's image (the first run pulls that image)"
    # As the engine runs it (docker-compose.yml, service ollama: user 65532, no capability, no new privilege), for a host
    # whose device nodes only root can open would pass a test run as root and fail the engine.
    if gout="$(docker run --rm --gpus all -u 65532:65532 --cap-drop ALL --security-opt no-new-privileges:true --entrypoint nvidia-smi "$OLLAMA_IMAGE" -L 2>&1)"; then
      GPU_ON=1; GPU_STATE=on
      say "[ok] Docker hands the card to a container: it goes to the engine ($GPU_N seen, $GPU_NAME)"
    else
      refuse "this host has an NVIDIA card ($GPU_N seen: $GPU_NAME) and Docker cannot hand it to a container (docker said: $(printf '%s' "$gout" | grep -v '^[[:space:]]*$' | tail -2 | tr '\n' ' ' | cut -c1-300)). A miner without its card serves no model. Install the NVIDIA container toolkit and register it with Docker (sudo nvidia-ctk runtime configure --runtime=docker, then restart Docker), check it by hand with: docker run --rm --gpus all -u 65532:65532 --cap-drop ALL --security-opt no-new-privileges:true --entrypoint nvidia-smi $OLLAMA_IMAGE -L, and run this again. Or pass --no-gpu to install a machine that only judges. Nothing was written"
    fi ;;
  off) say "[i] --no-gpu: the engine gets no card ($GPU_N seen, $GPU_NAME)" ;;
  *)   say "[!] no NVIDIA card seen (nvidia-smi absent, failing or listing no card): the engine runs on the CPU, where the miner's serve guard refuses a model, so this machine serves no model. The judge (--judge on) runs on the CPU and is not affected." ;;
esac
# Without a card, and with the judge off, nothing on this machine would serve: refused, as a card Docker cannot hand over.
if [ "$GPU_ON" != 1 ] && [ "$JUDGE" = off ]; then
  refuse "the engine gets no NVIDIA card ($([ "$GPU_STATE" = off ] && echo "--no-gpu" || echo "none seen: nvidia-smi absent, failing or listing no card")) and --judge is off: the engine would run on the CPU, where the miner refuses its model (selftest/guard.go), and the judge would not run, so this machine would serve nothing. Nothing was written. Fix the card (the driver, the NVIDIA container toolkit), or pass --judge on to judge on the CPU"
fi

# --- a new wallet, before anything is written (decision 3) ---------------------------------------------------------------
# wallet_create <dir>: the image makes the wallet on this terminal and writes its address, public, to <dir>/address.
# The words go from the container to this terminal and back, nowhere else: -it gives the container this terminal (the
# kit refuses anything else, wallet/terminal.go::OpenTerminal), --log-driver none keeps the output out of Docker's logs,
# --network none and --read-only leave it nothing to send or write but the address file. TestInstallerWalletNewIsTheTerminalOnly
# runs this line as it ships.
wallet_create(){
  docker run --rm -it --log-driver none --network none --ulimit memlock=-1:-1 --read-only --cap-drop ALL --security-opt no-new-privileges -u "$(id -u):$(id -g)" -e DENDRA_RENTED_HOST -v "$1:/out" "$IMAGE" wallet create --address-out /out/address
}
if [ "$WALLET_NEW" = 1 ]; then
  NEWW="$(umask 077; mktemp -d "${TMPDIR:-/tmp}/dendra-wallet.XXXXXX")" || fail "cannot create a temporary directory; nothing was written"
  wallet_create "$NEWW" || { rm -rf "$NEWW"; refuse "no wallet was created, so nothing was written: run this again, or pass an existing wallet with --wallet dendra1..."; }
  WALLET="$(head -c 200 "$NEWW/address" 2>/dev/null | head -1 | tr -d '\r[:space:]')"
  rm -rf "$NEWW"
  [[ $WALLET =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] && payout_check "$WALLET" >/dev/null \
    || fail "the new wallet's address could not be read back; nothing was written (the words shown belong to a wallet this miner does not name)"
  WALLET_FROM="--wallet new"
  [ "$OWNER_SIGNS" != 1 ] || OWNER="$WALLET"
  say "[ok] new wallet $WALLET: it is paid this miner's income. Nothing of it was written but its address."
fi

( umask 022; mkdir -p "$CHAINDIR" ) || fail "cannot create $CHAINDIR"

# The passphrase first: nothing is started without it.
if priv test -e "$PF"; then
  if ! priv test -f "$PF" || ! priv test -s "$PF"; then
    refuse "$PF exists and is not a non-empty file: it is left as it is"
  fi
  PASS_STATE=kept
else
  tmp="$(umask 077; mktemp "$CHAINDIR/.keyring-passphrase.XXXXXX")" || fail "cannot write in $CHAINDIR"
  ( umask 077; head -c 32 /dev/urandom | od -An -vtx1 | tr -dc '0-9a-f' > "$tmp" ) || { rm -f "$tmp"; fail "cannot generate the passphrase"; }
  if [ "$(wc -c < "$tmp" | tr -dc '0-9')" != 64 ]; then rm -f "$tmp"; fail "the generated passphrase is not 64 hex digits"; fi
  chmod 0400 "$tmp" || { rm -f "$tmp"; fail "cannot set the mode of the passphrase"; }
  if ! priv mkdir -p "$SEC"; then rm -f "$tmp"; fail "cannot create $SEC"; fi
  if ! priv ln "$tmp" "$PF"; then
    rm -f "$tmp"
    priv test -s "$PF" || fail "cannot place the passphrase in $SEC"
    PASS_STATE=kept
  else
    rm -f "$tmp"
    PASS_STATE=created
  fi
fi
# Every run puts the modes and the owner back, so that a partial earlier run is repaired.
priv chmod 0700 "$SEC" || fail "cannot set the mode of $SEC"
priv chmod 0400 "$PF" || fail "cannot set the mode of $PF"
priv chown -h 65532:65532 "$SEC" "$PF" || fail "cannot give $SEC and $PF to 65532:65532 (the image's user)"
say "[ok] keyring passphrase $PASS_STATE: $PF (0400, 65532:65532)"

# The forward the node's upnp service poses on the router is kept in this directory (upnp_cli.go::upnpCLI, --trace),
# so that deploy/mainnet-miner/upnp.sh remove takes that forward off, and no other, at the uninstallation. The image's
# user writes it; the kit's user sees whether it is there.
UPNPDIR="$CHAINDIR/upnp"
priv mkdir -p "$UPNPDIR" || fail "cannot create $UPNPDIR"
priv chmod 0755 "$UPNPDIR" || fail "cannot set the mode of $UPNPDIR"
priv chown -h 65532:65532 "$UPNPDIR" || fail "cannot give $UPNPDIR to 65532:65532 (the image's user)"

{
  printf '# Written by deploy/mainnet-miner/install.sh for network %s (chain id %s); rewritten on every run.\n' "$NETWORK" "$CHAIN"
  printf 'network=%s\n' "$NETWORK"
  printf 'models=%s\n' "$MODEL"
  printf 'judge=%s\n' "$JUDGE"
  [ -z "$NODE" ] || printf 'node=%s\n' "$NODE"
  [ -z "$OWNER" ] || printf 'owner=%s\n' "$OWNER"
  [ -z "$WALLET" ] || printf 'wallet=%s\n' "$WALLET"
  [ -z "$STAKE" ] || printf 'stake_max=%s\n' "$STAKE"
  [ "$NO_AUTO_STAKE" != 1 ] || printf 'auto_stake=off\n'
  # The node of this machine, in the miner's network namespace (network_mode: service:node), on its loopback.
  [ "$NODE_MODE" != on ] || printf 'local_node=tcp://127.0.0.1:26657\n'
} | put_file "$CONF" 0644 || fail "cannot write $CONF"

# The options of this run, for kit_update.sh to run it again as it was asked: each a plain token, one space between,
# never --yes nor --accept-new-signers (a later run asks again), a new wallet recorded as its address, and --no-node
# only when it was asked (a node left off for the memory or the declaration is decided again on each run).
IARGS=(--network "$NETWORK" --model "$MODEL" --judge "$JUDGE")
if [ "$OWNER_SIGNS" = 1 ]; then
  IARGS+=(--owner-signs --owner "$OWNER")
  [ -z "$WALLET" ] || [ "$WALLET" = "$OWNER" ] || IARGS+=(--wallet "$WALLET")
else
  IARGS+=(--wallet "$WALLET")
fi
[ -z "$NODE" ] || IARGS+=(--node "$NODE")
[ -z "$STAKE" ] || IARGS+=(--stake-max "$STAKE")
[ "$NO_AUTO_STAKE" != 1 ] || IARGS+=(--no-auto-stake)
[ "$NO_NODE" != 1 ] || IARGS+=(--no-node)
[ "$NO_UPNP" != 1 ] || IARGS+=(--no-upnp)
[ "$NO_GPU" != 1 ] || IARGS+=(--no-gpu)
[ "$IMAGE_FROM" = release ] || IARGS+=(--image "$IMAGE")
IARGS+=(--dir "$DIR")
for t in "${IARGS[@]}"; do
  [[ $t =~ ^[A-Za-z0-9._:/@=+-]+$ ]] || fail "the option value '${t//[^A-Za-z0-9._:\/@=+-]/?}' is not a plain token: the options of this run cannot be recorded for an update"
done

{
  printf '# Written by deploy/mainnet-miner/install.sh for network %s (chain id %s); rewritten on every run.\n' "$NETWORK" "$CHAIN"
  if [ -n "$TAG" ]; then printf '# Image of release %s, verified at consensus epoch %s.\n' "$TAG" "$CHAIN_EPOCH"; fi
  [ -z "$SIGNERS_SHA" ] || printf 'DENDRA_RELEASE_SIGNERS_SHA256=%s\n' "$SIGNERS_SHA"
  printf 'DENDRA_NETWORK=%s\n' "$NETWORK"
  printf 'DENDRA_MINER_ID=%s\n' "$MINER_ID"
  printf 'DENDRA_MINER_GO_IMAGE=%s\n' "$IMAGE"
  printf 'DENDRA_MODEL_ID=%s\n' "$MODEL"
  printf 'DENDRA_MINER_CONF=%s\n' "$CONF"
  printf 'DENDRA_SECRETS_DIR=%s\n' "$SEC"
  [ "$JUDGE" != on ] || printf 'COMPOSE_PROFILES=judge\n'
  [ -z "$RENTED" ] || printf 'DENDRA_RENTED_HOST=1\n'
  printf 'DENDRA_NODE_MODE=%s\n' "$NODE_MODE"
  printf 'DENDRA_UPNP=%s\n' "$UPNP"
  printf 'DENDRA_UPNP_DIR=%s\n' "$UPNPDIR"
  # What this run decided about the card (on: docker-compose.gpu.yml is in every compose call; off: --no-gpu; none: no card
  # seen). A reading, never an input: every run decides it again.
  printf 'DENDRA_GPU=%s\n' "$GPU_STATE"
  [ -z "$WPF" ] || printf 'DENDRA_WINDOWS_PORT_FORWARD=%s\n' "$WPF"
  [ -z "$EXT" ] || printf 'DENDRA_EXTERNAL_ADDRESS=%s\n' "$EXT"
  printf 'DENDRA_INSTALL_ARGS=%s\n' "${IARGS[*]}"
  printf '%s' "$JUDGE_KEPT"
} | put_file "$ENVF" 0600 || fail "cannot write $ENVF"
say "[ok] wrote $CONF and $ENVF"

# Compose reads the shell's environment before the --env-file: an exported DENDRA_NETWORK, DENDRA_SECRETS_DIR,
# DENDRA_MINER_GO_IMAGE, COMPOSE_PROJECT_NAME or COMPOSE_PROFILES would win over the .env written above. Every
# DENDRA_ and COMPOSE_ variable is removed for these calls (as the testnet kit does, slots.sh::slot_compose), and
# the project is named here as well.
compose(){
  local drop=() v files=(-f "$KITDIR/docker-compose.yml")
  for v in $(compgen -e); do
    case "$v" in DENDRA_*|COMPOSE_*) drop+=(-u "$v") ;; esac
  done
  # The node of this machine (service node of this project, volumes dendra-<network>-*: deploy/uninstall.sh).
  [ "$NODE_MODE" != on ] || files+=(-f "$NODE_COMPOSE")
  # The card for the engine (docker-compose.gpu.yml), when this run saw it handed to a container (gpu_check above).
  [ "$GPU_ON" != 1 ] || files+=(-f "$GPU_COMPOSE")
  env "${drop[@]}" docker compose -p "dendra-miner-$NETWORK" --project-directory "$KITDIR" "${files[@]}" --env-file "$ENVF" "$@"
}
compose pull || fail "docker compose pull failed: the files are written; run this command again once the image is reachable"
# --remove-orphans: a reinstall with the node off (--no-node, or the judge first) removes the node's container that an
# earlier install started, since its compose file is no longer given; its volumes are kept.
compose up -d --no-build --remove-orphans || fail "docker compose up failed: the files are written; read the compose output above and run this command again"

say "[ok] the miner of network $NETWORK is started: project dendra-miner-$NETWORK"
if [ "$GPU_ON" = 1 ]; then
  say "The card goes to the engine. Check it from the container: docker compose -p dendra-miner-$NETWORK exec ollama nvidia-smi -L"
fi
if [ "$OWNER_SIGNS" = 1 ]; then
  say "The miner waits for its registration, which the wallet $OWNER signs. Once the wallet holds the stake and a"
  say "  fee, sign it on this machine's terminal (the 24 words are typed, never shown; the key is held in memory only):"
  say "    docker compose -p dendra-miner-$NETWORK exec miner dendra-miner wallet sign"
  say "  or offline, with the procedure the miner's log prints (docker compose -p dendra-miner-$NETWORK logs miner)."
  say "Back up, together: the Docker volume dendra-$NETWORK-miner-keys and the file $PF."
  say "  They hold this machine's key only: the miner, its stake and its income belong to the wallet."
else
  say "The miner registers itself: the account service opens this machine's account, then the registration carries"
  if [ "$NO_AUTO_STAKE" = 1 ]; then
    say "  the stake the chain requires at that time (none in the first days), and its income goes to $WALLET."
  else
    say "  the stake the chain requires at that time (none in the first days). Its income stays on this machine's key,"
    say "  which stakes it each day, until the stake reaches the role's minimum (or --stake-max, when lower); from then"
    say "  on it goes to $WALLET. What the key holds beyond the stake still missing moves to the wallet when you run:"
    say "    docker compose -p dendra-miner-$NETWORK exec miner dendra-miner sweep"
  fi
  say "  Its progress, and the reason when it waits: docker compose -p dendra-miner-$NETWORK exec miner dendra-miner status --json"
  say "Back up, together: the Docker volume dendra-$NETWORK-miner-keys and the file $PF."
  say "  They hold this machine's key, which registered the miner and holds its stake."
fi
say "  Read the passphrase for the backup with: sudo cat $PF"
say "If this machine, its passphrase or the wallet's device is lost, the guided recovery says what to do:"
say "    docker compose -p dendra-miner-$NETWORK exec miner dendra-miner wallet recover"
say "Logs: docker compose -p dendra-miner-$NETWORK logs -f miner"
exit 0
