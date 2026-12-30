#!/usr/bin/env bash
# deploy/mainnet-miner/install.sh -- install the Go miner for one network, on this host.
#
# Run it from the clone, never piped from the network. It prints a plan first and writes or starts nothing
# without --yes. With --yes it can pull pinned images to check restored keys. Only after the checks does it
# write the miner's settings, passphrase and Compose environment under <dir>/<chain id>/ and start the project.
# Two networks share no directory, no passphrase and no volume.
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
# A fresh install applies no minimum age to a release: the delay of the automatic update (dendra-updater,
# schedule.go) protects a fleet that updates by itself, an install is one machine and a person.
#
# Exit codes: 0 done (or the plan only), 2 refused with the reason named (nothing changed), 1 failure, 75 update deferred before restart.
#
# Usage: bash deploy/mainnet-miner/install.sh --network mainnet [options] [--yes]
#   --network    the network to join; its declaration is deploy/networks/<network>.conf of this clone
#   --model      each card slot selects its own model.
#   --judge      auto, on or off. Omit it to keep a recorded choice or use auto on a new kit.
#   --no-auto-update  accepted and without effect: every installation and every update turns the daily signed update on. You
#                can remove its schedule from your machine, and the next installation or update puts it back
#   --owner      the payout wallet (dendra1...). By default this machine's key registers the miner, controls
#                the stake and can receive pay while building it. The chain sets the stake due at registration.
#                The kit checks the wallet address before writing anything.
#   --wallet     the same as --owner when --owner is not given. Without either, the environment's
#                DENDRA_PAYOUT_ADDRESS is taken (the name a rented pod sets). --wallet new makes a new wallet at --yes,
#                on this terminal only: its 24 words are shown once and three are asked back, and only its address is
#                kept (refused on a rented host, where DENDRA_RENTED_HOST or /etc/dendra/rented-host is set). One of
#                --wallet or --owner is required. Back up the machine key and its passphrase for each card.
#   --owner-signs  the owner mode: the owner's wallet, not this machine, signs the registration and bonds the stake
#                (dendra-miner wallet sign), and alone updates or deletes the miner
#   --node URL   a node address for the settings file: https://, or tcp:// and http:// to this machine only
#   --stake-max  the stake cap, in udndr, a whole number, or auto (the default): the stake the chain requires of the
#                role, never more than the role's minimum. Reinstalling keeps the existing cap unless you set this option
#   --no-auto-stake  disable automatic top-ups. If the app saved minimum or a target, choose Off there first.
#                The stake required at registration still applies.
#   --no-node    no node on this machine: the miner reads the network's node. By default a node runs beside the
#                miner (about two weeks of blocks, at most 3 GB of memory). On mainnet, if only the models fit on
#                disk, the kit checks and uses the project's public RPC.
#   --no-upnp    the node asks the router for no port (TCP 26656): it reaches its peers but receives none
#   --gpus       select mainnet cards by index (0,2) or NVIDIA UUID. A first installation gives each card that fits its own
#                miner, key and stake. On an installed machine, --gpus all is the yes that adds them. g0 keeps its miner.
#   --replace-card old,new    bind the slot of an absent NVIDIA UUID to an unused replacement UUID
#   --no-gpu     install the CPU judge without giving a card to the engine. The judge needs enough system RAM.
#   --no-web-search  turn off the web search of this machine (mainnet). The choice is kept by every update. To turn it on again:
#                bash deploy/mainnet-miner/control.sh search on
#                signature (by default the image is read from the signed files of the release the clone sits on)
#   --dir        where the per-chain-id directories go (default $HOME/dendra-miner)
#   --accept-new-signers   take a docker/RELEASE_SIGNERS other than the one recorded at the first install of this
#                chain id (a key rotation you have checked against the project's published keys)
#   --yes        write the files and start the miner
# Environment, set by deploy/install.ps1 under WSL:
#   DENDRA_WINDOWS_PORT_FORWARD  nat or mirrored. Windows forwards TCP 26656 to WSL and handles UPnP.
#   DENDRA_WSL_HOST_MOUNT        Windows drive backing the WSL disk (defaults to /mnt/c)
#   DENDRA_EXTERNAL_ADDRESS      host:port the node announces to its peers
set -u
export LC_ALL=C

KITDIR="$(cd "${BASH_SOURCE[0]%/*}" 2>/dev/null && pwd -P)" || { printf 'install failed: cannot resolve the directory of this script. Restore the release folder, then run bash deploy/mainnet-miner/install.sh --help to check it.\n' >&2; exit 1; }
REPO="${KITDIR%/deploy/mainnet-miner}"
[ "$REPO" != "$KITDIR" ] || { printf 'install refused: this script must run from deploy/mainnet-miner/ of the clone (%s). Restore the release layout, then run bash deploy/mainnet-miner/install.sh --help to check it.\n' "$KITDIR" >&2; exit 2; }

say(){ printf '%s\n' "$*"; }
install_help(){
  local check clone="" distro="${WSL_DISTRO:-${WSL_DISTRO_NAME:-}}" # an option is refused before the distribution is looked for
  [[ $distro =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] && distro="wsl.exe -d $distro --exec " || distro=''
  [[ ${REPO:-} =~ ^/[A-Za-z0-9._/-]+$ ]] && clone="-C $REPO "
  case "${1,,}" in
    *"no identity resolved yet"*)
      check="The key in this volume can have another name than the one asked for. Use --dir with the matching DENDRA_MINER_ID."
      check+=" While the miner runs, \`${distro}docker exec dendra-miner-mainnet-miner-1 dendra-miner keys list\` shows the name."
      ;;
    *"another run"*|*" lock"*|*locked*|*draining*) check="Another update or job may still be running. Wait for it to finish. Run \`${distro}docker ps\` and check the miner before retrying." ;;
    *passphrase*|*"key volume"*|*signing*volume*|*keyring*|*signing*key*)
      check="A different installation folder or a missing volume can separate keys from their passphrase. Run \`${distro}docker volume ls\` and restore the matching backup. Keep the original keys." ;;
    # What an earlier run saved comes before the options: nothing typed now can repair it.
    *"installed wallet"*|*"installed owner"*|*"installed payout"*|*"cannot read the stake cap"*|*"cannot read the auto-stake"*)
      check="An interrupted installation or a different folder can leave settings missing. Check --dir and restore the matching settings from backup." ;;
    *"pass --dir"*) check="Pass an installation folder with --dir, using only letters, digits and ._/- in its path." ;;
    *wallet*|*owner*|*stake*) check="Check the wallet and stake options for a typo or a second value. Use only a public address for an existing wallet." ;;
    *"card"*|*gpu*|*nvidia*) check="The driver may be unavailable or the wrong card selected. Run \`${distro}nvidia-smi -L\` and check that the selected card is listed." ;;
    *"disk"*|*"gib are needed"*|*"cannot create"*|*"cannot write"*|*"cannot save"*|*"cannot record"*|*"cannot open"*|*"cannot set"*)
      check="The drive may be full or read-only. Run \`${distro}df -h\` and check free space and write access in the installation folder." ;;
    *"system memory"*|*"judge memory"*|*"judge ram"*) check="Check \`${distro}free -m\` for total and available memory. Close other programs if the available amount is low." ;;
    *release*|*signer*|*signature*|*epoch*|*tag\ *|*revocation*|*clone*|*".conf"*|*verifier*)
      check="An incomplete or changed release can cause this. Run \`${distro}git ${clone}status --short\` in the clone. Verify the signed release before retrying." ;;
    *docker*|*compose*|*image*|*"cannot start"*|*"cannot stop"*|*heartbeat*)
      check="Docker may be stopped or a download interrupted. Start Docker and run \`${distro}docker ps -a\` to check the service state." ;;
    *"installed"*|*"saved"*|*"recorded"*|*slot*|*binding*|*pending*)
      check="An interrupted installation or a different folder can leave settings missing. Check --dir and restore the matching settings from backup." ;;
    *) check="Check for missing, repeated or incompatible options." ;;
  esac
  printf '%s\nRun `%sbash %q --help` for the accepted options. Retry without --yes and check the plan.\n' "$check" "$distro" "${KITDIR:-deploy/mainnet-miner}/install.sh" >&2
}
refuse(){ printf 'install refused: %s\n' "$*" >&2; install_help "$*"; exit 2; }
fail(){ printf 'install failed: %s\n' "$*" >&2; install_help "$*"; exit 1; }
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
GPUS=""; NETWORK=""; MODEL=""; JUDGE=""; OWNER=""; WALLET=""; NODE=""; STAKE=""; IMAGE=""; DIR=""; YES=0; ACCEPT_NEW_SIGNERS=0
OWNER_SIGNS=0; NO_AUTO_STAKE=0; NO_NODE=0; NO_UPNP=0; NO_GPU=0; NO_WEB_SEARCH=0; AUTO_UPDATE=1; NO_AUTO_UPDATE=0

# take <variable> <option> <value> -> sets the variable; an option given twice or empty is a refusal.
take(){
  [ -n "$3" ] || refuse "$2 needs a value"
  [ -z "${!1}" ] || refuse "$2 is given twice"
  printf -v "$1" '%s' "$3"
}

install_args=("$@")
REPLACE_CARD=""
while [ $# -gt 0 ]; do
  case "$1" in
    --yes) YES=1; shift ;;
    --accept-new-signers) ACCEPT_NEW_SIGNERS=1; shift ;;
    --owner-signs) OWNER_SIGNS=1; shift ;;
    --no-auto-stake) NO_AUTO_STAKE=1; shift ;;
    --no-auto-update) NO_AUTO_UPDATE=1; shift ;;
    --no-node) NO_NODE=1; shift ;;
    --no-upnp) NO_UPNP=1; shift ;;
    --no-gpu) NO_GPU=1; shift ;;
    --no-web-search) NO_WEB_SEARCH=1; shift ;;
    -h|--help) usage; exit 0 ;;
    --network|--replace-card|--gpus|--model|--judge|--owner|--wallet|--node|--stake-max|--image|--dir)
      [ $# -ge 2 ] || refuse "$1 needs a value"
      case "$1" in
        --network)   take NETWORK "$1" "$2" ;;
        --replace-card) take REPLACE_CARD "$1" "$2" ;;
        --gpus)      take GPUS "$1" "$2" ;;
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
    -*) refuse "unknown option $(printf '%s' "${1%%=*}" | tr -cd 'A-Za-z0-9-' | cut -c1-40) (see --help). Nothing after an equals sign is printed." ;;
    # A word that is no option is never printed: it may be the second word of a recovery phrase given to --wallet
    # without quotes.
    *) refuse "an argument that is no option was given (its value is not printed: if a phrase was typed after --wallet, treat it as exposed and move what it holds; see --help)" ;;
  esac
done

# --- the values: the same expressions the miner applies (chain/cmd/dendra-miner/internal/config/config.go) -----
[ -n "$NETWORK" ] || refuse "--network is required: specify mainnet"
case "$NETWORK" in mainnet) ;; *) refuse "--network value (${#NETWORK} characters) is not mainnet" ;; esac

# Older Git reports a missing signature even for a valid SSH-signed tag.
git_version="$(git --version 2>/dev/null)" || git_version=""
git_version="${git_version#git version }"
if [[ ! $git_version =~ ^([0-9]+)\.([0-9]+)(\.|$) ]]; then
  printf 'The installer needs Git 2.34 or later and could not read the installed version.\n' >&2
  exit 2
fi
if (( BASH_REMATCH[1] < 2 || (BASH_REMATCH[1] == 2 && BASH_REMATCH[2] < 34) )); then
  printf 'Found Git %s, but verifying signed releases requires Git 2.34 or later.\n' "$git_version" >&2
  exit 2
fi

if [ -n "$MODEL" ]; then
  [ "$MODEL" != auto ] || refuse "--model auto is refused: omit the option on mainnet"
  [[ $MODEL =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ ]] || refuse "--model is not a model id (one id, letters, digits and ._:/-)"
fi
case "$JUDGE" in
  auto|on|off|'') ;;
  no) JUDGE=off ;;
  *) refuse "--judge value (${#JUDGE} characters) is not auto, on or off" ;;
esac
JUDGE_REQUEST="$JUDGE"
# shellcheck source=deploy/mainnet-miner/hardware-policy.sh
source "$KITDIR/hardware-policy.sh" || fail "cannot read the kit's hardware policy"
# shellcheck source=deploy/mainnet-miner/update-schedule.sh
source "$KITDIR/update-schedule.sh" || fail "cannot read the kit's update schedule helper"
# shellcheck source=deploy/mainnet-miner/keep-running.sh
source "$KITDIR/keep-running.sh" || fail "cannot read the kit's restart helper"
# shellcheck disable=SC2034  # read by keep-running.sh::docker
[ -n "${DENDRA_KIT_UPDATE_CRON:-}" ] || DOCKER_DOWNLOAD_LIMIT=0   # a person watches this run and can stop it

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
read_wallet_options(){
  # The owner's wallet is paid: an address of this chain whose checksum holds (an owner one character off is income
  # sent to an account nobody holds). With --owner-signs it signs the registration as well: the 20 bytes of a key, not
  # a derived account (chain/cmd/dendra-miner/internal/config/payout.go::OwnerAddressWhy).
  if [ -n "$OWNER" ]; then
    [[ $OWNER =~ ^dendra1[02-9ac-hj-np-z]{38,90}$ ]] || refuse "--owner is not a dendra1 address"
    why="$(payout_check "$OWNER")" || refuse "--owner is refused: $why"
    if [ "$OWNER_SIGNS" = 1 ]; then
      [[ $OWNER =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] || refuse "--owner is the address of a derived account, which holds no key and cannot sign the registration (--owner-signs): pass the wallet that owns the miner"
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
  WALLET_FROM="--wallet"
  keep_installed_wallet_settings
  # --wallet new: a new wallet, made at --yes by the image on this terminal (wallet_create below).
  WALLET_NEW=0
  if [ "$WALLET" = new ]; then
    WALLET=""; WALLET_NEW=1
    [ -z "$OWNER" ] || refuse "--wallet new creates a new wallet: --owner is not given with it (pass --owner and --wallet dendra1..., or --wallet new alone)"
    [ -z "$RENTED" ] || refuse "--wallet new is refused on a rented host ($RENTED): no wallet is made or typed on a machine that is not yours. Create the wallet on your own computer (the site's wallet, https://wallet.dendranetwork.com/) and pass its address with --wallet dendra1..."
    { [ -t 0 ] && [ -t 1 ]; } || refuse "--wallet new needs an interactive terminal: the 24 words are shown on this terminal only, never through a pipe, a file or a log. Run it from a terminal, or pass an existing wallet with --wallet dendra1..."
  fi
  # DENDRA_PAYOUT_ADDRESS is the wallet a rented pod sets. A value with spaces may be a recovery phrase.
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
    shown="the value (not printed)"
    [[ $WALLET =~ ^dendra1[02-9ac-hj-np-z]{1,100}$ ]] && shown="$WALLET"
    why="$(payout_check "$WALLET")" || refuse "$WALLET_FROM $shown is refused: $why"
  fi
  # The payout wallet controls the stake only if it signs the registration.
  if [ -z "$OWNER" ] && [ -z "$WALLET" ] && [ "$WALLET_NEW" = 0 ]; then
    refuse "a wallet is required (one miner, one wallet): pass --wallet dendra1... (your wallet's address, from the site's wallet, https://wallet.dendranetwork.com/, or another computer), --owner dendra1..., or --wallet new to make one on this terminal"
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
      refuse "--owner and $WALLET_FROM name two wallets: the owner's wallet is the one paid, so pass one of them (or --owner-signs, for the owner to sign the registration and $WALLET_FROM to be paid)"
    fi
    if [ -z "$WALLET" ] && [ -n "$OWNER" ]; then WALLET="$OWNER"; WALLET_FROM="--owner"; fi
    OWNER=""
  fi
}
if [ -n "$NODE" ]; then
  [[ $NODE =~ ^(tcp|http|https)://[^/@?#[:space:]]+([/?#][^[:space:]]*)?$ ]] || refuse "--node is not a tcp, http or https node address"
  transport_ok "$NODE" || refuse "--node $CLEAR"
fi
validate_stake(){
  case "$STAKE" in ""|auto) return 0 ;; esac
  [[ $STAKE =~ ^(0|[1-9][0-9]*)$ ]] || refuse "--stake-max is not a whole number of udndr, nor auto"
  [ "${#STAKE}" -le 20 ] || refuse "--stake-max does not fit in 64 bits"
  # Same length, so the string comparison is the numeric one (2^64 - 1 is the largest the miner parses).
  # shellcheck disable=SC2071
  if [ "${#STAKE}" -eq 20 ] && [[ $STAKE > 18446744073709551615 ]]; then refuse "--stake-max does not fit in 64 bits"; fi
}
validate_stake

if [ -z "$DIR" ]; then
  [ -n "${HOME:-}" ] || refuse "HOME is not set: pass --dir"
  DIR="$HOME/dendra-miner"
fi
case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac
DIR="$(realpath -m -- "$DIR")" || refuse "the installation directory could not be resolved"
[[ $DIR =~ ^/[A-Za-z0-9._/-]+$ ]] || refuse "the directory $DIR has characters the compose file cannot carry: use letters, digits and ._/- (pass --dir)"

# --- the network's declaration, read as the miner reads it (config::LoadNetwork) ------------------------------------
trim(){ local s="$1"; s="${s#"${s%%[![:space:]]*}"}"; s="${s%"${s##*[![:space:]]}"}"; printf '%s' "$s"; }

DECL="$REPO/deploy/networks/$NETWORK.conf"
D_chain_id=""; D_node=""; D_relay=""; D_capacity_url=""; D_config_url=""; D_hw_report_url=""; D_min_gas_price=""
D_statesync_rpc=""; D_account_url=""; D_genesis_url=""; D_genesis_sha256=""; D_seeds=""; D_persistent_peers=""; D_p2p_witnesses=""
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
    genesis_url|genesis_sha256|seeds|persistent_peers|p2p_witnesses) ;;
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
# The commands this file advises, written the way they run on this machine. The miner writes its own in the same form
# (chain/cmd/dendra-miner/internal/hostcmd). On Windows the reader is in PowerShell or in the WSL shell, and
# wsl.exe is found from both. An update started by cron has no WSL_DISTRO_NAME: wslpath names the distribution.
wsl_distro(){
  local name="${WSL_DISTRO_NAME:-}" root
  grep -Eiq 'microsoft|wsl' "${DENDRA_PROC_VERSION:-/proc/version}" 2>/dev/null || return 0
  if [ -z "$name" ]; then
    root="$(timeout 5 wslpath -m / 2>/dev/null)" || return 0
    root="${root%/}"; name="${root##*/}"
  fi
  [[ $name =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] || return 0
  printf '%s' "$name"
}
WSL_DISTRO="$(wsl_distro)"
host_line(){ printf '%s%s' "${WSL_DISTRO:+wsl.exe -d $WSL_DISTRO --exec }" "$*"; }
miner_line(){
  local tty=''
  [ "$1" != wallet ] || tty='-it '   # the words are only read on a terminal
  host_line "docker exec $tty$PROJECT-miner-1 dendra-miner $*"
}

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
for peer_list in "$D_seeds" "$D_persistent_peers"; do
  [ -n "$peer_list" ] || continue
  BAD_SEEDS="seeds in $DECL is not a list of distinct <node id>@<host>:<port> peers, sixteen at most"
  [[ $peer_list != *, ]] || refuse "$BAD_SEEDS"
  IFS=',' read -r -a seed_peers <<< "$peer_list"
  [ "${#seed_peers[@]}" -le 16 ] || refuse "$BAD_SEEDS"
  seen=" "
  for u in "${seed_peers[@]}"; do
    u="$(trim "$u")"
    [[ $u =~ ^[0-9a-f]{40}@([A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?|\[[a-fA-F0-9:]+\]):([0-9]{1,5})$ ]] || refuse "$BAD_SEEDS"
    [ $((10#${BASH_REMATCH[3]})) -ge 1024 ] && [ $((10#${BASH_REMATCH[3]})) -le 65535 ] || refuse "$BAD_SEEDS"
    if [[ $u == *@\[* ]]; then
      ipv6="${u#*@\[}"; ipv6="${ipv6%%\]*}"
      python3 -Ic 'import ipaddress,sys; ipaddress.IPv6Address(sys.argv[1])' "$ipv6" 2>/dev/null || refuse "$BAD_SEEDS"
    fi
    case "$seen" in *" ${u%%@*} "*) refuse "$BAD_SEEDS" ;; esac
    seen="$seen${u%%@*} "
  done
done

if [ -n "$D_p2p_witnesses" ]; then
  [[ $D_p2p_witnesses != *, ]] || refuse "invalid p2p_witnesses in $DECL"
  IFS=',' read -r -a witnesses <<< "$D_p2p_witnesses"
  [ "${#witnesses[@]}" -le 4 ] || refuse "invalid p2p_witnesses in $DECL"
  witness_keys=" "
  witness_format='^https://(\[[a-fA-F0-9:]+\]|[a-zA-Z0-9.-]+)(:[0-9]{1,5})?/[a-zA-Z0-9_./-]+#[a-f0-9]{64}$'
  for witness in "${witnesses[@]}"; do
    case "$witness_keys" in *" ${witness##*#} "*) refuse "invalid p2p_witnesses in $DECL" ;; esac
    witness_keys+="${witness##*#} "
    [[ $witness =~ $witness_format ]] || refuse "invalid p2p_witnesses in $DECL"
  done
fi

# --- the directory of this chain id ------------------------------------------------------------------------------------
ROOT_DIR="$DIR/$CHAIN"
ROOT_ENV="$ROOT_DIR/.env"
fresh_install=1
[ ! -d "$ROOT_DIR" ] || fresh_install=0
lock_kit_update(){
  local lock="$ROOT_DIR/.kit-update.lock"
  # The updater passes its open lock through to the installer it replays.
  if ! [ /dev/fd/9 -ef "$lock" ]; then
    CHAINDIR="$ROOT_DIR" own_update_lock
    exec 9>>"$lock" || fail "cannot open the update lock $lock"
  fi
  flock -xn 9 || refuse "another run holds the update lock $lock. Run the installer again when it finishes."
  if [ "$fresh_install" = 1 ] && [ -e "$ROOT_ENV" ]; then
    refuse "another installer finished while this run was verifying the release. Run it again to read the installed node state"
  fi
  fresh_install=0
}
UPDATE_REPLAY=0
if [ "$YES" = 1 ] && [ -d "$ROOT_DIR" ]; then
  if [ /dev/fd/9 -ef "$ROOT_DIR/.kit-update.lock" ]; then UPDATE_REPLAY=1
  elif [ /dev/fd/6 -ef "$ROOT_DIR/.kit-update.lock" ]; then exec 9>&6 6>&-; fi
  # A shared-layout retry inherits this directory lock and needs it again when it starts the miner.
  if [ ! -e "$ROOT_DIR/.kit-update.lock" ]; then
    if ! [ /dev/fd/7 -ef "$ROOT_DIR" ]; then
      exec 7< "$ROOT_DIR" || fail "cannot open $ROOT_DIR"
    fi
    flock -nx 7 || refuse "another installer is checking $ROOT_DIR"
  fi
  if [ -e "$ROOT_DIR/.kit-update.lock" ]; then
    lock_kit_update
  fi
fi

requested_stake="$STAKE"
requested_no_auto="$NO_AUTO_STAKE"
requested_wallet="$WALLET"
if [ "$OWNER_SIGNS" = 0 ] && [ -z "$requested_wallet" ]; then requested_wallet="$OWNER"; fi
manual_settings=0
if [ "$UPDATE_REPLAY" = 0 ] && { [ -n "$requested_wallet$requested_stake" ] || [ "$requested_no_auto" = 1 ]; }; then manual_settings=1; fi

# Read a single setting with the whitespace rules of the miner's configuration reader.
installed_setting(){
  awk -F= -v key="$2" '
    { name=$1; gsub(/^[[:space:]]+|[[:space:]]+$/, "", name) }
    name == key {
      if (++count > 1 || NF != 2) exit 1
      value=$2; gsub(/^[[:space:]]+|[[:space:]]+$/, "", value)
      if (value == "") exit 1
      print value
    }' "$1"
}

# The operator's alert address in the .env. Compose reads that whole file: at a quote or a $ sign in this line it can
# refuse every setting, or print part of the address in the update log. Such a line is kept as a comment, which the app
# explains, until the operator writes a correct one.
alert_lines(){
  LC_ALL=C awk -v aside='# Refused alert address: ' '
    index($0, aside) == 1 { old[++kept]=$0; next }
    /^[ \t]*(export[ \t]+)?DENDRA_MINER_ALERT_URL[ \t]*=/ {
      line[++count]=$0
      value=$0; sub(/^[^=]*=/, "", value); gsub(/^[ \t]+|[ \t\r]+$/, "", value)
      if (value !~ /["\047$]/) next
      refused=1
      printf "DENDRA_MINER_ALERT_URL in %s reads %d characters with a quote or a $ sign; expected one HTTPS address without them. " \
        "No alert goes to it. Write the corrected line, with %%24 for a $ sign, in place of the comment that starts with \"%s\".\n", \
        FILENAME, length(value), substr(aside, 1, length(aside)-1) > "/dev/stderr"
    }
    END {
      for (i=1; i<=count; i++) print (refused ? aside : "") line[i]
      if (!count) for (i=1; i<=kept; i++) print old[i]
    }' "$1"
}

# A line edited since the last install is set aside before Compose reads the installed settings again.
set_aside_alert_line(){
  local lines
  lines="$(alert_lines "$ENVF")" || return 1
  [[ $lines == '# Refused alert address: '* ]] || return 0
  { printf '%s\n' "$lines"
    sed -E '/^# Refused alert address: /d; /^[ \t]*(export[ \t]+)?DENDRA_MINER_ALERT_URL[ \t]*=/d' "$ENVF"
  } | put_file "$ENVF" 0600 mounted
}

model_source_refusal(){
  local source="$1" key="$2" reading="$3" expected="$4"
  shift 4
  if [ "$source" = environment ]; then
    printf '%s in the environment reads %s; expected %s. Correct or unset %s, then rerun the installer.\n' \
      "$key" "$reading" "$expected" "$key" >&2
    return 2
  else
    printf '%s in %s reads %s; expected %s. Edit %s to correct or clear %s, then rerun the installer.\n' \
      "$key" "$ROOT_ENV" "$reading" "$expected" "$ROOT_ENV" "$key" >&2
  fi
  if [ "$#" -gt 0 ]; then printf '# Refused model setting: %s\n' "$@"; fi
}

model_source_bounds(){
  local rules="$REPO/chain/cmd/dendra-miner/internal/modelfetch/fetch.go"
  [ -r "$rules" ] || rules="$REPO/chain/cmd/dendra-miner/internal/modelfetch/fetch.go"
  awk '
    $1 == "maxModelMirrors" || $1 == "minSourceTimeoutSeconds" || $1 == "maxSourceTimeoutHours" {
      if (++count[$1] == 1 && NF == 3 && $2 == "=" && $3 ~ /^[1-9][0-9]*$/) value[$1]=$3
    }
    END {
      split("maxModelMirrors minSourceTimeoutSeconds maxSourceTimeoutHours", names)
      for (i=1; i<=3; i++)
        if (count[names[i]] != 1 || !value[names[i]]) exit 1
      print value[names[1]], value[names[2]], value[names[3]]
    }' "$rules" 2>/dev/null
}

model_source_validate(){
  python3 -I - "$1" "$2" "$3" "$4" 3<<< "$5" <<'PYMODEL'
import ipaddress
import re
import sys
from decimal import Decimal
from urllib.parse import urlsplit

key, maximum, minimum_seconds, maximum_hours = sys.argv[1:]
with open(3) as value_file:
    value = value_file.read()[:-1]

if key == "DENDRA_MODEL_MIRRORS":
    mirrors = value.split()
    if len(mirrors) > int(maximum):
        print(f"{len(mirrors)} entries (URLs masked)")
        sys.exit(1)
    for position, mirror in enumerate(mirrors, 1):
        valid_authority = False
        try:
            url = urlsplit(mirror)
            valid_authority = (
                url.hostname and "@" not in url.netloc and
                re.fullmatch(r"(?:\[[0-9a-fA-F:.]+(?:%25[A-Za-z0-9._~-]+)?\]|[A-Za-z0-9._-]+)(?::[0-9]*)?", url.netloc)
            )
            if not valid_authority or "?" in mirror or "#" in mirror or re.search(r"%(?![0-9a-fA-F]{2})", url.path):
                raise ValueError
            if url.scheme == "https":
                continue
            if url.scheme == "http" and ipaddress.ip_address(url.hostname.replace("%25", "%", 1)).is_loopback:
                continue
        except ValueError:
            pass
        label = f"{url.scheme}://{url.netloc}" if valid_authority and url.scheme in ("http", "https") else "URL masked"
        print(f"entry {position} ({label})")
        sys.exit(1)
else:
    units = {"h": 3600, "m": 60, "s": 1, "ms": Decimal(".001"),
             "us": Decimal(".000001"), "µs": Decimal(".000001"),
             "μs": Decimal(".000001"), "ns": Decimal(".000000001")}
    part = re.compile(r"([0-9]+(?:\.[0-9]*)?|\.[0-9]+)(ms|us|µs|μs|ns|h|m|s)")
    text = value[1:] if value.startswith("+") else value
    if part.sub("", text) or len(text) > 1024:
        sys.exit(1)
    nanos = sum(int(Decimal(number) * units[unit] * 10**9) for number, unit in part.findall(text))
    if not int(minimum_seconds) * 10**9 <= nanos <= int(maximum_hours) * 3600 * 10**9:
        sys.exit(1)
PYMODEL
}

model_source_settings(){
  local key value resolved reading raw line count layout bounds maximum minimum_seconds maximum_hours source failed=0
  local -a record keep
  for key in DENDRA_MODEL_MIRRORS DENDRA_MODEL_IMPORT DENDRA_MODEL_SOURCE_TIMEOUT; do
    source="file"; record=(); keep=()
    if [[ -v $key ]]; then source=environment; fi
    if [[ -e "$ROOT_ENV" || -L "$ROOT_ENV" ]]; then
      raw="$(awk -v key="$key" '
        {
          original=$0
          comment=sub(/^# Refused model setting: /, "")
          sub(/^[[:blank:]]*(export[[:blank:]]+)?/, "")
        }
        $0 ~ ("^" key "[[:blank:]]*=") {
          lines=lines "\n" original
          if (comment) next
          count++
          if (index($0, key "=") != 1 || substr($0, length(key)+2, 1) ~ /[[:blank:]]/) spaced=1
          value=substr($0, index($0, "=")+1)
        }
        END { printf "%d %d\n%s%s", count, spaced, value, lines }' "$ROOT_ENV" 2>/dev/null)" || {
        model_source_refusal file "$key" "unreadable" "a readable settings file"
        return 2
      }
      mapfile -t record <<< "$raw"
      if [ "${1:-}" = retain ]; then
        for line in "${record[@]:2}"; do
          case "$line" in
            '# Refused model setting: '*) printf '%s\n' "$line" ;;
            *) keep+=("$line") ;;
          esac
        done
      fi
    fi
    if [ "$source" = environment ]; then
      value="${!key}"
    elif [ "${#record[@]}" -ne 0 ]; then
      read -r count layout <<< "${record[0]}"
      if (( count > 1 )); then
        model_source_refusal "$source" "$key" "$count assignments" "one assignment" "${keep[@]}"
        failed=1; continue
      fi
      if (( layout )); then
        model_source_refusal "$source" "$key" "spaces around =" "KEY=value without spaces around =" "${keep[@]}"
        failed=1; continue
      fi
      [ "$count" != 0 ] || continue
      value="${record[1]}"
    else
      continue
    fi
    value="${value%$'\r'}"
    value="${value%"${value##*[! ]}"}"
    if [[ $value = '"'*'"' || $value = "'"*"'" ]]; then
      value="${value:1:-1}"
    fi
    [ -n "$value" ] || continue
    if [ "$key" = DENDRA_MODEL_MIRRORS ]; then reading="URL list (masked)"
    else printf -v reading '%q' "$value"; fi
    case "$value" in
      *[[:cntrl:]]*|*'$'*|*'#'*|*'"'*|*"'"*|*\\*)
        model_source_refusal "$source" "$key" "$reading" "a plain value without comments or substitutions" "${keep[@]}" || return 2
        failed=1; continue ;;
    esac
    if [ "$key" = DENDRA_MODEL_IMPORT ]; then
      while [[ $value = ?*/ ]]; do value="${value%/}"; done
      if [[ $value != /* || $value = / ]]; then
        model_source_refusal "$source" "$key" "$reading" "an absolute import folder other than /" "${keep[@]}" || return 2
        failed=1; continue
      fi
      if ! resolved="$(realpath -e -- "$value" 2>/dev/null)"; then
        if [ "$source" = environment ]; then
          model_source_refusal "$source" "$key" "$reading" "an existing readable directory" || return 2
        else
          printf 'Skipping unavailable model import folder %s. Expected an existing readable directory. Reconnect it, set DENDRA_MODEL_IMPORT= again in %s, and rerun the installer.\n' "$value" "$ROOT_ENV" >&2
          if [ "${#keep[@]}" -gt 0 ]; then printf '# Refused model setting: %s\n' "${keep[@]}"; fi
        fi
        continue
      fi
      if [[ $value != "$resolved" || ! -d $value ]]; then
        printf -v resolved '%q' "$resolved"
        model_source_refusal "$source" "$key" "$reading" "a directory with a canonical path ($resolved) and no symlinks" "${keep[@]}" || return 2
        failed=1; continue
      fi
    else
      if ! bounds="$(model_source_bounds)"; then
        model_source_refusal "$source" "$key" "$reading" "model source bounds readable from the release source" "${keep[@]}" || return 2
        failed=1; continue
      fi
      read -r maximum minimum_seconds maximum_hours <<< "$bounds"
      if ! resolved="$(model_source_validate "$key" "$maximum" "$minimum_seconds" "$maximum_hours" "$value" 2>/dev/null)"; then
        if [ "$key" = DENDRA_MODEL_MIRRORS ]; then
          model_source_refusal "$source" "$key" "${resolved:-$reading}" "at most $maximum HTTPS or literal loopback HTTP URLs without credentials, query or fragment" "${keep[@]}" || return 2
        else
          model_source_refusal "$source" "$key" "$reading" "a duration from ${minimum_seconds}s through ${maximum_hours}h" "${keep[@]}" || return 2
        fi
        failed=1; continue
      fi
    fi
    printf '%s=%s\n' "$key" "$value"
  done
  return "$failed"
}

write_judge_profile(){
  printf 'DENDRA_JUDGE_CPU_PCT=%s\n' "$JUDGE_PCT"
  printf 'DENDRA_JUDGE_CPUS=%s\n' "$JUDGE_CPUS"
  printf 'DENDRA_JUDGE_MEMORY=%sm\n' "$JUDGE_AVAILABLE"
  printf 'COMPOSE_PROFILES=judge\n'
}

# Keep refused file assignments as comments so Compose skips them. An invalid override stops the install.
model_source_settings_for_install(){
  model_source_settings "$@" || [ "$?" = 1 ]
}

# put_file <path> <mode>: the content is read from the standard input; written aside and moved into place.
put_file(){
  local t
  t="$(umask 077; mktemp "$1.XXXXXX")" || return 1
  if ! cat > "$t" || ! chmod "$2" "$t"; then rm -f "$t"; return 1; fi
  # Preserve an unchanged configuration's bind mount across a replay.
  if [ "${3:-}" = mounted ] && [ -f "$1" ] && [ ! -L "$1" ] &&
     [ "$(stat -c '%a:%h' "$1")" = "${2#0}:1" ] && cmp -s "$t" "$1"; then
    rm -f "$t"
  else
    mv -f "$t" "$1" || { rm -f "$t"; return 1; }
  fi
}

restore_shared_snapshot(){
  local slot dir
  mv -fT -- "$shared_snapshot" "$ROOT_ENV" || return 1
  if [ -f "$shared_conf" ]; then
    mv -fT -- "$shared_conf" "$ROOT_DIR/dendra-miner.conf" || return 1
  fi
  # Only projects created by this move can be present here. Keep their keyrings,
  # state volumes and protected files for the next daily attempt.
  for slot in "${!rollback_cards[@]}"; do
    [ "$slot" != 0 ] || continue
    dir="$ROOT_DIR/gpu/$slot"
    [ -e "$dir/.env" ] || continue
    pause_card_slot "$slot" "${rollback_cards[slot]}" || fail "cannot stop the new project for slot $slot"
    rm -f -- "$dir/.env" || fail "cannot withdraw the new binding for slot $slot"
  done
  for slot in "${!rollback_cards[@]}"; do
    rm -f -- "$ROOT_DIR/.card-slot-$slot.pending" || return 1
  done
}
release_installed_judge(){
  local try
  [ -e "$ROOT_DIR/.jury-drain" ] || return 0
  for try in 1 2 3; do
    bash "$KITDIR/kit_update.sh" --release-jury "$ROOT_DIR" && return 0
    [ "$try" = 3 ] || sleep 2
  done
  return 1
}

finish_install(){
  local rc="$1"
  if [ "$rc" != 0 ] && [ "$recover_shared" = 1 ]; then
    (restore_shared_snapshot) || rc=1
    [ "$rc" != 75 ] || rc=1
  fi
  release_installed_judge || say "The miner is still draining. Wait for pending jobs and check docker ps before retrying."
  [ -z "${UPD:-}" ] || rm -rf "$UPD"
  exit "$rc"
}

UPD=""
recover_shared=0
shared_snapshot="$ROOT_DIR/.card-shared-before.env"
shared_conf="$ROOT_DIR/.card-shared-before.conf"
if [ "$NETWORK:$YES" = mainnet:1 ] && grep -Fxq DENDRA_SLOT_MIGRATING=1 "$ROOT_ENV" 2>/dev/null; then
  # The previous process may have died after publishing slots. Arm rollback
  # before even a failed inventory or a deferred Windows check can exit.
  [[ -f $shared_snapshot && ! -L $shared_snapshot && ! -L $shared_conf ]] &&
    ! grep -Eq '^DENDRA_(SLOT_CARDS|GPU_UUID)=' "$shared_snapshot" &&
    original_id="$(installed_setting "$shared_snapshot" DENDRA_MINER_ID)" && [ -n "$original_id" ] &&
    [ "$original_id" = "$(installed_setting "$ROOT_ENV" DENDRA_MINER_ID)" ] &&
    cards="$(installed_setting "$ROOT_ENV" DENDRA_SLOT_CARDS)" &&
    [[ $cards =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || refuse "cannot verify the saved shared card layout"
  IFS=, read -ra rollback_cards <<< "$cards"
  [ "${#rollback_cards[@]}" -le 64 ] || refuse "the saved slot list is too long"
  source "$KITDIR/card-slots.sh" || fail "cannot read the card slot installer"
  recover_shared=1
  trap 'finish_install "$?"' EXIT
  trap 'exit 143' TERM HUP INT
fi

keep_installed_wallet_settings(){
  local saved_rented
  if [ -z "$RENTED" ] && { [ -e "$ROOT_ENV" ] || [ -L "$ROOT_ENV" ]; }; then
    saved_rented="$(sed -n 's/^DENDRA_RENTED_HOST=//p' "$ROOT_ENV")" || refuse "the rented-host setting could not be read from $ROOT_ENV"
    if [ -n "$saved_rented" ] && [ "$saved_rented" != 0 ]; then
      RENTED="the installed kit is marked as rented"
    fi
  fi
  # An older installer left an explicit wallet out of the replay arguments when it matched the owner.
  if [ "$UPDATE_REPLAY" = 1 ] && [ "$OWNER_SIGNS" = 1 ] && [ -z "$WALLET" ] &&
     { [ -e "$ROOT_DIR/dendra-miner.conf" ] || [ -L "$ROOT_DIR/dendra-miner.conf" ]; }; then
    WALLET="$(sed -n 's/^wallet=//p' "$ROOT_DIR/dendra-miner.conf")" || refuse "the installed wallet could not be read from $ROOT_DIR/dendra-miner.conf"
    [ -z "$WALLET" ] || WALLET_FROM="the installed wallet"
  fi
}
read_wallet_options

# On a HiveOS rig the flight sheet names the release, and the Dendra package refuses to start a clone that moved past it. The
# package says so with --no-auto-update: its own daily check tells the miner when a newer release is out.
UPDATE_CHANNEL=kit
if [ "$NO_AUTO_UPDATE" = 1 ] && [ -n "$RENTED" ] &&
   { [ "${DENDRA_HIVEOS:-}" = 1 ] || [ -e /etc/hive-release ] || [ -d /hive/bin ] ||
     [ "$(CHAINDIR="$ROOT_DIR" schedule_value scheduler)" = package ]; }; then
  UPDATE_CHANNEL=package; AUTO_UPDATE=0
fi

machine_auto_cap=0
if [ "$NETWORK" = mainnet ]; then
  if [ "$UPDATE_REPLAY" = 0 ] && [ -n "$requested_stake" ]; then
    [ "$requested_stake" != auto ] || machine_auto_cap=1
  elif [ -f "$ROOT_ENV" ]; then
    recorded_args="$(installed_setting "$ROOT_ENV" DENDRA_INSTALL_ARGS)" || refuse "cannot read the saved installation options"
    [[ " $recorded_args " != *" --stake-max auto "* ]] || machine_auto_cap=1
  fi
fi

# --- an amount for a person: DNDR only (R277), from a whole number of udndr (1 DNDR = 1 000 000 udndr) --------------
dndr(){
  local u="$1" w f
  [ "${#u}" -gt 6 ] && { w="${u:0:${#u}-6}"; f="${u: -6}"; } || { w=0; f="$(printf '%06d' "$((10#$u))")"; }
  while [ -n "$f" ] && [ "${f%0}" != "$f" ]; do f="${f%0}"; done
  printf '%s%s DNDR' "$w" "${f:+.$f}"
}

# --- the card ------------------------------------------------------------------------------------------------------------
# The host's reading only: the cards nvidia-smi -L lists (a failing or absent nvidia-smi is no card, and a listing with
# no "GPU n:" line is none). Whether Docker can hand a card to a container is tested at --yes (check_gpu below), with the
# engine's own image. DENDRA_GPU in the .env says what this run decided: on, off (--no-gpu) or none.
# nvidia-smi is looked for on PATH and then in the directories where the NVIDIA tools live outside it (under WSL they
# are in /usr/lib/wsl/lib), as deploy/install.sh does for its own run: kit_update.sh --cron replays this file under a
# bare PATH, and an update that found no tool would read no card and put a working engine back on the CPU.
# DENDRA_NVIDIA_DIRS names other directories (empty: none), for a bench that must read no real card.
GPU_COMPOSE="$KITDIR/docker-compose.gpu.yml"
NVIDIA_DIRS="${DENDRA_NVIDIA_DIRS-/usr/lib/wsl/lib:/usr/local/nvidia/bin:/opt/nvidia/bin}"
GPU_N=0; GPU_NAME=""; GPU_ON=0; GPU_STATE=none; GPU_READ_ERROR=0; GPU_COUNT_KNOWN=0; gl=""
SMI="$( PATH="$PATH${NVIDIA_DIRS:+:$NVIDIA_DIRS}"; command -v nvidia-smi 2>/dev/null )" || SMI=""
if [ -n "$SMI" ]; then
  TMO=(); command -v timeout >/dev/null 2>&1 && TMO=(timeout -k 2 30)
  read_inventory(){
    local attempt listing
    for attempt in 1 2; do
      listing="$(kit_card_list "${TMO[@]}" "$SMI")" || continue
      if [[ $listing == GPU\ * || ( $attempt == 2 && $listing == "No devices were found" ) ]]; then
        printf '%s\n' "$listing"
        return 0
      fi
    done
    return 1
  }
  if gl="$(read_inventory)"; then
    GPU_N="$(printf '%s\n' "$gl" | grep -c '^GPU [0-9][0-9]*:')" || true
    [ "$gl" != "No devices were found" ] || GPU_COUNT_KNOWN=1
    # Only the driver's explicit empty inventory can select a CPU judge.
    if [ "$GPU_N" = 0 ] && [ "$gl" != "No devices were found" ]; then GPU_READ_ERROR=1; fi
    [ "$GPU_N" -le 0 ] || GPU_NAME="$(printf '%s\n' "$gl" | sed -n '1s/^GPU [0-9]*: //;1s/ (UUID.*//p' | tr -cd '[:print:]' | cut -c1-80)"
  else
    GPU_READ_ERROR=1
  fi
fi
HOST_CARD_COUNT="$GPU_N"
[ "$GPU_N" -le 0 ] || GPU_STATE=seen
[ "$NO_GPU" != 1 ] || [ "$GPU_STATE" != seen ] || GPU_STATE=off

# --- the memory, the node and its port ---------------------------------------------------------------------------------
check_cron_replay_slots(){
  local saved running id slot
  local -a cards=("") present=()
  saved="$(installed_setting "$ROOT_ENV" DENDRA_SLOT_CARDS)" || return 1
  if [ -n "$saved" ]; then
    [[ $saved =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || return 1
    IFS=, read -ra cards <<< "$saved"
    [ "${#cards[@]}" -le 64 ] || return 1
  fi
  source "$KITDIR/card-slots.sh" || return 1
  running="$(running_kit_miners "$KITDIR")" || return 1
  while read -r id slot && [ -n "$id" ]; do
    [ "$slot" -lt "${#cards[@]}" ] && [ -z "${present[$slot]:-}" ] || return 1
    present[slot]=1
  done <<< "$running"
  for slot in "${!cards[@]}"; do
    slot_waiting "$ROOT_DIR" "$slot" "${cards[slot]}" && continue
    if [ -z "${present[$slot]:-}" ]; then
      slot_confirmed_absent "${cards[slot]}" && continue
      slot_never_started "$slot" && continue
      [[ ${DENDRA_RECOVER_SLOTS:-} == *" $slot "* ]] && continue
      say "Windows miner slot $slot is stopped. The scheduled update is deferred. If you want it running, start the miner in Windows and check docker ps in WSL for the slot."
      exit 75
    fi
  done
}

# A miner stopped in Windows is exited. One that Docker created and never started was left by an update that was cut, and
# only the end of that update brings it back.
slot_never_started(){
  local project=dendra-miner-mainnet
  [ "$1" = 0 ] || project="$project-g$1"
  [ -n "$(docker ps -aq --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=miner \
    --filter label=com.docker.compose.oneoff=False --filter status=created 2>/dev/null)" ]
}

# Earlier cron drivers also replay stopped containers. Check before changing their settings.
if [ "$NETWORK:$UPDATE_REPLAY:${DENDRA_KIT_UPDATE_CRON:-}" = mainnet:1:1 ] &&
   { [ -f "$ROOT_DIR/.kit-update.pending" ] || [ -d "$ROOT_DIR/.model-repair.pending" ]; } &&
   ! { [ -n "${DENDRA_SHARED_LAYOUT_REASON:-}" ] && [ /dev/fd/5 -ef "$ROOT_ENV" ]; } &&
   ! grep -Fxq 'phase=rollback' "$ROOT_DIR/.kit-update.pending" 2>/dev/null &&
   { grep -Eiq 'microsoft|wsl' "${DENDRA_PROC_VERSION:-/proc/version}" 2>/dev/null ||
     grep -Eq '^DENDRA_(WSL_HOST_MOUNT|DOCKER_DESKTOP_MOUNT)=.+' "$ROOT_ENV"; }; then
  if ! check_cron_replay_slots; then
    say "The running Windows miner slots could not be confirmed. The scheduled update is deferred. If you want it running, start the miner in Windows and check docker ps in WSL for the slot."
    exit 75
  fi
fi

# Compose reads the shell's environment before the --env-file: an exported DENDRA_NETWORK, DENDRA_SECRETS_DIR,
# DENDRA_MINER_GO_IMAGE, COMPOSE_PROJECT_NAME or COMPOSE_PROFILES would win over the .env written above. Every
# DENDRA_ and COMPOSE_ variable is removed for these calls, and
# the project is named here as well.
compose(){
  local drop=() v files=(-f "$KITDIR/docker-compose.yml")
  [ "$NETWORK" != mainnet ] || files+=(-f "$KITDIR/docker-compose.app.yml")
  if [ "$1" = import-run ]; then
    shift
    set -- run --rm -T "$@"
    files+=(-f "$KITDIR/docker-compose.model-import.yml")
  fi
  for v in $(compgen -e); do
    case "$v" in DENDRA_*|COMPOSE_*) drop+=(-u "$v") ;; esac
  done
  # The node of this machine (service node of this project, volumes dendra-<network>-*: deploy/uninstall.sh).
  [ "$NODE_MODE" != on ] || files+=(-f "$NODE_COMPOSE")
  case "${NODE_RPC_MODE:-}" in
    share|link) files+=(-f "$KITDIR/docker-compose.node-$NODE_RPC_MODE.yml") ;;
  esac
  # The card for the engine (docker-compose.gpu.yml), when this run saw it handed to a container (check_gpu above).
  [ "$GPU_ON" != 1 ] || files+=(-f "$GPU_COMPOSE")
  [ -z "$MEMORY_COMPOSE" ] || files+=(-f "$MEMORY_COMPOSE")
  [ "$CPU_JUDGE" = 0 ] || files+=(-f "$KITDIR/docker-compose.cpu.yml")
  if [ "$NETWORK" = mainnet ] && [ -n "${CHAINDIR:-}" ] && [ -f "$CHAINDIR/.model-disk.yml" ]; then
    files+=(-f "$CHAINDIR/.model-disk.yml")
  fi
  if [ "$IMAGE_FROM" = release ]; then
    files+=(-f "$UPD/verified-images.yml")
  fi
  local deadline=()
  if [ -n "${COMPOSE_DEADLINE:-}" ]; then
    # On a terminal the command stays in the foreground: Compose stops when a background job touches the terminal.
    if { : < /dev/tty; } 2>/dev/null; then deadline=(timeout --foreground -k 5 "$COMPOSE_DEADLINE")
    else deadline=(timeout -k 5 "$COMPOSE_DEADLINE"); fi
  fi
  env "${drop[@]}" "${deadline[@]}" docker compose -p "$PROJECT" --project-directory "$KITDIR" "${files[@]}" --env-file "$ENVF" "$@"
}

# Use the installed project and image for a seat change. Only the miner is
# recreated, since the node and the work engine keep their installed settings.
judge_recheck_project(){
  PROJECT="dendra-miner-$NETWORK"
  CHAINDIR="$ROOT_DIR"
  ENVF="$ROOT_ENV"; CONF="$ROOT_DIR/dendra-miner.conf"
  set_aside_alert_line || return 1
  NODE_MODE="$(installed_setting "$ENVF" DENDRA_NODE_MODE)" || return 1
  case "$NODE_MODE" in on|off) ;; *) return 1 ;; esac
  NODE_RPC_MODE="$(installed_setting "$ENVF" DENDRA_NODE_RPC_MODE)" || return 1
  NODE_COMPOSE="$KITDIR/docker-compose.node.yml"
  [ "$(installed_setting "$ENVF" DENDRA_GPU)" = on ] || return 1
  GPU_ON=1; CPU_JUDGE=0; IMAGE_FROM=installed
  GPU_COMPOSE="$KITDIR/docker-compose.gpu.yml"
  if [ -n "$(installed_setting "$ENVF" DENDRA_GPU_UUID)" ]; then GPU_COMPOSE="$KITDIR/docker-compose.card.yml"; fi
  MEMORY_COMPOSE=""
  if [ -d "$CONF.hardware/report" ] && [ -f "$KITDIR/docker-compose.memory.yml" ]; then
    MEMORY_COMPOSE="$KITDIR/docker-compose.memory.yml"
  fi
}

remove_judge_services(){
  compose --profile judge stop judge-model-init ollama-cpu &&
    compose --profile judge rm -f judge-model-init ollama-cpu
}

restore_judge_recheck(){
  local args lock
  [ -d "$JUDGE_RECOVERY" ] && [ ! -L "$JUDGE_RECOVERY" ] || return 1
  judge_recheck_project || return 1
  # The operator may have completed an explicit switch after an interruption.
  args="$(installed_setting "$ENVF" DENDRA_INSTALL_ARGS)" && [ -n "$args" ] || return 1
  case " $args " in
    *" --judge on "*|*" --judge off "*) rm -rf -- "$JUDGE_RECOVERY"; return ;;
  esac
  if [ -e "$JUDGE_RECOVERY/activating" ]; then
    # A previous process may have released the lock while the live miner could still judge.
    if [ "${1:-}" != startup ]; then
      lock="$CONF.jury-lock"
      [[ -f "$lock" && ! -L "$lock" ]] && exec 8<>"$lock" || return 1
      bash "$KITDIR/kit_update.sh" --installed-jury "$NETWORK" "$CHAIN" "$ROOT_DIR" "" recheck || return 1
    fi
    put_file "$CONF" 0644 < "$JUDGE_RECOVERY/conf" &&
      put_file "$ENVF" 0600 < "$JUDGE_RECOVERY/env" &&
      compose up -d --no-deps --no-build --force-recreate miner || return 1
  fi
  remove_judge_services && rm -rf -- "$JUDGE_RECOVERY"
}

JUDGE_RECOVERY="$ROOT_DIR/.judge-recheck"
if [ "$UPDATE_REPLAY" = 1 ] && [ "${DENDRA_KIT_RECHECK_JUDGE:-}" = restore ]; then
  restore_judge_recheck
  exit "$?"
fi

recheck_judge(){
  local staged image
  judge_recheck_project || fail "cannot read the installed project for the judge change"
  image="$(installed_setting "$ENVF" DENDRA_MINER_GO_IMAGE)" &&
    [ -n "$image" ] && [ "$image" = "$(cat "$ROOT_DIR/miner-image")" ] || fail "the miner image differs from the signed installation receipt"
  write_model_disk 0
  staged="$(umask 077; mktemp -d "$ROOT_DIR/.judge-recheck.XXXXXX")" || fail "cannot save the installed judge settings"
  if ! cp -- "$ENVF" "$staged/env" || ! cp -- "$CONF" "$staged/conf" ||
     ! mv -T -- "$staged" "$JUDGE_RECOVERY"; then
    rm -rf -- "$staged"
    fail "cannot save the installed judge settings"
  fi
  trap 'rc=$?; if [ "$rc" != 0 ]; then
    restore_judge_recheck startup || say "The automatic judge change still needs recovery after an interrupted restart. Check $(host_line docker ps -a) and retry \`$(host_line bash "$KITDIR/kit_update.sh" --dir "$DIR")\`."
  fi; exit "$rc"' EXIT
  trap 'exit 143' TERM HUP

  # Verify the model before replacing the running miner or its settings.
  {
    sed -E '/^(COMPOSE_PROFILES|DENDRA_JUDGE_(CPUS|MEMORY|CPU_PCT))=/d' "$ENVF"
    write_judge_profile
  } | put_file "$JUDGE_RECOVERY/candidate" 0600 || fail "cannot prepare the judge profile"
  (
    # shellcheck disable=SC2030 # only this preparation reads the candidate settings
    ENVF="$JUDGE_RECOVERY/candidate"
    COMPOSE_DEADLINE=3600
    compose --profile judge pull ollama-cpu judge-model-init &&
      compose --profile judge up -d --no-build ollama-cpu &&
      compose --profile judge up --no-deps --exit-code-from judge-model-init judge-model-init &&
      COMPOSE_DEADLINE=120 compose run --rm --no-deps -T miner judge-check model
  ) || fail "cannot prepare the automatic judge model"

  local lock="$CONF.jury-lock"
  [[ -f "$lock" && ! -L "$lock" ]] && exec 8<"$lock" && flock -xn 8 || fail "cannot hold the judge seat during startup"
  : > "$JUDGE_RECOVERY/activating" || fail "cannot record the judge change"
  # shellcheck disable=SC2031 # the settings in use, not the candidate of the subshell above
  sed 's/^judge[[:space:]]*=.*/judge=on/' "$JUDGE_RECOVERY/conf" | put_file "$CONF" 0644 mounted &&
    put_file "$ENVF" 0600 < "$JUDGE_RECOVERY/candidate" &&
    compose up -d --no-deps --no-build --force-recreate miner &&
    timeout -k 2 120 bash "$KITDIR/miner-ready.sh" "$KITDIR" "$NETWORK" "$image" ||
    fail "the miner did not start with the automatic judge seat"
  rm -rf -- "$JUDGE_RECOVERY" || fail "cannot finish the judge change"
  say "The automatic judge seat is on."
}

# An installer replay inherits limits previously selected for this machine.
judge_ram=""; judge_disk=""
if [ -f "$DIR/$CHAIN/.env" ]; then
  judge_ram="$(installed_setting "$DIR/$CHAIN/.env" DENDRA_MOE_CPU_MIN_RAM_MB)" || refuse "cannot read the installed judge RAM floor"
  judge_disk="$(installed_setting "$DIR/$CHAIN/.env" DENDRA_MIN_DISK_GB_JUDGE)" || refuse "cannot read the installed judge disk floor"
fi
MIN_DISK_GB_JUDGE="${DENDRA_MIN_DISK_GB_JUDGE:-$judge_disk}"
[[ -z $MIN_DISK_GB_JUDGE || $MIN_DISK_GB_JUDGE =~ ^[0-9]{1,9}$ ]] || refuse "the judge disk floor must be a whole number of GiB"
NODE_JUDGE_MIN_MB=$((29 * 1024))
JUDGE_MIN_MB="${DENDRA_MOE_CPU_MIN_RAM_MB:-${judge_ram:-26000}}"
[[ $JUDGE_MIN_MB =~ ^[1-9][0-9]{0,8}$ ]] && [ "$JUDGE_MIN_MB" -ge 24000 ] ||
  refuse "DENDRA_MOE_CPU_MIN_RAM_MB='$JUDGE_MIN_MB' is invalid. The judge needs 24000 MB or more. Set a whole number from 24000 to 999999999 MiB or remove the override for 26000 and run the installer again."
RAM_MB="$(kit_ram_mb)" || RAM_MB=""
INSTALLED_JUDGE=""
if [ -f "$ROOT_ENV" ]; then
  profiles="$(installed_setting "$ROOT_ENV" COMPOSE_PROFILES)" || refuse "cannot read the installed judge profile"
  case ",$profiles," in *,judge,*) INSTALLED_JUDGE=on ;; *) INSTALLED_JUDGE=off ;; esac
  if [ -z "$JUDGE_REQUEST" ]; then
    installed_args="$(installed_setting "$ROOT_ENV" DENDRA_INSTALL_ARGS)" || refuse "cannot read the installed judge choice"
    case " $installed_args " in
      *" --judge off "*|*" --judge no "*) JUDGE=off ;;
      *" --judge on "*) JUDGE=on ;;
    esac
    JUDGE_REQUEST="$JUDGE"
  fi
fi
reset_judge=0
if [ "$JUDGE_REQUEST" = auto ]; then JUDGE=""; JUDGE_REQUEST=""; reset_judge=1; fi
JUDGE_RECHECK=0; keep_judge=0
if [ "$NETWORK" = mainnet ] && [ -n "$INSTALLED_JUDGE" ]; then
  if [ "$UPDATE_REPLAY" = 1 ] && [ "${DENDRA_KIT_RECHECK_JUDGE:-}" = 1 ]; then
    [ -z "$JUDGE_REQUEST" ] && [ "$INSTALLED_JUDGE" = off ] && [ "$GPU_STATE" = seen ] || exit 0
    JUDGE_RECHECK=1
  elif [ "$UPDATE_REPLAY" = 1 ] ||
       { [ -z "$JUDGE_REQUEST" ] && { [ "$reset_judge" = 0 ] || [ "$INSTALLED_JUDGE" = off ]; }; }; then
    JUDGE="$INSTALLED_JUDGE"
    [ "$JUDGE" != on ] || keep_judge=1
  fi
fi
judge_model_retry=0
if [ "${DENDRA_KIT_RECHECK_JUDGE:-}" = retry-model ]; then
  [ "$UPDATE_REPLAY:$NETWORK:$INSTALLED_JUDGE:$GPU_STATE:$YES" = 1:mainnet:on:seen:1 ] ||
    refuse "the model retry needs an installed mainnet GPU judge and the updater lock"
  JUDGE_RECHECK=1; judge_model_retry=1
fi
if [ -z "$JUDGE" ]; then
  [ -n "$RAM_MB" ] || refuse "the system memory could not be read; state --judge on or --judge off"
  if [ "$NETWORK" = mainnet ]; then
    JUDGE="$(kit_judge_seat "$RAM_MB" "$JUDGE_MIN_MB")"
  else
    JUDGE="$(kit_judge_seat "$RAM_MB" "$(( NODE_JUDGE_MIN_MB > JUDGE_MIN_MB ? NODE_JUDGE_MIN_MB : JUDGE_MIN_MB ))")"
  fi
fi
defer_judge(){
  if [ -n "$JUDGE_REQUEST" ] || [ "$GPU_STATE" != seen ] || [ "$INSTALLED_JUDGE" = on ]; then refuse "$1"; fi
  say "  judge            waiting for a hardware reading. $1"
  JUDGE=off
}
if [ "$JUDGE" = on ]; then
  if [ "$keep_judge" = 0 ]; then
    [ -n "$RAM_MB" ] || refuse "--judge on: the system memory could not be read (MemTotal of ${DENDRA_MEMINFO:-/proc/meminfo}), and an unread gate is not a pass: the judge needs $JUDGE_MIN_MB MB. Pass --judge off, or run this where the memory can be read"
    [ "$RAM_MB" -ge "$JUDGE_MIN_MB" ] || refuse "--judge on: this machine has $RAM_MB MB of system memory, and the judge on the CPU needs $JUDGE_MIN_MB MB (its model is loaded in memory): pass --judge off"
  fi
  JUDGE_PCT="${DENDRA_JUDGE_CPU_PCT:-}"
  if [ -z "$JUDGE_PCT" ] && [ -r "$DIR/$CHAIN/.env" ]; then
    JUDGE_PCT="$(sed -n 's/^DENDRA_JUDGE_CPU_PCT=//p' "$DIR/$CHAIN/.env")"
  fi
  JUDGE_PCT="${JUDGE_PCT:-75}"
  if ! JUDGE_CPUS="$(kit_judge_cpus "$JUDGE_PCT")"; then
    if [ "$keep_judge" = 1 ]; then
      JUDGE_CPUS="$(installed_setting "$ROOT_ENV" DENDRA_JUDGE_CPUS)" &&
        [[ $JUDGE_CPUS =~ ^[1-9][0-9]{0,8}$ ]] || refuse "cannot read the installed judge CPU limit"
    else
      defer_judge "The judge needs a physical core count and a CPU share of 75 to 85 percent. The kit could not verify both. Run lscpu and check DENDRA_JUDGE_CPU_PCT."
    fi
  fi
  if [ "$JUDGE" = on ]; then
    JUDGE_AVAILABLE=""
    if [ "$keep_judge" = 1 ]; then
      JUDGE_AVAILABLE="$(installed_setting "$ROOT_ENV" DENDRA_JUDGE_MEMORY)" || refuse "cannot read the installed judge memory limit"
      if [ -n "$JUDGE_AVAILABLE" ]; then
        [[ $JUDGE_AVAILABLE =~ ^[1-9][0-9]{0,8}m$ ]] || refuse "invalid installed judge memory limit"
        JUDGE_AVAILABLE="${JUDGE_AVAILABLE%m}"
      fi
    fi
    if [ -z "$JUDGE_AVAILABLE" ]; then
      JUDGE_AVAILABLE="$(kit_ram_mb MemAvailable)" && [ "$JUDGE_AVAILABLE" -ge 6 ] && [ "$JUDGE_AVAILABLE" -le "$RAM_MB" ] ||
        defer_judge "The judge's available memory could not be measured. Run free -m and check the available column against the total."
      # The memory watcher applies the model's measured footprint before loading it.
      if [ "$NETWORK" = mainnet ] && [ "$JUDGE" = on ] && [ -z "$JUDGE_REQUEST" ] && [ "$GPU_STATE" = seen ]; then
        if ! warm_cache="$(kit_ram_mb 'Active(file)')"; then
          defer_judge "The judge needs 19 GiB available outside the active file cache. The cache size could not be read. Check grep 'Active(file)' /proc/meminfo."
        elif (( JUDGE_AVAILABLE - warm_cache < 19 * 1024 )); then
          defer_judge "The judge needs 19 GiB available outside the active file cache. Read $JUDGE_AVAILABLE MiB available and $warm_cache MiB in that cache. Close other programs and check free -m."
        fi
      fi
    fi
    if [ "$JUDGE" = on ] && [ -n "$RAM_MB" ] && (( RAM_MB > 2048 && JUDGE_AVAILABLE > RAM_MB - 2048 )); then
      JUDGE_AVAILABLE=$((RAM_MB - 2048))
    fi
  fi
fi
[ "$JUDGE_RECHECK:$JUDGE" != 1:off ] || exit 0
# The node of this machine: on by default, with the trust point of its state sync read from statesync_rpc.
NODE_MODE=on; NODE_WHY=""
if [ "$NO_NODE" = 1 ]; then
  NODE_MODE=off; NODE_WHY="--no-node"
elif [ -z "$D_genesis_url" ] || [ -z "$D_seeds$D_persistent_peers" ]; then
  NODE_MODE=off; NODE_WHY="the declaration provides no genesis or bootstrap peers for this node"
fi
NODE_PIN_RECORDED=0
if [ -e "$ROOT_DIR/node-upgrade.json" ] || [ -e "$ROOT_DIR/node-pin.json" ] ||
   { [ -f "$ROOT_ENV" ] && grep -q '^DENDRA_NODE_GO_IMAGE=' "$ROOT_ENV"; }; then
  NODE_PIN_RECORDED=1
fi
if [ "$JUDGE_RECHECK" = 1 ] || [ "$UPDATE_REPLAY:$keep_judge" = 1:1 ]; then
  NODE_MODE="$(installed_setting "$ROOT_ENV" DENDRA_NODE_MODE)" || refuse "cannot read the installed node mode"
  case "$NODE_MODE" in on|off) ;; *) refuse "invalid installed node mode" ;; esac
fi
NODE_COMPOSE="$KITDIR/docker-compose.node.yml"
# Under WSL, install.ps1 forwards the node's port from Windows (DENDRA_WINDOWS_PORT_FORWARD, nat or mirrored) and asks
# the router itself: no UPnP request is made from Linux then. An external address it learned comes in
# DENDRA_EXTERNAL_ADDRESS, host:port, written for the node as its external_address.
WPF="${DENDRA_WINDOWS_PORT_FORWARD:-}"
EXT="${DENDRA_EXTERNAL_ADDRESS:-}"
# v1.0.0 replays the install without forwarding the Windows variables.
if [ -f "$DIR/$CHAIN/.kit-update.pending" ]; then
  [ -v DENDRA_WINDOWS_PORT_FORWARD ] || WPF="$(sed -n 's/^DENDRA_WINDOWS_PORT_FORWARD=//p' "$DIR/$CHAIN/.env")" ||
    refuse "cannot read the saved Windows forwarding mode"
  [ -v DENDRA_EXTERNAL_ADDRESS ] || EXT="$(sed -n 's/^DENDRA_EXTERNAL_ADDRESS=//p' "$DIR/$CHAIN/.env")" ||
    refuse "cannot read the saved external address"
fi
case "$WPF" in ''|nat|mirrored) ;; *) refuse "DENDRA_WINDOWS_PORT_FORWARD is '${WPF//[^A-Za-z0-9._-]/?}', not nat or mirrored" ;; esac
if [ -n "$EXT" ]; then
  [[ $EXT =~ ^([A-Za-z0-9.-]{1,253}|\[[0-9A-Fa-f:]{2,39}\]):([1-9][0-9]{0,4})$ ]] && [ "${BASH_REMATCH[2]}" -ge 1024 ] && [ "${BASH_REMATCH[2]}" -le 65535 ] \
    || refuse "DENDRA_EXTERNAL_ADDRESS is not host:port"
fi
LAN_PEERS="${DENDRA_LAN_PEERS:-}"
RELAYED="${DENDRA_P2P_RELAY:-off}"
case "$RELAYED" in on|off) ;; *) refuse "DENDRA_P2P_RELAY must be on or off" ;; esac
if [ -n "$LAN_PEERS" ]; then
  lan_chars='^[][a-f0-9:@.,]+$'
  [[ $LAN_PEERS =~ $lan_chars ]] || refuse "DENDRA_LAN_PEERS must name private routes by node ID"
fi
HOST_PORT="${DENDRA_P2P_PORT:-26656}"
WAN_PORT="${DENDRA_WAN_PORT:-$HOST_PORT}"
for port in "$HOST_PORT" "$WAN_PORT"; do
  [[ $port =~ ^[1-9][0-9]{0,4}$ ]] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ] || refuse "the node port must be between 1024 and 65535"
done
UPNP=on; UPNP_WHY=""
if [ "$NODE_MODE" = off ]; then
  UPNP=off; UPNP_WHY="no node on this machine"
elif [ "$NO_UPNP" = 1 ]; then
  UPNP=off; UPNP_WHY="--no-upnp: configure any router forwarding manually"
elif [ -n "$WPF" ]; then
  UPNP=off; UPNP_WHY="Windows manages the port ($WPF mode, install.ps1)"
elif grep -Eiq 'microsoft|wsl' "${DENDRA_PROC_VERSION:-/proc/version}" 2>/dev/null; then
  UPNP=off; UPNP_WHY="WSL was started directly. To make the node reachable, start from Windows with deploy/install.ps1."
fi

# Older installers passed an explicit model. Mainnet always applies the policy of this release.
GPU_VRAM=""
MODEL_REQUEST="$MODEL"
MODEL_TAG=""
model_tag(){
  awk -v model="$1" '
    $1 == "DENDRA_MODEL_PINS:" || $1 == "$$DENDRA_MODEL_PINS" { in_pins=1; next }
    in_pins && $1 == model && NF == 3 {print $2; exit}
    in_pins && NF != 3 {in_pins=0}
  '
}
saved_cards=""
if [ -e "$ROOT_ENV" ]; then
  saved_cards="$(sed -n 's/^DENDRA_SLOT_CARDS=//p' "$ROOT_ENV")" || refuse "cannot read the installed card list"
fi
if [ -z "$saved_cards" ] && { grep -q '^DENDRA_GPU_UUID=' "$ROOT_ENV" 2>/dev/null || compgen -G "$ROOT_DIR/gpu/[0-9]*/.env" >/dev/null; }; then
  refuse "the recorded card list is missing. Restore the card bindings before reinstalling"
fi
declare -A SLOT_MODELS=() SLOT_VRAM=()
SLOT_UUIDS=(""); SLOT_CARDS=""
inventory_unread=0; moving_shared=0; discover_cards=""; card_visit=0; present_slots=1; slot_readings=""
repair_layout=0
if [ "$UPDATE_REPLAY" = 1 ] && [ -d "$ROOT_DIR/.model-repair.pending" ]; then repair_layout=1; fi
if [ "$NETWORK:$NO_GPU:$repair_layout" = mainnet:0:0 ] && [ "$GPU_N" -gt 1 ] && [ -z "$saved_cards" ] && [[ -z $GPUS || $GPUS = all || $GPUS = *,* ]] && [ -f "$ROOT_ENV" ]; then
  moving_shared=1
fi
# The owner's yes to one miner per card, with one key and one stake for each (card-slots.sh::recorded_card_agreement).
cards_agreed=""
if [ "$NETWORK:$NO_GPU" = mainnet:0 ] && { [ -f "$ROOT_ENV" ] || [ -n "$GPUS" ] || [ "$GPU_N" -gt 1 ]; }; then
  source "$KITDIR/card-slots.sh" || fail "cannot read the card slot installer"
  if [ "$UPDATE_REPLAY" = 0 ] && [ "$GPUS" = all ]; then cards_agreed=all
  # A list is a yes to its own cards alone. The recorded list is what the kit writes in its own commands, and changes nothing.
  elif [ "$UPDATE_REPLAY" = 0 ] && [ -n "$GPUS" ] && [ "$GPUS" != "$saved_cards" ]; then cards_agreed=""
  elif [ ! -f "$ROOT_ENV" ] && [ "$GPU_N" -gt 1 ]; then cards_agreed=all
  else cards_agreed="$(recorded_card_agreement "$ROOT_ENV")" || refuse "the recorded choice of one miner per card is unreadable"; fi
fi
# Retry the same signed installer in the original layout before publishing any bindings.
# The historical updater treats a successful installer exit as a completed release.
shared_reason=""
[ "$NETWORK" != mainnet ] || shared_reason="${DENDRA_SHARED_LAYOUT_REASON:-}"
run_shared_installer(){
  local DENDRA_SHARED_LAYOUT_REASON="$1"
  export DENDRA_SHARED_LAYOUT_REASON
  if [ "$UPDATE_REPLAY" = 0 ] && [ /dev/fd/9 -ef "$ROOT_DIR/.kit-update.lock" ]; then
    # Carry the manual installer's lock without presenting it as an updater replay.
    bash "$KITDIR/install.sh" "${install_args[@]}" 6>&9 9>&-
  else
    bash "$KITDIR/install.sh" "${install_args[@]}"
  fi
}
card_refusal(){
  if [ -z "$saved_cards" ] && { [ "$moving_shared" = 1 ] || [ "$OWNER_SIGNS" = 1 ]; }; then
    say "Keeping the shared layout because $1."
    run_shared_installer "$1"
    exit "$?"
  fi
  refuse "$1"
}
# A card this miner was installed with is never lost in silence: the .env of the earlier run says on, and a host that
# lists no card now (a driver waiting for a reboot, a tool out of reach) would have the engine recreated on the CPU,
# where the miner serves no model. That is a refusal, as when Docker loses the card; --no-gpu alone removes the card.
PREV_GPU=""
[ ! -f "$ROOT_ENV" ] || PREV_GPU="$(sed -n 's/^DENDRA_GPU=//p' "$ROOT_ENV" | head -1 | tr -d '[:space:]')"
if [ "$PREV_GPU" = on ] && [ "$GPU_STATE" = none ] && [ "$NO_GPU" != 1 ]; then
  refuse "This installation needs a card (DENDRA_GPU=on). No card was found. A driver update may need a reboot. Check nvidia-smi -L. Use --no-gpu only to judge without a card. Nothing was changed."
fi
if [ -n "$saved_cards" ] && [ "$GPU_N" = 0 ]; then refuse "none of the installed NVIDIA cards can be read"; fi
if [ "$UPDATE_REPLAY:${DENDRA_CARD_VISIT:-}" = 1:1 ] && [ -z "$GPUS$saved_cards" ] && [ "$GPU_N" -lt 2 ]; then
  exit 0
fi
select_slots=0
if [ "$NETWORK:$NO_GPU" = mainnet:0 ] && [ "$GPU_N" -gt 1 ]; then select_slots=1; fi
[ -z "$GPUS" ] || select_slots=1
[ "$repair_layout" = 0 ] && [ -z "$shared_reason" ] || select_slots=0
[ -z "$saved_cards" ] || select_slots=1
if [ -n "$shared_reason" ] && [ -z "$saved_cards" ]; then
  moving_shared=0
  if [ -f "$ROOT_ENV" ]; then
    saved_owner="$(installed_setting "$ROOT_DIR/dendra-miner.conf" owner)" || refuse "the installed signing mode is unreadable"
    if [ -n "$saved_owner" ]; then
      [[ $saved_owner =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] && payout_check "$saved_owner" >/dev/null || refuse "the installed owner is unreadable"
      OWNER_SIGNS=1; OWNER="$saved_owner"
    fi
  fi
fi
replacement_record="$ROOT_DIR/.card-replacement"
if [ "$NETWORK" = mainnet ] && [ -e "$replacement_record" ]; then
  [[ -f $replacement_record && ! -L $replacement_record ]] || refuse "the pending card replacement is unreadable"
  recorded="$(cat -- "$replacement_record")" || refuse "cannot read the pending card replacement"
  [ -z "$REPLACE_CARD" ] || [ "$REPLACE_CARD" = "$recorded" ] || refuse "another card replacement is pending"
  REPLACE_CARD="$recorded"
fi
replacement_old=""; replacement_new=""
if [ -n "$REPLACE_CARD" ]; then
  [ "$NETWORK:$NO_GPU" = mainnet:0 ] && [ -n "$saved_cards" ] || refuse "--replace-card needs installed mainnet card slots"
  [[ $REPLACE_CARD =~ ^(GPU-[a-f0-9-]+),(GPU-[a-f0-9-]+)$ ]] || refuse "--replace-card takes the old and new NVIDIA UUID separated by a comma"
  replacement_old="${BASH_REMATCH[1]}"; replacement_new="${BASH_REMATCH[2]}"
  [[ $replacement_old != "$replacement_new" ]] || refuse "the two card UUIDs must differ"
fi
if [ "$select_slots" = 1 ]; then
  source "$KITDIR/card-slots.sh" || fail "cannot read the card slot installer"
  selection="$GPUS"
  if [ "$GPUS" = all ] || [ -z "$GPUS$saved_cards" ]; then discover_cards=all
  elif [ -f "$ROOT_ENV" ] && { [ -z "$GPUS" ] || [ "$GPUS" = "$saved_cards" ]; }; then
    discover_cards="$(installed_setting "$ROOT_ENV" DENDRA_SLOT_DISCOVERY)" || refuse "cannot read the card discovery setting"
    case "$discover_cards" in all) selection=all ;; "") ;; *) refuse "invalid card discovery setting" ;; esac
  fi
  if [ "$repair_layout" = 1 ]; then
    selection="$saved_cards"
    discover_cards="$(installed_setting "$ROOT_ENV" DENDRA_SLOT_DISCOVERY)" || refuse "cannot read the card discovery setting"
  fi
  if [ "$moving_shared" = 1 ]; then
    installed_owner="$(installed_setting "$ROOT_DIR/dendra-miner.conf" owner)" || card_refusal "the signing mode is unreadable"
    [ -z "$installed_owner" ] && [ "$OWNER_SIGNS" = 0 ] || card_refusal "its owner signs registrations"
    [ -n "$(installed_setting "$ROOT_ENV" DENDRA_MINER_ID)" ] || refuse "its existing identity could not be read"
    if [ "$cards_agreed" != all ] && { [ "$UPDATE_REPLAY" = 1 ] || [ -z "$GPUS" ]; }; then
      card_refusal "one miner for each card needs your yes"
    fi
  fi
  if [ "$discover_cards" = all ] && [[ -n $saved_cards && $saved_cards != *,* ]] && [ "$OWNER_SIGNS" = 1 ]; then
    selection="$saved_cards"
  fi
  bindings="$saved_cards"
  if [ -n "$REPLACE_CARD" ]; then
    rows="$(kit_card_memory "$gl" partial)" || refuse "cannot verify the replacement inventory"
    if awk -v card="$replacement_old" '$2==card {found=1} END{exit !found}' <<< "$rows"; then
      refuse "card $replacement_old is still present"
    fi
    awk -v card="$replacement_new" '$2==card && $3~/^[0-9]+$/ {found=1} END{exit !found}' <<< "$rows" ||
      refuse "the replacement card has no verified memory reading"
    slot=0
    IFS=, read -ra previous <<< "$saved_cards"
    for card in "${previous[@]}"; do
      if [ "$card" = "$replacement_old" ] || [ "$card" = "$replacement_new" ]; then
        project=dendra-miner-mainnet; [ "$slot" = 0 ] || project="$project-g$slot"
        engine="$(card_engine "$project")" || refuse "cannot identify the old card's work engine"
        if [ -n "$engine" ]; then
          listing="$(kit_card_list timeout 15 docker exec "$engine" nvidia-smi)" || refuse "cannot verify the old card in its running engine"
          if grep -Fq "(UUID: $replacement_old)" <<< "$listing"; then refuse "card $replacement_old is still present in its work engine"; fi
        fi
        break
      fi
      slot=$((slot + 1))
    done
    if [[ ",$saved_cards," == *",$replacement_old,"* ]]; then
      [[ ",$saved_cards," != *",$replacement_new,"* ]] || refuse "the replacement card already has a slot"
      bindings=",${saved_cards},"
      bindings="${bindings/,$replacement_old,/,$replacement_new,}"
      bindings="${bindings:1:-1}"
    elif [ ! -f "$replacement_record" ] || [[ ",$saved_cards," != *",$replacement_new,"* ]]; then
      refuse "the old card has no recorded slot"
    fi
    [ "$selection" != "$saved_cards" ] || selection="$bindings"
  fi
  if [ "$UPDATE_REPLAY:$discover_cards:$cards_agreed" = 0:all:all ] && [ -n "$saved_cards" ] && [ -z "$REPLACE_CARD" ] && [ "$GPUS" != all ] &&
     rows="$(kit_card_memory "$gl" partial 2>/dev/null)"; then
    hold_card_exchange "$ROOT_DIR" "$saved_cards" "$rows" typed
  fi
  card_visit_due=0
  select_card_slots "$bindings" "$selection" "$gl"
  if [ -n "$replacement_new" ]; then
    kit_model_info "${SLOT_MODELS[$replacement_new]}" >/dev/null || refuse "the replacement cannot serve a work model"
  fi
  if [ "$UPDATE_REPLAY:${DENDRA_CARD_VISIT:-}" = 1:1 ] && [ "$slot_readings" != "${DENDRA_CARD_INVENTORY:-}" ]; then
    card_refusal "the NVIDIA inventory changed during the daily check"
  fi
  if [ -n "$saved_cards" ] && { [ "$inventory_unread" = 1 ] || [ "$gl" = "No devices were found" ]; }; then GPU_STATE=seen; fi
  present_slots=0
  for slot in "${!SLOT_UUIDS[@]}"; do
    card="${SLOT_UUIDS[slot]}"
    [ -n "$card" ] || continue
    if [ "${SLOT_MODELS[$card]}" = absent ]; then
      slotdir="$ROOT_DIR"; [ "$slot" = 0 ] || slotdir="$ROOT_DIR/gpu/$slot"
      if [ -f "$slotdir/.env" ]; then
        [ "$(installed_setting "$slotdir/.env" DENDRA_GPU_UUID)" = "$card" ] || refuse "slot $slot has a different card binding"
      fi
    fi
    if [ "$slot" != 0 ]; then
      [ ! -L "$ROOT_DIR/gpu" ] && [ ! -L "$ROOT_DIR/gpu/$slot" ] || card_refusal "the directory of card slot $slot is a symbolic link"
    fi
    [ "${SLOT_MODELS[$card]}" = absent ] || present_slots=$((present_slots + 1))
  done
  if [ "${#SLOT_UUIDS[@]}" -gt 1 ] && [ -f "$ROOT_ENV" ]; then
    installed_owner="$(installed_setting "$ROOT_DIR/dendra-miner.conf" owner)" || refuse "cannot read the installed miner's signing mode"
    [ -z "$installed_owner" ] || card_refusal "the installed miner uses a signing owner"
  fi
  if [ "$UPDATE_REPLAY:${DENDRA_CARD_VISIT:-}" = 1:1 ] && [ "$moving_shared" = 0 ]; then card_visit=1; fi
fi
CPU_JUDGE=0
if [ -z "$SLOT_CARDS" ] && [ "$GPU_N" -gt 0 ]; then
  GPU_VRAM="$(kit_card_vram "$gl")" || GPU_VRAM=""
fi
if [ -z "$SLOT_CARDS" ] && [ "$GPU_STATE" != seen ] && [ "$JUDGE" = on ]; then
  CPU_JUDGE=1
  MODEL="$(awk -F'"' '/^      DENDRA_JUDGE_PIN: / {split($2,p," "); print p[1]}' "$KITDIR/docker-compose.yml")"
  [[ $MODEL =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ ]] || refuse "the signed kit names no CPU judge model"
  [ -r "$KITDIR/docker-compose.cpu.yml" ] || refuse "the CPU judge compose file is missing"
elif [ -z "$SLOT_CARDS" ]; then
  [ -n "$GPU_VRAM" ] && MODEL="$(kit_model_for_vram "$GPU_VRAM")" || MODEL=""
fi

# --- the image, pinned by digest ------------------------------------------------------------------------------------
# image_form <reference> <where it comes from>: a name and a full digest, never a tag, never a rehearsal reference.
image_form(){
  case "$1" in rehearsal-not-pushed/*) refuse "the image $1 was never pushed (a rehearsal reference)" ;; esac
  [[ $1 =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] || refuse "the image $1 ($2) is not <ref>@sha256:<64 lowercase hex>: a tag is not a pin"
}
if [ -n "$IMAGE" ]; then
  refuse "--image is refused on the mainnet: its image is the one the release signs (miner-go-image.txt), read at --yes"
fi
IMAGE_FROM=release
# The volumes are named by the network, not by the chain id: another chain id under the same network name in
# this directory would open the same keyring with another passphrase.
for other in "$DIR"/*/.env; do
  [ -f "$other" ] || continue
  [ "${other%/.env}" != "$ROOT_DIR" ] || continue
  if [ "$(sed -n 's/^DENDRA_NETWORK=//p' "$other" | head -1 | tr -d '\r[:space:]')" = "$NETWORK" ]; then
    refuse "network $NETWORK is already installed for another chain id in ${other%/.env}: its volumes are named by the network and would be shared"
  fi
done

disk_available_bytes(){
  local reading bytes
  reading="$(LC_ALL=C df -B1 --output=avail -- "$1" 2>/dev/null)" || return 1
  bytes="$(awk 'NR == 2 && NF == 1 { print $1 } END { if (NR != 2) exit 1 }' <<< "$reading")" || return 1
  [[ $bytes =~ ^(0|[1-9][0-9]{0,17})$ ]] || return 1
  printf '%s\n' "$bytes"
}

# The hardware reader measures the Windows drive through one directory of it, never the whole drive.
wsl_disk_probe(){
  local probe="$1/Windows/Fonts"
  [ -d "$probe" ] || { probe="$1/.dendra-wsl-disk-probe"; mkdir -p "$probe" 2>/dev/null || return 0; }
  printf 'DENDRA_WSL_DISK_PROBE=%s\n' "$probe"
}

# WSL exposes a Windows drive as drvfs or as 9p with the drvfs attach name.
windows_drive_mount(){
  local path="$1" row fs source options drive
  [ -d "$path" ] && row="$(findmnt -rn -M "$path" -o FSTYPE,SOURCE,OPTIONS 2>/dev/null)" &&
    [[ $row != *$'\n'* ]] && read -r fs source options <<< "$row" || return 1
  case "$fs" in
    drvfs) ;;
    9p) [[ ",$options," == *,aname=drvfs[\;,]* ]] || return 1 ;;
    *) return 1 ;;
  esac
  drive="${path:5:1}"
  [[ $path != /mnt/[a-zA-Z] || ${source,,} == "${drive,,}:"* ]]
}

disk_setting(){
  local explicit="$2"
  if [ -n "$explicit" ]; then printf '%s\n' "$explicit"
  elif [ -f "$ROOT_ENV" ]; then installed_setting "$ROOT_ENV" "$1"; fi
}

# A private Docker directory can be unsearchable to a member of the docker group.
# In that case the kernel mount table still identifies the filesystem at a known local path.
disk_probe_path(){
  python3 - "$1" "$2" <<'PY'
import os
import re
import sys

path, root = map(os.path.normpath, sys.argv[1:])
try:
    if os.path.isdir(path):
        print(path)
        sys.exit(0)
    if os.path.commonpath([path, root]) != root:
        sys.exit(1)
    # A new local volume inherits its closest existing parent. Never cross a mount
    # to obtain a reading from an accessible, but unrelated, parent directory.
    floor = root
    with open("/proc/self/mountinfo") as mounts:
        for line in mounts:
            target = re.sub(r"\\([0-7]{3})", lambda m: chr(int(m[1], 8)), line.split()[4])
            if len(target) > len(floor) and os.path.commonpath([path, target]) == target:
                floor = target
    while not os.path.isdir(path):
        if path == floor or os.path.lexists(path):
            sys.exit(1)
        path = os.path.dirname(path)
    print(path)
except (OSError, ValueError, IndexError):
    sys.exit(1)
PY
}

# These arrays belong to check_mainnet_disk. device is the result of the last probe.
measure_disk(){
  local path="$1" label="$2" bytes
  DISK_PATH="$label"
  device="$(stat -Lc '%d' -- "$path" 2>/dev/null)" && [[ $device =~ ^[0-9]+$ ]] || return 1
  bytes="$(disk_available_bytes "$path")" || return 1
  if [[ ! -v available[$device] || $bytes -lt ${available[$device]:-0} ]]; then
    available[$device]="$bytes"; labels[$device]="$label"
  fi
}

# Resolve both plugin roots from the effective configuration of the running daemon.
containerd_paths(){
  local driver="$1" docker_root="$2" pids pid paths found=""
  pids="$(pgrep -x containerd 2>/dev/null)" || return 1
  if [[ $pids =~ ^[0-9]+$ ]]; then
    containerd_process_paths "$driver" "$pids" ""
    return
  fi
  # A Docker-managed daemon stores its data below the Docker root, even when
  # another containerd daemon is running on the host.
  while IFS= read -r pid; do
    [[ $pid =~ ^[0-9]+$ ]] || return 1
    if paths="$(containerd_process_paths "$driver" "$pid" "${docker_root%/}/containerd/daemon")"; then
      [ -z "$found" ] || return 1
      found="$paths"
    fi
  done <<< "$pids"
  [ -n "$found" ] || return 1
  printf '%s\n' "$found"
}

containerd_process_paths(){
  local driver="$1" pid="$2" managed_root="$3" arg config=/etc/containerd/config.toml root="" dump
  local -a args=()
  mapfile -d '' -t args < "/proc/$pid/cmdline" 2>/dev/null && [ "${#args[@]}" -gt 0 ] || return 1
  set -- "${args[@]:1}"
  while [ "$#" -gt 0 ]; do
    arg="$1"; shift
    case "$arg" in
      --config|-c|--root|-r) [ "$#" -gt 0 ] || return 1; arg="$arg=$1"; shift ;;
    esac
    case "$arg" in
      --config=*|-c=*) config="${arg#*=}" ;;
      --root=*|-r=*) root="${arg#*=}" ;;
    esac
  done
  [[ $config == /* ]] || return 1
  [[ -z $managed_root || $config == */containerd/containerd.toml ]] || return 1
  if [ "$config" != /etc/containerd/config.toml ] || [ -e "$config" ]; then [ -r "$config" ] || return 1; fi
  dump="$(containerd --config "$config" config dump 2>/dev/null)" || return 1
  # containerd emits normalized TOML. Both v1 and v2 quote the plugin table name.
  python3 -c '
import os, re, sys
driver, root, override, managed_root = sys.argv[1:]
config = sys.stdin.read()
def setting(section, key):
    match = re.search(r"(?m)^\s*" + key + r"""\s*=\s*(["\x27])([^"\x27\\\n]*)\1\s*$""", section)
    if match is None:
        sys.exit(1)
    return match[2]
root = root or setting(config.split("[", 1)[0], "root")
if managed_root and os.path.normpath(root) != managed_root:
    sys.exit(1)
root = override or root
plugin = "io.containerd.snapshotter.v1." + driver
match = re.search(r"""(?m)^\s*\[plugins\.(["\x27])""" + re.escape(plugin) + r"""\1\][ \t]*$([^\[]*)""", config)
proxy = r"""(?m)^\s*\[proxy_plugins\.(?:["\x27])?""" + re.escape(driver) + r"""(?:["\x27])?\]"""
if not match or re.search(proxy, config):
    sys.exit(1)
snapshot = setting(match[2], "root_path") or os.path.join(root, plugin)
if not all(os.path.isabs(p) and "\n" not in p for p in (root, snapshot)):
    sys.exit(1)
print(root)
print(snapshot)
' "$driver" "$root" "$CONTAINERD_ROOT" "$managed_root" <<< "$dump"
}

read_windows_drive(){ # <the setting that names the drive>
  WSL_DISK_PATH="$(disk_setting "$1" "${!1:-}")" || return 1
  WSL_DISK_PATH="${WSL_DISK_PATH:-/mnt/c}"
  DISK_PATH="$root and its Windows drive $WSL_DISK_PATH (set $1 to name another)"
  [[ $WSL_DISK_PATH =~ ^/[A-Za-z0-9._/-]+$ ]] || return 1
  windows_drive_mount "$WSL_DISK_PATH" || return 1
  WSL_DISK_BYTES="$(disk_available_bytes "$WSL_DISK_PATH")" || return 1
}

desktop_virtual_disk_bytes(){
  local wsl reading kib
  wsl="$(command -v wsl.exe)" || wsl=/mnt/c/Windows/System32/wsl.exe
  # Read the data root in the daemon's mount namespace without pulling an image.
  reading="$(timeout 15 "$wsl" --distribution docker-desktop --user root --exec sh -c '
    set -- "$(pidof dockerd)" "$1"
    case "$1" in ""|*[!0-9]*) exit 1 ;; esac
    LC_ALL=C df -Pk -- "/proc/$1/root$2"
  ' sh "$1" 2>/dev/null)" || return 1
  kib="$(awk 'NR == 2 && NF >= 6 { print $4 } END { if (NR != 2) exit 1 }' <<< "$reading")" || return 1
  [[ $kib =~ ^(0|[1-9][0-9]{0,14})$ ]] || return 1
  printf '%s\n' "$((kib * 1024))"
}

read_mainnet_disk(){
  local system kernel endpoint backend status driver roots image_root snapshot path store parent inside label
  DISK_PATH="Docker's data root (host type unknown)"
  kernel="$(cat "${DENDRA_PROC_VERSION:-/proc/version}" 2>/dev/null)" && [ -n "$kernel" ] || return 1
  DISK_PATH="Docker's data root"
  endpoint="${DOCKER_HOST:-}"
  if [ -z "$endpoint" ] || [ -n "${DOCKER_CONTEXT:-}" ]; then
    endpoint="$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null)" || return 1
  fi
  [[ $endpoint == unix:///* && $endpoint != *$'\n'* ]] || return 1
  root="$(docker info --format '{{.DockerRootDir}}' 2>/dev/null)" || return 1
  [[ $root == /* && $root != *$'\n'* ]] || return 1
  DISK_PATH="$root"
  docker_endpoint="$endpoint"
  # Docker Desktop keeps its data root, images and volumes in a virtual disk on a Windows drive (C:, or the one
  # DENDRA_DOCKER_DESKTOP_MOUNT names).
  # The distribution can be on another drive. The settings an earlier release reads are kept for a return to it.
  system="$(docker info --format '{{.OperatingSystem}}' 2>/dev/null)" && [ -n "$system" ] || return 1
  if [[ $system == "Docker Desktop"* ]] && [[ ${kernel,,} =~ microsoft|wsl ]]; then
    CONTAINERD_ROOT="$(disk_setting DENDRA_CONTAINERD_ROOT "${DENDRA_CONTAINERD_ROOT:-}")" || return 1
    SNAPSHOTTER_ROOT="$(disk_setting DENDRA_CONTAINERD_SNAPSHOTTER_ROOT "${DENDRA_CONTAINERD_SNAPSHOTTER_ROOT:-}")" || return 1
    WSL_HOST_MOUNT="$(disk_setting DENDRA_WSL_HOST_MOUNT "${DENDRA_WSL_HOST_MOUNT:-}")" || return 1
    for path in "$CONTAINERD_ROOT" "$SNAPSHOTTER_ROOT" "$WSL_HOST_MOUNT"; do
      [[ -z $path || $path =~ ^/[A-Za-z0-9._/-]+$ ]] || return 1
    done
    read_windows_drive DENDRA_DOCKER_DESKTOP_MOUNT || return 1
    DOCKER_DESKTOP_MOUNT="$WSL_DISK_PATH"
    measure_disk "$WSL_DISK_PATH" "the Windows drive $WSL_DISK_PATH (Docker Desktop)" || return 1
    # The virtual disk can be full while its drive has space. An unread one leaves the drive's reading alone.
    if inside="$(desktop_virtual_disk_bytes "$root")" && [ "$inside" -lt "${available[$device]}" ]; then
      available[$device]="$inside"
      labels[$device]="Docker Desktop's virtual disk"
    fi
    root_device="$device"; docker_desktop=1
    return 0
  fi
  measure_disk "$root" "$root" || return 1
  root_device="$device"

  DISK_PATH="Docker's image store (backend unknown)"
  status="$(docker info --format '{{json .DriverStatus}}' 2>/dev/null)" || return 1
  backend="$(python3 -c '
import json
import sys
rows = json.load(sys.stdin)
if rows is None:
    rows = []
if not isinstance(rows, list) or not all(isinstance(row, list) and len(row) == 2 and
    all(isinstance(value, str) for value in row) for row in rows):
    sys.exit(1)
types = [value for key, value in rows if key == "driver-type"]
if len(types) > 1 or (types and types[0] != "io.containerd.snapshotter.v1"):
    sys.exit(1)
print("containerd" if types else "classic")
' <<< "$status" 2>/dev/null)" || return 1
  if [ "$backend" = containerd ]; then
    DISK_PATH="Docker's containerd image store (set DENDRA_CONTAINERD_ROOT to its local root if it cannot be discovered)"
    CONTAINERD_ROOT="$(disk_setting DENDRA_CONTAINERD_ROOT "${DENDRA_CONTAINERD_ROOT:-}")" || return 1
    [[ -z "$CONTAINERD_ROOT" || $CONTAINERD_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || return 1
    driver="$(docker info --format '{{.Driver}}' 2>/dev/null)" || return 1
    case "$driver" in native|overlayfs|btrfs|erofs|zfs) ;; *) DISK_PATH="the backing store of containerd snapshotter $driver"; return 1 ;; esac
    SNAPSHOTTER_ROOT="$(disk_setting DENDRA_CONTAINERD_SNAPSHOTTER_ROOT "${DENDRA_CONTAINERD_SNAPSHOTTER_ROOT:-}")" || return 1
    [[ -z "$SNAPSHOTTER_ROOT" || $SNAPSHOTTER_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || return 1
    if [ -n "$CONTAINERD_ROOT" ] && [ -n "$SNAPSHOTTER_ROOT" ]; then
      image_root="$CONTAINERD_ROOT"; snapshot="$SNAPSHOTTER_ROOT"
    else
      DISK_PATH="the containerd content and snapshotter roots (set DENDRA_CONTAINERD_ROOT and DENDRA_CONTAINERD_SNAPSHOTTER_ROOT if discovery is unavailable)"
      roots="$(containerd_paths "$driver" "$root")" || return 1
      image_root="${roots%$'\n'*}"; snapshot="${SNAPSHOTTER_ROOT:-${roots#*$'\n'}}"
    fi
    for store in "$image_root" "$image_root/io.containerd.content.v1.content" "$image_root/io.containerd.content.v1.content/ingest" \
                 "$image_root/io.containerd.content.v1.content/blobs/sha256" "$snapshot" "$snapshot/snapshots"; do
      # DISK_PATH is what a failed measure says; it names the settings that override discovery, as the discovery
      # failure above does. The label of a measured store stays free of the hint.
      DISK_PATH="Docker's containerd image store at $store (set DENDRA_CONTAINERD_ROOT and DENDRA_CONTAINERD_SNAPSHOTTER_ROOT if it cannot be measured)"
      label="Docker's containerd image store at $store"
      parent="$image_root"
      # A snapshotter root inside the containerd root (the default, /var/lib/containerd/io.containerd.snapshotter.v1.*)
      # is probed from that root: Docker 29 keeps /var/lib/containerd at 0700 root, so a member of the docker group
      # cannot see the snapshotter's own directory, and the probe climbs to the containerd root, never across a mount.
      if [[ $store == "$snapshot" || $store == "$snapshot/snapshots" ]] && [[ $snapshot != "$image_root"/* ]]; then
        parent="$snapshot"
      fi
      path="$(disk_probe_path "$store" "$parent")" || return 1
      measure_disk "$path" "$label" || return 1
      image_disks[$device]=1
    done
  fi
  DISK_PATH="$root"
  if [[ ${kernel,,} =~ microsoft|wsl ]]; then
    read_windows_drive DENDRA_WSL_HOST_MOUNT || return 1
    WSL_HOST_MOUNT="$WSL_DISK_PATH"
  fi
}

# Check only the manifests and the sizes of their pinned blobs, and print those sizes added up in bytes. The model-init
# services still verify the weights.
# Inspect the named local volume directly when possible, or read it through the local Engine archive API.
cached_model_store(){
  local scope="$1" service="$2" model="$3"
  python3 - "$KITDIR/docker-compose.yml" "$KITDIR" "$scope" "$service" "$model" "$CPU_JUDGE" "$docker_endpoint" <<'PY' 2>/dev/null
import base64
import http.client
import json
import re
import socket
import stat
import tarfile
import subprocess
import urllib.parse
import sys
from pathlib import Path

def docker(*args):
    return subprocess.check_output(["docker", *args], stderr=subprocess.DEVNULL, timeout=5)

def main():
    compose, kit, scope, service, model, cpu, endpoint = sys.argv[1:]
    text = Path(compose).read_text()

    def field(name):
        return re.findall(r'^      ' + name + r': "([^"\n]+)"$', text, re.M)[0].split()

    tags = {}
    if service == "ollama":
        pin = re.search(r"^        " + re.escape(model) + r" (\S+) [0-9a-f]{64}$", text, re.M)[1]
        digests = re.search(r"^        " + re.escape(pin) + r" ((?:[0-9a-f]{64} ?)+)$", text, re.M)[1].split()
        tags.update({model: digests, pin: digests})
        volume = f"dendra-{scope}-ollama-models"
    else:
        identity, pin, _ = field("DENDRA_JUDGE_PIN")
        digests = field("DENDRA_JUDGE_MANIFEST")
        tags.update({identity: digests, pin: digests})
        volume = f"dendra-{scope}-ollama-judge-models"
    if service == "ollama" or cpu == "1":
        tag, _ = field("DENDRA_EMBED_PIN")
        tags[tag] = field("DENDRA_EMBED_MANIFEST")

    store, = json.loads(docker("volume", "inspect", volume))
    mount = Path(store["Mountpoint"])
    if store["Name"] != volume or store["Driver"] != "local" or not mount.is_absolute():
        return False

    def verify(read, size):
        held = {}
        for tag, digests in tags.items():
            if not re.fullmatch(r"(?:[\w.-]+/)?[\w.-]+(?::[\w.-]+)?", tag, re.ASCII):
                return False
            name, _, version = tag.partition(":")
            family = name if "/" in name else "library/" + name
            manifest = json.loads(read(f"models/manifests/registry.ollama.ai/{family}/{version or 'latest'}"))
            blobs = {}
            for entry in [manifest["config"], *manifest["layers"]]:
                digest, length = entry["digest"], entry["size"]
                if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest) or type(length) is not int or length <= 0:
                    return False
                if blobs.setdefault(digest, length) != length:
                    return False
            if set(blobs) != {"sha256:" + digest for digest in digests}:
                return False
            if any(size("models/blobs/" + digest.replace(":", "-")) != length for digest, length in blobs.items()):
                return False
            held.update(blobs)
        return sum(held.values())

    def local_path(path):
        root = mount.resolve(strict=True)
        candidate = root / path
        if candidate.resolve(strict=True) != candidate:
            raise ValueError("the model path follows a symbolic link")
        return candidate

    def read(path):
        with local_path(path).open("rb") as source:
            return source.read(262145)

    def size(path):
        file = local_path(path).lstat()
        return file.st_size if stat.S_ISREG(file.st_mode) else 0

    if not store.get("Options"):
        try:
            return verify(read, size)
        except (PermissionError, FileNotFoundError):
            pass

    filters = ["--filter", f"label=com.docker.compose.project=dendra-miner-{scope}",
               "--filter", f"label=com.docker.compose.project.working_dir={kit}",
               "--filter", f"label=com.docker.compose.service={service}"]
    running = docker("ps", "-q", *filters).decode().splitlines()
    container, = running or docker("ps", "-aq", *filters).decode().splitlines()
    if not re.fullmatch(r"[a-f0-9]{12,64}", container):
        return False
    target = "/ollama/.ollama"
    mounts = json.loads(docker("inspect", "--format", "{{json .Mounts}}", container))
    if not any(row["Type"] == "volume" and row["Name"] == volume and row["Destination"] == target for row in mounts):
        return False
    if any(row["Destination"].startswith(target + "/") for row in mounts):
        return False

    if running:
        def in_engine(path, *command):
            return docker("exec", container, "sh", "-c",
                          'path="$1"; shift; [ "$(readlink -f -- "$path")" = "$path" ] && [ -f "$path" ] && "$@" "$path"',
                          "model-store", f"{target}/{path}", *command)
        return verify(lambda path: in_engine(path, "head", "-c", "262145", "--"),
                      lambda path: int(in_engine(path, "stat", "-c", "%s", "--")))

    # The Engine archive API reads a stopped container's volumes too. HEAD
    # returns the file size without transferring a model layer or starting it.
    checked_dirs = set()

    def archive(method, path):
        conn = http.client.HTTPConnection("localhost", timeout=5)
        with socket.socket(socket.AF_UNIX) as sock:
            sock.settimeout(5)
            sock.connect(endpoint[len("unix://"):])
            conn.sock = sock
            query = urllib.parse.urlencode({"path": f"{target}/{path}"})
            conn.request(method, f"/containers/{container}/archive?{query}")
            with conn.getresponse() as res:
                if res.status != 200:
                    raise ValueError("the engine could not read the cache")
                info = json.loads(base64.b64decode(res.headers["X-Docker-Container-Path-Stat"], validate=True))
                if info["linkTarget"] or info["name"] != Path(path).name:
                    raise ValueError("unexpected path in the model volume")
                if method == "HEAD":
                    return info
                if not 0 < info["size"] <= 262144:
                    raise ValueError("invalid manifest size")
                with tarfile.open(fileobj=res, mode="r|") as files:
                    entry = files.next()
                    if not entry or not entry.isfile() or entry.name != info["name"] or entry.size != info["size"]:
                        raise ValueError("invalid manifest archive")
                    return files.extractfile(entry).read()

    def file_info(path):
        for parent in reversed(Path(path).parents):
            if parent == Path(".") or parent in checked_dirs:
                continue
            if not archive("HEAD", str(parent))["mode"] & (1 << 31):
                raise ValueError("the model path is not a directory")
            checked_dirs.add(parent)
        info = archive("HEAD", path)
        if info["mode"] & 0xfff80000:
            raise ValueError("the model path is not a regular file")
        return info

    def manifest(path):
        file_info(path)
        return archive("GET", path)

    return verify(manifest, lambda path: file_info(path)["size"])

try:
    held = main()
    if not held:
        sys.exit(1)
    print(held)
except (OSError, ValueError, TypeError, KeyError, IndexError, AttributeError, subprocess.SubprocessError, http.client.HTTPException, tarfile.TarError):
    sys.exit(1)
PY
}

# A local bind volume may be unmounted while its service is stopped. Docker's
# device option then identifies the source that the next Compose run will mount.
volume_disk(){
  local name="$1" path metadata
  DISK_PATH="Docker volume $name"
  if [ "$docker_desktop" = 1 ]; then
    # A plain volume is inside Docker Desktop's disk. One with options can be anywhere: it has no reading here.
    if grep -Fxq "$name" <<< "$volumes"; then
      docker volume inspect "$name" 2>/dev/null | python3 -c '
import json, sys
volume, = json.load(sys.stdin)
sys.exit(volume["Name"] != sys.argv[1] or volume["Driver"] != "local" or bool(volume.get("Options")))
' "$name" 2>/dev/null || return 1
    fi
    device="$root_device"
    return 0
  fi
  if grep -Fxq "$name" <<< "$volumes"; then
    metadata="$(docker volume inspect "$name" 2>/dev/null)" || return 1
    path="$(python3 -c '
import json, os, re, stat, sys
volume, = json.load(sys.stdin)
mount = volume["Mountpoint"]
if volume["Name"] != sys.argv[1] or not os.path.isabs(mount):
    sys.exit(1)
options = volume.get("Options") or {}
local = volume["Driver"] == "local"
if options or not local:
    # A running volume can be a network mount or a bind. A stopped local bind
    # retains its source in the volume options even when the mount disappears.
    with open("/proc/self/mountinfo") as table:
        mounted_device = None
        for line in table:
            fields = line.split()
            target = re.sub(r"\\([0-7]{3})", lambda m: chr(int(m[1], 8)), fields[4])
            if target == mount:
                mounted_device = fields[2]
    if mounted_device is None or not os.path.isdir(mount):
        if not local or options.get("type") not in ("none", "") or not {"bind", "rbind"}.intersection(options.get("o", "").split(",")):
            sys.exit(1)
        mount = options["device"]
        if not os.path.isabs(mount) or not os.path.isdir(mount):
            sys.exit(1)
        if mounted_device is not None:
            dev = os.stat(mount).st_dev
            if mounted_device != f"{os.major(dev)}:{os.minor(dev)}":
                sys.exit(1)
else:
    try:
        if not stat.S_ISDIR(os.stat(mount).st_mode):
            sys.exit(1)
    except PermissionError:
        # The named local volume exists under the daemon-private volumes directory.
        # disk_probe_path uses the visible mount table to locate its filesystem.
        pass
if "\n" in mount:
    sys.exit(1)
print(mount)
' "$name" <<< "$metadata" 2>/dev/null)" || return 1
  else
    path="$root/volumes/$name/_data"
  fi
  DISK_PATH="Docker volume $name at $path"
  path="$(disk_probe_path "$path" "$root")" || return 1
  measure_disk "$path" "$path ($name)" || return 1
}

disk_unknown(){
  [ "$YES" != 1 ] || refuse "free disk under $DISK_PATH could not be measured (?)"
  say "  free disk        ? under $DISK_PATH. Applying this plan requires a disk reading"
}

node_disk_reserve(){
  local path=cmd/dendra-miner/internal/modelfetch/blob.go
  local rules="$REPO/chain/$path"
  [ -r "$rules" ] || rules="$REPO/chain/$path"
  awk '
    $1 == "const" && $2 == "modelDiskReserveGiB" {
      count++
      if (NF == 4 && $3 == "=" && $4 ~ /^[1-9][0-9]?[0-9]?$/) reserve=$4
    }
    END { if (count != 1 || !reserve) exit 1; print reserve }
  ' "$rules" 2>/dev/null
}

write_model_disk(){
  local work_node_disk="${WORK_NODE_DISKS[$1]:-separate}"
  [ "$CPU_JUDGE" = 0 ] || work_node_disk="$JUDGE_NODE_DISK"
  printf 'services:\n  model-init:\n    environment:\n      DENDRA_MODEL_NODE_DISK: %s\n  judge-model-init:\n    environment:\n      DENDRA_MODEL_NODE_DISK: %s\n' \
    "$work_node_disk" "$JUDGE_NODE_DISK" |
    put_file "$CHAINDIR/.model-disk.yml" 0600 || fail "cannot record which model volumes share the local node disk"
}

check_mainnet_disk(){
  local gib=$((1024 ** 3)) models=() model class card explicit slot scope
  local node_reserve=0
  WORK_NODE_DISKS=(); JUDGE_NODE_DISK=separate
  MIN_DISK_GB="$(disk_setting DENDRA_MIN_DISK_GB "${DENDRA_MIN_DISK_GB:-}")" ||
    refuse "the saved disk floors could not be read (?)"
  for explicit in "$MIN_DISK_GB" "$MIN_DISK_GB_JUDGE"; do
    [[ -z "$explicit" || $explicit =~ ^[1-9][0-9]{0,8}$ ]] || refuse "the disk floors must be positive whole numbers of GiB"
  done
  if [ "$JUDGE" = on ]; then explicit="$MIN_DISK_GB_JUDGE"; else explicit="$MIN_DISK_GB"; fi
  # The host installer's floor includes one entry-level work model. Budget by card class for larger models, and
  # reserve each additional slot's model separately because each slot pulls into its own volume.
  if [ -n "$SLOT_CARDS" ]; then
    for slot in "${!SLOT_UUIDS[@]}"; do
      card="${SLOT_UUIDS[slot]}"
      [ "${SLOT_MODELS[$card]}" = absent ] || models[slot]="${SLOT_MODELS[$card]}"
    done
  elif [ "$GPU_STATE" = seen ] && [ -n "$MODEL" ] && [ "$MODEL" != auto ]; then
    models=("$MODEL")
  fi
  local root device root_device node_device docker_endpoint volumes default_floor=12 docker_desktop=0
  local -A available=() labels=() required=() image_disks=()
  local -a stores=() costs=() services=() scopes=() tags=() model_devices=() work_slots=()
  if ! read_mainnet_disk; then
    disk_unknown; return
  fi
  volumes="$(docker volume ls -q)" || { DISK_PATH="Docker's volumes (cannot list the Docker volumes)"; disk_unknown; return; }
  # The first 8 GiB work model is included in the 12 GiB entry-level kit budget.
  required[$root_device]=12
  if [ "${#models[@]}" -gt 0 ]; then required[$root_device]=4; fi
  if [ "$JUDGE" = on ]; then
    default_floor=32
    stores+=("dendra-$NETWORK-ollama-judge-models"); costs+=(20)
    services+=(ollama-cpu); scopes+=("$NETWORK"); tags+=("$MODEL")
  fi
  for slot in "${!models[@]}"; do
    model="${models[$slot]}"
    class="$(kit_model_disk "$model")" || refuse "No disk budget was found for $model. Restore the signed kit and retry."
    scope="$NETWORK"
    [ "$slot" = 0 ] || scope="$scope-g$slot"
    stores+=("dendra-$scope-ollama-models"); costs+=("$class")
    services+=(ollama); scopes+=("$scope"); tags+=("$model")
    work_slots[${#stores[@]}-1]="$slot"
  done
  if [ -n "$explicit" ] && (( explicit > default_floor )); then
    required[$root_device]=$((required[$root_device] + explicit - default_floor))
  fi
  for device in "${!image_disks[@]}"; do
    [ "$device" = "$root_device" ] || required[$device]=12
  done
  local shared_models=1
  for slot in "${!stores[@]}"; do
    volume_disk "${stores[$slot]}" || { disk_unknown; return; }
    [ "$device" = "$root_device" ] || shared_models=0
    model_devices+=("$device")
    required[$device]=$((${required[$device]:-0} + costs[slot]))
  done
  # An explicit floor replaces the default shared-disk floor. On split disks
  # the selected models still need their own capacity on their respective volumes.
  if [ "$shared_models" = 1 ] && [ -n "$explicit" ] && (( explicit < default_floor )); then
    required[$root_device]=$((required[$root_device] + explicit - default_floor))
  fi
  node_device="$root_device"
  if [ "$NODE_MODE" = on ]; then
    volume_disk "dendra-$NETWORK-node-data" || { disk_unknown; return; }
    node_reserve="$(node_disk_reserve)" ||
      refuse "the local node disk reserve could not be read (?). Use an intact release clone, then rerun the installer."
    node_device="$device"
    if [ "${#models[@]}" = 0 ] && [ "$GPU_STATE" = seen ]; then
      volume_disk "dendra-$NETWORK-ollama-models" || { disk_unknown; return; }
      if [ "$device" = "$node_device" ]; then WORK_NODE_DISKS[0]=shared; fi
    fi
    for slot in "${!stores[@]}"; do
      [ "${model_devices[$slot]}" = "$node_device" ] || continue
      if [ "${services[$slot]}" = ollama-cpu ]; then
        JUDGE_NODE_DISK=shared
      else
        WORK_NODE_DISKS[${work_slots[$slot]}]=shared
      fi
    done
  fi

  # Verify cached models only where they could affect the decision. On WSL
  # all guest allocations can also draw on the same backing Windows drive.
  local total=0 reserve cost held
  local -A cached=() measured=()
  for reserve in "${required[@]}"; do total=$((total + reserve)); done
  reserve="${explicit:-12}"
  if (( required[$root_device] < reserve )); then total=$((total + reserve - required[$root_device])); fi
  if [ -f "$ROOT_ENV" ]; then
    for slot in "${!stores[@]}"; do
      device="${model_devices[$slot]}"
      reserve="${required[$device]}"
      if [ "$device" = "$node_device" ]; then reserve=$((reserve + node_reserve)); fi
      if (( available[$device] >= reserve * gib )) &&
         { [ -z "$WSL_DISK_PATH" ] || (( WSL_DISK_BYTES >= (total + node_reserve) * gib )); }; then continue; fi
      if held="$(cached_model_store "${scopes[$slot]}" "${services[$slot]}" "${tags[$slot]}")"; then
        cached[$slot]=1
        [ "${services[$slot]}" != ollama ] || measured[${tags[$slot]}]=$(((held + gib - 1) / gib))
        cost="${costs[$slot]}"
        if [ "$device" = "$root_device" ] && [ "${services[$slot]}" = ollama ] && [ "${scopes[$slot]}" = "$NETWORK" ]; then
          cost=$((cost - 8))
        fi
        required[$device]=$((required[$device] - cost))
      fi
    done
    # Another copy of a model that is already here takes the measured size of that copy, not the allowance of its class.
    for slot in "${!stores[@]}"; do
      if [ "${services[$slot]}" != ollama ] || [ -n "${cached[$slot]:-}" ]; then continue; fi
      cost="${measured[${tags[$slot]}]:-${costs[$slot]}}"
      (( cost < costs[slot] )) || continue
      device="${model_devices[$slot]}"
      required[$device]=$((required[$device] - costs[slot] + cost))
    done
  fi
  reserve="${explicit:-12}"
  (( required[$root_device] >= reserve )) || required[$root_device]="$reserve"
  total=0
  for device in "${!required[@]}"; do
    reserve="${required[$device]}"; total=$((total + reserve))
    if (( available[$device] == 0 )); then
      refuse "no free disk space under ${labels[$device]} (0 bytes free, $((reserve * gib)) bytes needed). Free space there, then rerun the installer."
    fi
    if (( available[$device] < reserve * gib )); then
      refuse "free disk under ${labels[$device]} is below the $reserve GiB floor for the selected models and kit (${available[$device]} bytes free). Free space there, then rerun the installer."
    fi
  done
  if [ -n "$WSL_DISK_PATH" ] && (( WSL_DISK_BYTES < total * gib )); then
    refuse "free disk on the Windows drive $WSL_DISK_PATH is below the $total GiB floor for the selected models and kit ($WSL_DISK_BYTES bytes free). Free space there, then rerun the installer."
  fi
  [ "$NODE_MODE" = on ] || return 0
  local node_floor=$((${required[$node_device]:-0} + node_reserve)) bytes="${available[$node_device]}" where="${labels[$node_device]}"
  if [ -n "$WSL_DISK_PATH" ] && (( WSL_DISK_BYTES < (total + node_reserve) * gib )); then
    bytes="$WSL_DISK_BYTES"; where="the Windows drive $WSL_DISK_PATH"; node_floor=$((total + node_reserve))
  fi
  if (( bytes < node_floor * gib )); then
    if [ "$JUDGE_RECHECK" = 1 ]; then
      refuse "$node_floor GiB are needed under $where to keep the local node ($bytes bytes free). Free space there, then rerun the installer."
    fi
    # Keep the installed node, but require the same reserve as model-init on volumes that share its disk.
    if { [ "$NODE_PIN_RECORDED" = 1 ] && [ "$UPDATE_REPLAY" = 1 ]; } ||
       { [ -n "$shared_reason" ] && [ -f "$ROOT_ENV" ] && [ "$(installed_setting "$ROOT_ENV" DENDRA_NODE_MODE)" = on ]; }; then
      if [ "$JUDGE_NODE_DISK" = shared ] || [ "${#WORK_NODE_DISKS[@]}" -gt 0 ]; then
        refuse "free disk under $where is below the budget for the local node and models ($bytes bytes free, $((node_floor * gib)) bytes needed). Free space there, then rerun the installer."
      fi
      return 0
    fi
    NODE_MODE=off; DISK_REMOTE=1; UPNP=off; UPNP_WHY="no node on this machine"
    WORK_NODE_DISKS=(); JUDGE_NODE_DISK=separate
    NODE_DISK_FREE_GIB=$((bytes / gib)); NODE_DISK_NEED_GIB="$node_floor"
    NODE_WHY="$NODE_DISK_FREE_GIB GiB free under $where, below the $NODE_DISK_NEED_GIB GiB needed with a local node"
    [ "$JUDGE" != on ] || NODE_WHY="$NODE_WHY, so the judge comes first"
    NODE_WHY="$NODE_WHY. Free space to reach $NODE_DISK_NEED_GIB GiB and run the installer again to restore the node. Mining uses the project's public RPC at $D_node."
  fi
}

verify_public_rpc(){
  [[ $D_node =~ ^https://[^/@?#[:space:]]+(/[^?#[:space:]]*)?$ ]] || refuse "the project's public RPC must have an HTTPS address for the disk fallback"
  if ! ( set -o pipefail
    curl -q --proto '=https' --location --max-redirs 0 --globoff --fail --silent --show-error \
      --max-time 15 --max-filesize 65536 -- "${D_node%/}/status" |
      python3 -I -c '
import json
import re
import sys

try:
    status = json.load(sys.stdin)
    result = status["result"]
    sync = result["sync_info"]
    valid = (
        status.get("error") is None
        and result["node_info"]["network"] == sys.argv[1]
        and sync["catching_up"] is False
        and re.fullmatch(r"[1-9][0-9]{0,18}", sync["latest_block_height"])
    )
except (KeyError, TypeError, ValueError):
    valid = False
sys.exit(0 if valid else 1)
' "$CHAIN"
  ); then
    refuse "the project's public RPC at $D_node could not be verified as synced on $CHAIN for the disk fallback"
  fi
  say "[ok] the project's public RPC at $D_node is synced on $CHAIN"
}

# Read the slot's own Compose settings without evaluating shell expressions. A machine in service updates itself, so a
# line the kit cannot use never stops it: the line stays as a comment, the default applies, and stderr says both.
# An empty value is a setting left out, and the last line of a setting counts, as Compose reads them.
engine_settings(){
  LC_ALL=C awk '
    function unusable(want) {
      printf "%s in %s reads <%s>. Expected %s. The kit default applies and the line is kept as a comment. Correct it and run the installer again.\n", key, FILENAME, value, want > "/dev/stderr"
      line[key]="#" key "=" value
    }
    {
      sub(/^[ \t]*(export[ \t]+)?/, "")
      key=$0; sub(/[ \t=:].*$/, "", key); noted=sub(/^#/, "", key)
      if (key !~ /^DENDRA_((ENGINE|JUDGE)_(PARALLEL_SLOTS|KV_CACHE_TYPE)|JUDGE_ALLOWLIST|DISCOVER_ADDRESS|TUNING_APPLY)$/) next
      if (!(key in rank)) { rank[key]=++count; name[count]=key }
      if (noted) { if (!(key in line)) { sub(/[ \t\r]+$/, ""); line[key]=$0 }; next }
      value=substr($0, length(key)+1)
      if (!sub(/^[ \t]*[=:][ \t]*/, "", value)) { unusable("a line of the form " key "=value"); next }
      sub(/[ \t]+#.*$/, "", value); sub(/[ \t\r]+$/, "", value)
      if (value ~ /^"[^"]*"$/ || value ~ /^\047[^\047]*\047$/) value=substr(value, 2, length(value)-2)
      if (value == "") { delete line[key]; next }
      if (key ~ /_SLOTS$/) {
        if (value !~ /^[0-9]+$/ || value+0 < 1 || value+0 > 64) { unusable("a slot count from 1 to 64"); next }
      } else if (key ~ /_CACHE_TYPE$/) {
        if (length(value) > 16 || value !~ /^[a-z0-9][a-z0-9_]*$/) { unusable("a registry cache type such as f16 or q8_0"); next }
      } else if (key == "DENDRA_JUDGE_ALLOWLIST") {
        n=split(value, models, ","); bad=0
        for (i=1; i<=n; i++)
          if (models[i] != "mistral-nemo" && models[i] != "qwen3:30b-a3b-instruct-2507-q4_K_M") bad=1
        if (bad) { unusable("a comma-separated list from mistral-nemo and qwen3:30b-a3b-instruct-2507-q4_K_M"); next }
      } else if (key == "DENDRA_TUNING_APPLY") {
        if (value != "on" && value != "show" && value != "off") { unusable("on, show or off"); next }
      } else if (value != "on" && value != "off") { unusable("on or off"); next }
      line[key]=key "=" value
    }
    END { for (i=1; i<=count; i++) if (name[i] in line) print line[name[i]] }' "$1"
}

# Send only the decision. The local explanation can include a private path.
node_reason(){
  [ "$NODE_MODE" = off ] || return 0
  case "$NODE_WHY" in
    --no-node) echo disabled ;;
    "g0 manages the node") echo shared ;;
    "the declaration provides no genesis"*) echo declaration ;;
    "this machine has "*" MB of system memory,"*) echo memory ;;
    *" GiB free under "*) echo disk ;;
    *) echo '?' ;;
  esac
}

identity_settings(){
  SLOT="$1"; CARD_UUID="${SLOT_UUIDS[SLOT]}"; SUFFIX=""
  CHAINDIR="$ROOT_DIR"; PROJECT="dendra-miner-$NETWORK"
  if [ -n "$CARD_UUID" ]; then
    GPU_COMPOSE="$KITDIR/docker-compose.card.yml"
    MODEL="${SLOT_MODELS[$CARD_UUID]}"; GPU_N=1; GPU_VRAM="${SLOT_VRAM[$CARD_UUID]:-}"
    GPU_NAME="$(sed -n "s/^GPU [0-9]*: \(.*\) (UUID: $CARD_UUID)$/\1/p" <<< "$gl" | tr -cd '[:print:]' | cut -c1-80)"
  fi
  if [ "$SLOT" != 0 ]; then
    SUFFIX="-g$SLOT"; CHAINDIR="$ROOT_DIR/gpu/$SLOT"; PROJECT="$PROJECT$SUFFIX"
    if [ -L "$ROOT_DIR/gpu" ] || [ -L "$CHAINDIR" ]; then refuse "the directory of card slot $SLOT is a symbolic link"; fi
    JUDGE=off; NODE_MODE=off; NODE_WHY="g0 manages the node"; UPNP=off; UPNP_WHY="$NODE_WHY"
  fi
  SEC="$CHAINDIR/secrets"
  PF="$SEC/keyring-passphrase"
  CONF="$CHAINDIR/dendra-miner.conf"
  ENVF="$CHAINDIR/.env"

  local settings="$CONF" new_secondary=0
  if [ "$SLOT" != 0 ] && [ ! -e "$ENVF" ]; then
    new_secondary=1
    settings="$ROOT_DIR/dendra-miner.conf"
  fi
  if [ "$NETWORK" = mainnet ] && [ -f "$ROOT_ENV" ] && { [ -f "$ENVF" ] || [ "$new_secondary" = 1 ]; }; then
    if [ "$UPDATE_REPLAY" = 1 ] || [ -z "$requested_wallet" ]; then
      WALLET="$(installed_setting "$settings" wallet)" || refuse "cannot read the installed payout wallet"
      if [ -n "$WALLET" ] || [ "$OWNER_SIGNS" = 0 ]; then
        payout_check "$WALLET" >/dev/null || refuse "cannot verify the installed payout wallet"
      fi
      WALLET_FROM="the installed settings"
    fi
    if [ "$UPDATE_REPLAY" = 1 ] || [ "$requested_no_auto" = 0 ]; then
      case "$(installed_setting "$settings" auto_stake || echo invalid)" in
        off) NO_AUTO_STAKE=1 ;;
        on|'') NO_AUTO_STAKE=0 ;;
        *) refuse "cannot read the auto-stake setting of slot $SLOT" ;;
      esac
    fi
    if [ "$UPDATE_REPLAY" = 1 ] || [ -z "$requested_stake" ]; then
      STAKE="$(installed_setting "$settings" stake_max)" || refuse "cannot read the stake cap of slot $SLOT"
      validate_stake
    fi
  elif [ -z "$STAKE" ] && [ -f "$CONF" ]; then
    STAKE="$(installed_setting "$CONF" stake_max)" || refuse "cannot read the stake cap of slot $SLOT"
    validate_stake
  fi
  [ "$STAKE" != auto ] || STAKE=""
  if [ "$SLOT" != 0 ] && { { [ "$new_secondary" = 1 ] && { [ -n "$STAKE" ] || [ "$machine_auto_cap" = 1 ]; }; } || { [ "$UPDATE_REPLAY" = 0 ] && [ -n "$requested_stake" ]; }; }; then
    STAKE=0; NO_AUTO_STAKE=1
  fi
  if [ "$new_secondary" = 1 ] && [[ $first_staking =~ ^(off|unread|unreadable)$ ]]; then NO_AUTO_STAKE=1; fi
  if [ -n "$CARD_UUID" ] && [ -e "$ENVF" ] && { [ "$SLOT" != 0 ] || [ -n "$saved_cards" ]; }; then
    local prior
    prior="$(sed -n 's/^DENDRA_GPU_UUID=//p' "$ENVF")" || refuse "cannot read the card identity in $ENVF"
    [ "$prior" = "$CARD_UUID" ] || { [ "$CARD_UUID" = "$replacement_new" ] && [ "$prior" = "$replacement_old" ]; } || refuse "the recorded card of slot $SLOT disagrees with the selection"
  fi
  # MINER_ID, as deploy/join.sh derives it (a pseudonym of the machine id, never the hostname), kept when this
  # directory's .env already has one: the identity on the chain is that name.
  if [ "$NETWORK" = mainnet ] && [ "$GPU_READ_ERROR" = 1 ] && [ "$NO_GPU" = 0 ] && [ -z "$shared_reason" ] && [ "$inventory_unread" = 0 ]; then
    refuse "could not read the NVIDIA inventory. Check nvidia-smi -L, or choose the CPU judge with --no-gpu"
  fi
  if [ "$NETWORK" = mainnet ] && [ "$CPU_JUDGE" = 0 ]; then
    if [ "$inventory_unread" = 1 ] && [ "$MODEL" = unread ]; then
      MODEL="$(installed_setting "$ENVF" DENDRA_MODEL_ID)" || refuse "the installed work model is unreadable"
    elif [ -n "$shared_reason" ] && [ -z "$MODEL" ] && [ ! -e "$ENVF" ]; then
      MODEL=auto
    elif { [ -n "$shared_reason" ] && [ -z "$MODEL" ]; } || [ "$MODEL" = absent ]; then
      MODEL="$(installed_setting "$ENVF" DENDRA_MODEL_ID)" || refuse "the installed work model is unreadable"
    fi
    if [ "$NO_GPU" = 0 ] && [[ -z $MODEL || $MODEL = unread ]] && [ -f "$ENVF" ] && [ -f "$CONF" ]; then
      local observed previous
      observed="$(kit_card_memory "$gl" partial)" || refuse "The kit could not read the NVIDIA card inventory. Check the driver with nvidia-smi -L and run the installer again."
      previous="$(installed_setting "$CONF" models)" || refuse "The installed model could not be read. Restore the installed miner settings and run the installer again."
      if kit_model_info "$previous" >/dev/null &&
         [ "$previous" = "$(installed_setting "$ENVF" DENDRA_MODEL_ID)" ] &&
         awk -v card="$CARD_UUID" '($2==card || card=="") && $3=="?" {missing=1} END{exit !missing}' <<< "$observed"; then
        MODEL="$previous"
      else MODEL=""; fi
    fi
    [ -n "$MODEL" ] || refuse "could not select a model. Each NVIDIA card needs at least $(kit_smallest_card_mb) MiB total. A small or unreadable card can block selection. Check each total with nvidia-smi --query-gpu=index,memory.total --format=csv"
    if [ "$MODEL" != auto ]; then
      MODEL_TAG="$(model_tag "$MODEL" < "$KITDIR/docker-compose.yml")"
      [[ $MODEL_TAG =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ ]] || refuse "The selected model $(kit_model_name "$MODEL") has no engine tag. Restore the signed kit and retry."
    fi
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
    [ "$SLOT" = 0 ] || MINER_ID="$MINER_ID-g$SLOT"
    [[ $MINER_ID =~ ^m-[0-9a-f]{10}(-g[0-9]+)?$ ]] || fail "the derived miner key name is malformed"
  fi

  MODEL_SOURCE_SETTINGS=""; MODEL_SOURCE_RECORDS=""
  if [ "$NETWORK" = mainnet ]; then
    MODEL_SOURCE_RECORDS="$(model_source_settings_for_install retain)" ||
      refuse "correct the model source settings reported above, then rerun the installer."
    MODEL_SOURCE_SETTINGS="$(sed '/^#/d' <<< "$MODEL_SOURCE_RECORDS")"
  fi

  # The judge's settings an operator writes in this .env (the compose file passes them to the judge from it,
  # docker-compose.yml, service miner): every run rewrites the file and keeps them. A value is kept only in the plain form
  # a compose .env carries unquoted (letters, digits and ._-, at most 32 characters); its meaning is the judge's to read.
  JUDGE_KEYS="DENDRA_JUDGE_DIVERGENCE_SLASH DENDRA_JUDGE_ABSTAIN_VOTE DENDRA_JUDGE_TIMEOUT_S"
  JUDGE_KEPT=""
  ENGINE_KEPT=""
  if [ -f "$ENVF" ]; then
    ENGINE_KEPT="$(engine_settings "$ENVF")" || refuse "cannot keep the engine or network settings in $ENVF. Check the file and retry."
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
}

# systemctl may be installed on a host where systemd is not running.
cron_running(){
  local unit state namespaces pid candidates
  for unit in cron.service crond.service; do
    state="$(systemctl show -p SubState --value "$unit" 2>/dev/null)" && [ "$state" = running ] && return 0
  done
  # Compare both namespace identities. A container daemon may share either one.
  namespaces="$(stat -Lc '%d:%i' /proc/self/ns/{pid,mnt} 2>/dev/null)" || return 1
  for unit in cron crond; do
    candidates="$(pgrep -u 0 -r R,S,D,I -x "$unit" 2>/dev/null)" || continue
    for pid in $candidates; do
      [[ $pid =~ ^[0-9]+$ ]] || continue
      state="$(stat -Lc '%d:%i' "/proc/$pid/ns/"{pid,mnt} 2>/dev/null)" && [ "$state" = "$namespaces" ] && return 0
    done
  done
  return 1
}
cron_startable_unit(){
  local unit load_state
  [ "$(id -u)" = 0 ] || command -v sudo >/dev/null 2>&1 || return 1
  for unit in cron.service crond.service; do
    load_state="$(systemctl show -p LoadState --value "$unit" 2>/dev/null)" && [ "$load_state" = loaded ] || continue
    case "$(systemctl is-enabled "$unit" 2>/dev/null)" in
      enabled|disabled) printf '%s' "$unit"; return 0 ;;
    esac
  done
  return 1
}
manual_update(){
  say "  Run by hand: $(host_line "$(printf 'bash %q --network %q --dir %q' "$KITDIR/kit_update.sh" "$NETWORK" "$DIR")")"
  if [ "$NETWORK" = mainnet ] && [ "$NODE_MODE" = on ]; then
    say "  Check the local node upgrade by hand: $(host_line "$(printf 'bash %q --dir %q watch' "$KITDIR/control.sh" "$DIR")")"
  fi
}
CRON_UNIT=""

show_plan(){
  say "Plan: the Go miner for network $NETWORK"
  if [ "$NETWORK" = mainnet ]; then say "  card slot        g$SLOT"; fi
  say "  chain id         $CHAIN (declaration: $DECL)"
  say "  relay            $D_relay"
  say "  model            $(kit_model_name "$MODEL")"
  if [ "$NETWORK" = mainnet ] && [ "$CPU_JUDGE" = 0 ] && [ -n "$MODEL_REQUEST" ] && [ "$MODEL_REQUEST" != "$MODEL" ]; then
    say "                   the card policy selected $(kit_model_name "$MODEL") (requested: $(kit_model_name "$MODEL_REQUEST"))"
  fi
  say "  judge            $JUDGE"
  [ "$JUDGE" != on ] || say "  judge limits     $JUDGE_CPUS CPUs, $JUDGE_AVAILABLE MiB"
  [ -z "$D_hw_report_url" ] || say "  hardware reports  The offline probe reads CPU, memory and GPU details for signed reports."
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
  if [ "$OWNER_SIGNS" = 1 ] && [ -n "$RENTED" ]; then
    say "  registration     signed offline by the owner's wallet; follow the miner's log after installation"
  elif [ "$OWNER_SIGNS" = 1 ]; then
    say "  registration     signed by the owner's wallet, not by this machine: on this terminal with its 24 words"
    say "                   ($(miner_line wallet sign), the key held in memory only), or offline as the miner's log shows"
  else
    say "  registration     by this machine's key, which needs no word of the wallet: the account service opens its"
    say "                   account (it holds 0 DNDR before), then the miner registers with the stake the chain requires"
  fi
  if [ -n "$STAKE" ]; then
    say "  stake cap        $(dndr "$STAKE") ($STAKE udndr)"
  else
    say "  stake cap        auto: the stake the chain requires of the role, read at registration"
  fi
  show_staking
  case "$GPU_STATE" in
    seen) say "  NVIDIA card      $GPU_N seen ($GPU_NAME): given to the engine by $GPU_COMPOSE, once --yes has tested"
          say "                   that Docker hands it to a container (docker run --gpus ${CARD_UUID:+device=}${CARD_UUID:-all}, in the engine's image);"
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
  say "  card memory      private readback check after startup, once per card and kit version; a fault is logged and mining resumes"
  [ "$NETWORK" != mainnet ] || say "  miner app        install the systemd service and browser launcher, HTTPS on private TCP port 47860"
  say "  compose project  $PROJECT, volumes dendra-$NETWORK$SUFFIX-*"
  say "Files, rewritten on every run from these options:"
  say "  $CONF"
  say "  $ENVF"
  [ -z "$JUDGE_KEPT" ] || say "  judge settings kept from $ENVF: $(printf '%s' "$JUDGE_KEPT" | tr '\n' ' ')"
  [ -z "$ENGINE_KEPT" ] || say "  settings kept from $ENVF: $(sed '/^#/d' <<< "$ENGINE_KEPT" | tr '\n' ' ')"
  say "Keyring passphrase: $PF is created when absent (32 random bytes, 64 hex digits, mode 0400) and never rewritten:"
  say "  the keys depend on it. The directory $SEC is made 0700; both belong to 65532:65532, the image's user, and"
  say "  that chown needs root ($SUDO_NOTE). The passphrase is never printed."
  if [ -n "$D_capacity_url$D_hw_report_url" ]; then
    say "Capacity and hardware reports are informational and do not affect mainnet pay."
    say "The miner submits reports when the network registries are available."
  fi
  if [ -n "$D_hw_report_url" ]; then
    say "Private telemetry goes to $D_hw_report_url when the network registry is available."
    say "  Reports include GPU details and a hashed card identifier, CPU, RAM, system and process versions,"
    say "  model and weights, measured model speed, health and node progress."
    say "  They say how the automatic update goes: which scheduler runs it, what its test found, when it last ran, its result, the"
    say "  step it stopped at, the release it looked at and how many visits in a row did not end well."
    say "  When the readings are available, reports include GPU memory used beyond the engine's loaded models."
    say "  The registry uses the card identifier to spot reports of the same card from multiple miner identities."
    say "  Enrollment links reports to the registered miner operator."
  fi
  say "Then it downloads the images, starts the containers and refreshes both private inventory inputs. No image is built here."
  [ "$IMAGE_FROM" != release ] || say "  (dendra-updater, the verifier, is compiled in a throwaway container of the pinned Go image, and installed with its checksum for subsequent controls.)"
  if [ "$IMAGE_FROM" = release ]; then
    say "Before any file is written, --yes reads the chain's consensus epoch over https, verifies the release tag of this"
    say "  clone, fetches the signed revocations from origin into it, builds dendra-updater from it in the pinned Go image,"
    say "  and takes the image dendra-updater image-pin verifies. Any doubt is a refusal, with nothing written."
    [ -n "$D_config_url" ] || say "Note: config_url is empty in $DECL: the chain's epoch cannot be read, and --yes refuses."
  fi
}

show_update_plan(){
  local by
  if [ "$IMAGE_FROM" != release ]; then
    say "  automatic update   off for a locally supplied image"
    return
  fi
  if [ "$UPDATE_CHANNEL" = package ]; then
    say "  automatic update   through the Dendra package of this HiveOS rig. The miner's log says when a newer release is out, and"
    say "                     you select that release in the flight sheet."
    return
  fi
  local kind=cron
  if crontab_usable && cron_running; then by="by cron"
  elif crontab_usable && CRON_UNIT="$(cron_startable_unit)"; then
    by="by cron. Its service is stopped, so --yes runs systemctl enable --now $CRON_UNIT ($SUDO_NOTE)"
  elif systemd_running; then kind=systemd; by="by a systemd timer, because cron cannot be used here ($SUDO_NOTE)"
  else kind=loop; by="by a background process of $(id -un), because neither cron nor systemd can be used here"; fi
  say "  automatic update   always on, $by."
  say "                     Once a day the kit looks for a newer release, checks its signature and installs it by itself. The"
  say "                     kit tries to restore the previous release if the new miner fails to start."
  say "                     Every minute it makes a visit that is late, finishes an update that was cut, and brings the miner's"
  say "                     network back after a restart of Docker."
  if [ "$kind" = loop ]; then
    say "                     That process ends when this machine restarts. Updates stop then, and a miner whose update was cut by"
    say "                     that restart stays off. The last line of the installation gives the command that starts it again."
  fi
  if [ "$NETWORK" = mainnet ] && [ "$NODE_MODE" = on ]; then
    say "                     The local node checks voted upgrades every minute."
  fi
  if [ -f "$ROOT_ENV" ] && grep -Fxq DENDRA_AUTO_UPDATE=0 "$ROOT_ENV"; then
    say "                     The old setting DENDRA_AUTO_UPDATE=0 does not stop visits or network repairs."
    say "                     It was turned off on this machine. This installation turns it on."
  fi
  [ "$NO_AUTO_UPDATE" = 0 ] || say "                     --no-auto-update no longer turns it off."
  by="$(CHAINDIR="$ROOT_DIR" schedule_removal "$kind")"
  [ -z "$WSL_DISTRO" ] || by="wsl.exe -d $WSL_DISTRO --exec $by"
  say "                     To take it off this machine once installed, until the next installation: $by"
}

show_node_plan(){
  local remote="${NODE:-$D_node}"
  [ "$DISK_REMOTE" = 0 ] || remote="$D_node"
  say "  remote RPC       $remote"
  if [ "$NODE_MODE" = on ]; then
    local arrival="replay from verified genesis"
    if [ "$SS_N" -ge 2 ]; then arrival="state sync from $D_statesync_rpc when independent servers agree"; fi
    say "  full node        on: $arrival, pruned to about two weeks and capped at 3 GB of memory"
    say "                   the miner reads the remote RPC until the local node has caught up"
  else
    say "  full node        off: $NODE_WHY"
  fi
  if [ "$UPNP" = on ]; then
    say "  port $WAN_PORT       requested from the router by UPnP for the node's peers (--no-upnp to skip the router request)"
  else
    say "  port $WAN_PORT       no UPnP request: $UPNP_WHY"
  fi
  if [ "$NODE_MODE" = on ] && [ -n "$EXT" ]; then say "  external address $EXT (DENDRA_EXTERNAL_ADDRESS), announced by the node"; fi
}

reuse_payout(){
  if [ "$WALLET_NEW" = 1 ] && [ -e "$ROOT_ENV" ]; then
    WALLET="$(installed_setting "$ROOT_DIR/dendra-miner.conf" wallet)" || refuse "cannot read the installed payout wallet"
    payout_check "$WALLET" >/dev/null || refuse "cannot verify the installed payout wallet; pass its address explicitly"
    WALLET_FROM="the existing installation"; WALLET_NEW=0
    if [ "$OWNER_SIGNS" = 1 ]; then
      OWNER="$(installed_setting "$ROOT_DIR/dendra-miner.conf" owner)" || refuse "cannot read the installed owner"
      [ -n "$OWNER" ] || OWNER="$WALLET"
      [[ $OWNER =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]] && payout_check "$OWNER" >/dev/null || refuse "cannot verify the installed owner"
    fi
  fi
}
reuse_payout
declare -A planned_ids=()
# A plan can read a stopped miner, including a release that predates check-policy.
# Only a missing file lets the installer setting decide (identity.ReadAutoStakePolicy).
declare -A saved_staking=()
card_staking(){
  local id said volumes
  # Only the apply step checks for a stranded choice before provisioning a missing volume.
  # A preview without that volume cannot attribute a container file to the installed slot.
  if [ "$YES" = 0 ]; then
    volumes="$(docker volume ls -q)" && grep -Fxq "dendra-${1#dendra-miner-}-miner-keys" <<< "$volumes" || { echo unread; return 0; }
  fi
  id="$(docker ps -aq --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
    --filter "label=com.docker.compose.project=$1" --filter label=com.docker.compose.service=miner \
    --filter label=com.docker.compose.oneoff=False 2>/dev/null)" && [[ $id =~ ^[0-9a-f]{12}$ ]] || { echo unread; return 0; }
  if ! said="$(timeout 30 docker cp "$id:/data/keys/auto-stake.json" - 2>&1 >/dev/null)"; then
    case "$said" in *"Could not find the file /data/keys/auto-stake.json in container "*) echo none ;; *) echo unread ;; esac
    return 0
  fi
  if said="$(set -o pipefail; timeout 30 docker cp "$id:/data/keys/auto-stake.json" - 2>/dev/null | python3 -I -c '
import json, sys, tarfile
try:
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as files:
        entry = files.next()
        if not entry.isfile() or entry.size > 4096:
            raise ValueError()
        choice = json.loads(files.extractfile(entry).read())
    mode = choice["mode"]
    amount = choice["target_udndr"] if "target_udndr" in choice else 0
    if type(amount) is int and mode == "target" and 0 < amount <= 10_000_000_000_000:
        print(mode, amount)
    elif type(amount) is int and amount == 0 and mode in ("off", "minimum"):
        print(mode)
    else:
        print("unreadable")
except (OSError, ValueError, TypeError, KeyError, AttributeError, tarfile.TarError):
    print("unreadable")
' 2>/dev/null)"; then
    echo "$said"
  else
    echo unread
  fi
}
first_staking=none

plan_staking(){
  local saved=none
  if [ "$NETWORK" = mainnet ] && [ -f "$ENVF" ]; then
    saved="${saved_staking[$SLOT]:-$(card_staking "$PROJECT")}"
    saved_staking[$SLOT]="$saved"
    if [ "$UPDATE_REPLAY" = 0 ] && { [ "$requested_no_auto" = 1 ] || { [ "$SLOT" != 0 ] && [ -n "$requested_stake" ]; }; } &&
       [ "$saved" != none ] && [ "$saved" != off ]; then
      refuse "g$SLOT has automatic staking set to $saved. This plan requires off. Choose Off in the miner app for g$SLOT or run $(miner_line stake auto-stake off), then retry."
    fi
  fi
}

show_staking(){
  local mode="${saved_staking[$SLOT]:-none}" limit="withdrawal pauses"
  if [ "$OWNER_SIGNS" = 1 ]; then
    say "  auto-stake       off in owner mode. Only the creator can add stake."
    return
  fi
  if [ "$mode" = none ]; then
    if [ "$NO_AUTO_STAKE" = 1 ]; then mode=off; else mode=minimum; fi
  fi
  case "$mode" in
    off)
      say "  auto-stake       off. Add stake by hand if the chain requires more."
      if [ "${1:-}" = installed ]; then say "  Once the miner sets its payout, its income goes to $WALLET."; fi
      ;;
    unreadable) say "  auto-stake       paused. The saved choice is invalid. Save a valid choice in the app for g$SLOT." ;;
    unread) say "  auto-stake       unknown. The saved choice could not be read. Check g$SLOT in the app before funding its key." ;;
    *)
      [ "$mode" = minimum ] || mode="$mode udndr or the chain requirement if higher"
      [ -z "$STAKE" ] || limit="a cap of $STAKE udndr and $limit"
      say "  auto-stake       on ($mode), subject to $limit."
      if [ "${1:-}" = installed ]; then
        say "  While the stake is below the role's minimum or a higher target (up to the cap), pay normally stays on this machine's key."
        say "  To check what can move to $WALLET after reserving the shortfall, run $(miner_line sweep)"
      fi
      say "                   Every hour, the kit can stake the machine key's balance, including transfers, minus a fee reserve, up to the requirement 48 hours ahead (from ramp start if later) or a higher target."
      ;;
  esac
}
plan_identity(){
  local WALLET="$WALLET" WALLET_FROM="$WALLET_FROM" STAKE="$STAKE" NO_AUTO_STAKE="$NO_AUTO_STAKE" JUDGE="$JUDGE" NODE_MODE="$NODE_MODE" NODE_WHY="$NODE_WHY" UPNP="$UPNP" UPNP_WHY="$UPNP_WHY"
  identity_settings "$1"
  plan_staking
  if [ "${2:-}" = paused ]; then show_staking; return; fi
  # This is the disk estimate. The verified image samples the card before any model is installed.
  [ -z "$CARD_UUID" ] || SLOT_MODELS[$CARD_UUID]="$MODEL"
  [ -z "${planned_ids[$MINER_ID]:-}" ] || refuse "two card slots name the same miner $MINER_ID"
  planned_ids[$MINER_ID]=1
  show_plan
}
if [ -z "$SLOT_CARDS" ]; then plan_identity 0
else
  # Only an installed card with an unread total needs its previous model for the disk estimate.
  for slot in "${!SLOT_UUIDS[@]}"; do
    card="${SLOT_UUIDS[slot]}"
    if [ "${SLOT_MODELS[$card]}" = unread ]; then
      retained="$(identity_settings "$slot" && printf '%s' "$MODEL")" || refuse "cannot read the installed model for slot $slot"
      SLOT_MODELS[$card]="$retained"
    fi
  done
fi
DISK_REMOTE=0; WSL_DISK_PATH=""; WSL_HOST_MOUNT=""; DOCKER_DESKTOP_MOUNT=""; SNAPSHOTTER_ROOT=""; CONTAINERD_ROOT=""
MIN_DISK_GB=""
if [ "$YES" = 1 ]; then
  command -v docker >/dev/null 2>&1 || refuse "docker is not installed: nothing was written"
  # Direct installations and updaters from earlier releases also enter here.
  if [ "$IMAGE_FROM" = release ] && { [ "$AUTO_UPDATE" = 1 ] || [ "$UPDATE_REPLAY" = 1 ]; }; then
    command -v timeout >/dev/null || refuse "The timeout command is missing. Install coreutils and check timeout --version before updating the miner."
    python3 -IB -c 'from time import time_ns; import calendar, datetime, json, re' 2>/dev/null ||
      refuse "install python3 (3.7 or later) on the updater PATH to check the miner after an update."
  fi
fi
if [ -n "$SLOT_CARDS" ] && [ "$present_slots" -gt 0 ] && [ "$JUDGE_RECHECK" = 0 ]; then
  if ! fit_card_slots "$bindings"; then
    JUDGE=off
    say "The automatic judge is waiting for enough disk and RAM to run alongside a card slot. Check df -h and free -m against the requirements above and free space before retrying."
    fit_card_slots "$bindings" || refuse "the card budget could not be verified"
  fi
fi
# Read once the cards that fit are known: a card that waits starts no miner.
if [ -n "$SLOT_CARDS" ] && [ -f "$ROOT_ENV" ] && [ "$JUDGE_RECHECK" = 0 ]; then
  for slot in "${!SLOT_UUIDS[@]}"; do
    [ "$slot" != 0 ] && [ ! -e "$ROOT_DIR/gpu/$slot/.env" ] || continue
    first_staking="$(card_staking dendra-miner-mainnet)"
    saved_staking[0]="$first_staking"
    case "$first_staking" in
      off) say "Automatic staking is off on the first card, so a new card starts with it off too." ;;
      unread|unreadable) say "The staking choice of the first card could not be read, so automatic staking is off on a new card. Turn it on for that card in the miner app." ;;
    esac
    break
  done
fi
if [ "$NETWORK:$JUDGE:$JUDGE_REQUEST:$JUDGE_RECHECK:$GPU_STATE" = mainnet:on::0:seen ] && [ "$INSTALLED_JUDGE" != on ] &&
   ! (check_mainnet_disk) >/dev/null 2>&1; then
  JUDGE=off
  say "  judge            off. Its model does not fit on this disk. Check df -h and free space for the judge model. A daily update visit tries again."
fi
[ "$NETWORK" != mainnet ] || check_mainnet_disk
if [ "$judge_model_retry" = 1 ]; then
  judge_recheck_project || fail "cannot read the installed project for the judge model retry"
  COMPOSE_DEADLINE=120 compose --profile judge start judge-model-init || fail "cannot restart the judge model initializer"
  exit 0
fi
if [ "$JUDGE_RECHECK" = 1 ]; then
  recheck_judge
  exit "$?"
fi
if [ -n "$SLOT_CARDS" ]; then
  active_slots=0; model_gib=0; slot_ram=0
  for slot in "${!SLOT_UUIDS[@]}"; do
    card="${SLOT_UUIDS[slot]}"
    if [ "${SLOT_MODELS[$card]}" = absent ]; then
      say "Card g$slot is paused because $card is unavailable. Reconnect it and check nvidia-smi -L for that card. Run $(host_line bash "$KITDIR/kit_update.sh" --dir "$DIR") and check that the slot resumes."
      if [ "$slot" = 0 ] || [ -f "$ROOT_DIR/gpu/$slot/.env" ]; then plan_identity "$slot" paused; fi
      continue
    fi
    plan_identity "$slot"
    slot_ram=$((slot_ram + $(slot_ram_mb "$card")))
    active_slots=$((active_slots + 1))
    class="$(kit_model_disk "${SLOT_MODELS[$card]}")" || refuse "No disk budget was found for ${SLOT_MODELS[$card]}. Restore the signed kit and retry."
    model_gib=$((model_gib + class))
  done
  if [ "$UPDATE_REPLAY" = 0 ] && [ -n "$requested_stake" ] && [ "${#SLOT_UUIDS[@]}" -gt 1 ]; then
    say "Card g0 carries the machine stake cap. Automatic staking is off on every other slot."
  fi
  say "$active_slots card slots need $model_gib GiB of model storage before cache credits and a RAM budget of $slot_ram MiB."
  if [ "$cards_agreed:$OWNER_SIGNS" = all:0 ]; then
    say "Each card has a miner of its own, with its own key and its own stake. A supported card that is free later gets one the same way at a daily visit. To choose the cards yourself, use --gpus with their numbers."
  fi
fi
# A machine whose owner has not agreed to one miner per card says what the other cards could do, and what each one locks.
offer_further_cards(){ # say, after a run, or plan
  local rows
  [ "$NETWORK:$NO_GPU" = mainnet:0 ] && [ -f "$ROOT_ENV" ] || return 0
  if [ "$cards_agreed" = all ] || [ "$OWNER_SIGNS" = 1 ] || ! declare -F offer_cards >/dev/null; then
    [ "$1" = plan ] || rm -f -- "$ROOT_DIR/.cards-offered"
    return 0
  fi
  rows="$(kit_card_memory "$gl" partial 2>/dev/null)" || return 0
  offer_cards "$ROOT_ENV" "$SLOT_CARDS" "$(cards_without_miner "$rows" "$SLOT_CARDS")" "$1"
}
if [ "$NODE_MODE" = on ] && ! [ -r "$NODE_COMPOSE" ]; then
  refuse "the node's compose file $NODE_COMPOSE is not in this clone: pass --no-node, or use a clone of a release that ships it"
fi
show_node_plan
show_update_plan
if [ "$YES" != 1 ]; then
  offer_further_cards plan
  say "Nothing was written and nothing was started. Run it again with --yes to apply this plan."
  exit 0
fi
# The signed image and the owner's wallet are common to every card.
CHAINDIR="$ROOT_DIR"
CONF="$ROOT_DIR/dendra-miner.conf"
ENVF="$ROOT_ENV"
SEC="$ROOT_DIR/secrets"
PF="$SEC/keyring-passphrase"
# --- apply -------------------------------------------------------------------------------------------------------------
[ "$DISK_REMOTE" = 0 ] || verify_public_rpc
# The v1.0.0 updater omits phase from its marker. On failure it runs the original
# installer, which needs sudo even for an existing key. Exercise its privilege path
# before writing the candidate settings or replacing a container.
legacy_replay=0
if [ "$UPDATE_REPLAY" = 1 ] && [ -f "$CHAINDIR/.kit-update.pending" ] &&
   ! grep -q '^phase=' "$CHAINDIR/.kit-update.pending"; then
  legacy_replay=1
fi
priv(){
  if [ "$(id -u)" = 0 ]; then "$@"
  elif [ "$legacy_replay" = 1 ] && [ ! -t 0 ]; then sudo -kn "$@"
  elif [ -n "${DENDRA_KIT_UPDATE_CRON:-}" ]; then sudo -n "$@"
  else sudo "$@"; fi
}
if [ "$legacy_replay" = 1 ] && ! priv test -s "$PF"; then
  refuse "the previous installer needs sudo to restore this miner. Run bash $(printf '%q' "$KITDIR/kit_update.sh") --network $NETWORK --dir $(printf '%q' "$DIR") in a terminal as the installing user with sudo access."
fi
if [ ! -d "$SEC" ] && [ "$(id -u)" != 0 ]; then
  command -v sudo >/dev/null 2>&1 || refuse "chown of the passphrase to 65532:65532 needs root and sudo is not installed: run as root; nothing was written"
fi

# An earlier updater may already have checked out this installer. Keep descriptor
# 8 in the installer so a withdrawal remains in force through Compose and its pulls.
hold_installed_judge(){
  local profiles running
  [ -e "$ENVF" ] || [ -L "$ENVF" ] || return 0
  profiles="$(sed -n 's/^COMPOSE_PROFILES=//p' "$ENVF")" || refuse "cannot read the installed profiles"
  case ",$profiles," in *,judge,*) ;; *) [ -e "$CHAINDIR/.judge-recheck.pending" ] || return 0 ;; esac
  # A miner that is off holds no judge. After an update that was cut, asking it would refuse every installation for ever.
  if [ "$moving_shared:${DENDRA_CARD_VISIT:-}" != 1:1 ]; then
    running="$(docker ps -q --filter "label=com.docker.compose.project=dendra-miner-$NETWORK" \
      --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False)" ||
      refuse "Docker could not confirm whether the installed judge is running"
    [ -n "$running" ] || return 0
  fi
  if ! [[ /proc/self/fd/8 -ef "$CONF.jury-lock" ]]; then
    unset JURY_UPDATE_TICKET
    [[ ! -L "$CONF.jury-lock" && ( ! -e "$CONF.jury-lock" || -f "$CONF.jury-lock" ) ]] || refuse "invalid judge update lock file"
    exec 8<>"$CONF.jury-lock" || refuse "cannot open the judge update lock"
  fi
  # From here on bash waits for its child before it stops and returns the judge. Left behind, the check would ask
  # the judge again, and Compose would replace a miner that judges.
  trap 'exit 143' TERM HUP
  if ! bash "$KITDIR/kit_update.sh" --installed-jury "$NETWORK" "$CHAIN" "$CHAINDIR" "$IMAGE"; then
    say "Update deferred until the installed judge clears its juries. Wait for the active jobs to finish and run $(host_line bash "$KITDIR/kit_update.sh" --dir "$DIR" --plan) to check the update."
    exit 75
  fi
}
# The watch and installer share the update lock. Keep its authenticated node pin across every replay.
NODE_PIN=""; NODE_EPOCH=""
if [ "$NODE_PIN_RECORDED" = 1 ]; then
  result="$(bash "$KITDIR/control.sh" --dir "$DIR" replay-pin)" || refuse "the governed node state could not be confirmed"
  if [ "$result" != staged ]; then
    read -r NODE_EPOCH NODE_PIN extra <<< "$result"
    [[ $NODE_EPOCH =~ ^[1-9][0-9]{0,8}$ && -z $extra ]] || refuse "unreadable governed node epoch"
    image_form "$NODE_PIN" "the governed node record"
  fi
fi

# Callers supply a digest from the signed release or the matching installation receipt.
ensure_image(){
  local image="$1" purpose="$2"
  docker image inspect "$image" >/dev/null 2>&1 && return 0
  say "Docker will pull $image to $purpose."
  docker pull "$image" && return 0
  if [ "${3:-}" = retry ]; then
    say "Could not pull $image. Trying the signed release."
    return 1
  fi
  fail "Could not pull $image. Check your connection and retry. No miner data was changed."
}

# --- the release, verified before anything is written (G33) -------------------------------------------------------------
# verify_release -> TAG, CHAIN_EPOCH and IMAGE, or a refusal (2) or a failure (1) with nothing written. The steps are the
# ones the header of this file lists, in that order.
verify_release(){
  local t n tags why clone_epoch goimg pin rc signed_tag
  # An exported GIT_DIR, GIT_WORK_TREE or GIT_CONFIG_* would have git read or verify another clone than this one.
  for t in $(compgen -e); do case "$t" in GIT_*) unset "$t" ;; esac; done
  for t in git curl ssh-keygen tar; do
    command -v "$t" >/dev/null 2>&1 || refuse "$t is not installed: the release cannot be verified, and not measured is not a pass; nothing was written"
  done
  [ -n "$D_config_url" ] || refuse "config_url is empty in $DECL: the consensus epoch of the chain cannot be read, and an image is never pinned below it; nothing was written"
  UPD="$(mktemp -d "${TMPDIR:-/tmp}/dendra-install.XXXXXX")" || fail "cannot create a temporary directory"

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
  if [ "$clone_epoch" = "$NODE_EPOCH" ] && [ "$clone_epoch" -eq "$((CHAIN_EPOCH + 1))" ]; then CHAIN_EPOCH="$clone_epoch"; fi
  if [ "$clone_epoch" -gt "$CHAIN_EPOCH" ]; then
    refuse "this clone is the tree of consensus epoch $clone_epoch, ahead of the epoch $CHAIN_EPOCH that $D_config_url declares: if the network has passed its upgrade to epoch $clone_epoch, its network-info file is not republished yet, so wait for it and run this again (never install an older release for it); otherwise this tree applies after the upgrade. Nothing was written"
  fi

  # 3. The release tag the clone sits on, verified with the clone's signers file (deploy/join.sh::release_tag_here).
  [ "$(git -C "$REPO" rev-parse --show-toplevel 2>/dev/null)" = "$REPO" ] || refuse "$REPO is not the root of a git clone: the release cannot be verified; nothing was written"
  tags="$(git -C "$REPO" tag --points-at HEAD --list 'v*' 2>/dev/null | grep -E '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$')"
  n="$(printf '%s' "$tags" | grep -c .)"
  [ "$n" = 1 ] || refuse "this clone sits on $n release tags vX.Y.Z where exactly one is required: check out a release tag (git checkout --detach refs/tags/vX.Y.Z); nothing was written"
  TAG="$tags"
  signed_tag="$(git -C "$REPO" rev-parse --verify "refs/tags/$TAG")" || refuse "cannot resolve the release tag"
  [ -f "$REPO/docker/RELEASE_SIGNERS" ] && [ -r "$REPO/docker/RELEASE_SIGNERS" ] || refuse "docker/RELEASE_SIGNERS is not readable in this clone: the release tag $TAG cannot be verified; nothing was written"
  export GIT_NO_REPLACE_OBJECTS=1
  # The ref's name is the one the signed object names (a ref v1.2.9 on the object of v1.2.3 would dodge a revocation
  # of v1.2.3), and its signature is an SSH one (deploy/join.sh::verify_tag_signature): no gpg or x509 program runs.
  t="$(git -C "$REPO" cat-file tag "$signed_tag" 2>/dev/null | sed -n '/^$/q;s/^tag //p' | head -1)"
  [ "$t" = "$TAG" ] || refuse "the ref refs/tags/$TAG points at a tag object that names '${t:-nothing}': it is not the signed release $TAG; nothing was written"
  # The dashes of a block line are composed here, so that no key-block marker is written in this file (as join.sh).
  local d='-----'
  t="$(git -C "$REPO" cat-file tag "$signed_tag" 2>/dev/null | grep "^${d}BEGIN " | tail -1)"
  [ "$t" = "${d}BEGIN SSH SIGNATURE${d}" ] || refuse "the release tag $TAG carries ${t:-no signature block}: the project signs its releases with an SSH key of docker/RELEASE_SIGNERS, and nothing else is verified; nothing was written"
  cat "$REPO/docker/RELEASE_SIGNERS" > "$UPD/signers" || fail "cannot read release signers"
  why="$(git -C "$REPO" -c gpg.program=/bin/false -c gpg.x509.program=/bin/false -c gpg.ssh.allowedSignersFile="$UPD/signers" verify-tag "$signed_tag" 2>&1)" \
    || refuse "the release tag $TAG does not verify with docker/RELEASE_SIGNERS of this clone ($(printf '%s' "$why" | head -1)); nothing was written"
  # The signers file vouches for itself on a first install (the HTTPS clone is trusted for it, as for the genesis pin):
  # its fingerprints are printed to be compared with the project's published keys, and its SHA-256 is recorded in the
  # .env of this chain id, so that a later run over another signers file is refused unless --accept-new-signers.
  SIGNERS_SHA="$(sha256sum "$UPD/signers" | cut -d' ' -f1)"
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
  done < "$UPD/signers"

  # 4. The signed revocations, fetched from origin into this clone; dendra-updater reads them (step 6). Never forced:
  #    a revocation already here is never replaced by another object under its name (that is a refusal to read).
  local -a waits=()
  ! command -v timeout >/dev/null 2>&1 || waits=(timeout -k 10 600)
  "${waits[@]}" git -C "$REPO" fetch --no-tags origin \
    'refs/tags/revoke-*:refs/tags/revoke-*' >/dev/null 2>"$UPD/fetch.err" \
    || fail "the signed revocations could not be fetched from origin into this clone ($(grep -vE '^[[:space:]]*$' "$UPD/fetch.err" | tail -2 | tr '\n' ' ')): a revoked release cannot be ruled out; a revoke-<n> that origin now names differently is left as it is and needs a look; nothing was written"

  # The signed tag fixes both the verifier source and its build image.
  mkdir -p "$UPD/source" || fail "cannot prepare the signed source"
  (set -o pipefail; git -C "$REPO" archive "$signed_tag^{commit}" chain docker/Dockerfile.miner-go | tar -xf - -C "$UPD/source") || fail "cannot extract the signed verifier source"
  goimg="$(sed -n 's/^FROM \(golang:[^ ]*@sha256:[0-9a-f]\{64\}\) AS build$/\1/p' "$UPD/source/docker/Dockerfile.miner-go" 2>/dev/null | head -1)"
  [ -n "$goimg" ] || refuse "docker/Dockerfile.miner-go names no Go image pinned by digest for its build stage (golang:<version>@sha256:<64 hex>): dendra-updater cannot be built; nothing was written"
  ensure_image "$goimg" "build the release verifier"
  say "Building dendra-updater from the signed source. The build downloads Go modules."
  docker run --rm --pull=never -u "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOMODCACHE=/tmp/go-mod \
      -e GOTOOLCHAIN=local -e CGO_ENABLED=0 -e GOFLAGS=-mod=readonly \
      -v "$UPD/source/chain:/src:ro" -v "$UPD:/out" -w /src "$goimg" \
      go build -trimpath -buildvcs=false -o /out/dendra-updater ./cmd/dendra-updater > "$UPD/build.log" 2>&1 \
    || fail "dendra-updater could not be built from this clone (last lines: $(tail -3 "$UPD/build.log" | tr '\n' ' ')); nothing was written"
  [ -x "$UPD/dendra-updater" ] || fail "the build left no dendra-updater; nothing was written"

  # 6. The image the release signs (chain/cmd/dendra-updater/imagepin.go): 0 pinned, 2 refused, 3 not measured.
  pin="$("$UPD/dendra-updater" image-pin --tag "$TAG" --file miner-go-image.txt --kit "$REPO" --min-epoch "$CHAIN_EPOCH" --signers "$UPD/signers" 2>"$UPD/pin.err")"; rc=$?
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
# An earlier updater rolls back on any failure and knows nothing of a withdrawal asked here.
[ "$recover_shared" = 1 ] ||
trap 'release_installed_judge || say "The miner is still draining. Wait for pending jobs and check docker ps before retrying."; rm -rf "$UPD"' EXIT

primary_signer=""
if [ -n "$SLOT_CARDS" ] && [ -f "$ROOT_ENV" ]; then
  primary_signer="$(installed_setting "$ROOT_ENV" DENDRA_SLOT_PRIMARY_SIGNER)" ||
    refuse "the recorded primary signer is unreadable"
fi
# The reader can include arbitrary tool output in why. Report the cause without copying its detail.
signer_reason(){
  case "$1" in
    *"permission denied"*) why="permission denied" ;;
    *"keyring-passphrase does not exist"*|"passphrase missing:"*) why="passphrase missing" ;;
    "passphrase missing or wrong"*|"the keyring passphrase is missing or wrong"*) why="passphrase missing or wrong" ;;
    *"passphrase is shorter than"*) why="the keyring passphrase is too short" ;;
    "passphrase unreadable"*) why="passphrase unreadable" ;;
    "no identity resolved yet"*) why="no identity resolved yet" ;;
    "two keyrings"*) why="two keyrings" ;;
    "two passphrases"*) why="two passphrases" ;;
    "no key named "*) why="the recorded key is missing" ;;
    "keyring unreadable"*) why="keyring unreadable" ;;
    "dendrad could not be run:"*) why="dendrad could not be run" ;;
    *) why="the key reader returned no valid signing address" ;;
  esac
}

read_slot_keys(){
  # Docker would recreate a missing named volume if it disappeared during the pull.
  docker volume inspect "$volume" >/dev/null || refuse "The key volume for slot $slot is no longer available."
  report="$(docker run --rm --pull=never --network none --read-only --tmpfs /tmp \
    --cap-drop ALL --security-opt no-new-privileges -e GOMAXPROCS=4 \
    --mount "type=volume,src=$volume,dst=/data/keys,readonly,volume-nocopy" \
    --mount "type=bind,src=$dir/secrets,dst=/run/dendra-secrets,readonly" \
    "$reader" keys "$@" 2>/dev/null)"
}

# Before the first rename the miner can reopen the key by its installed name (identity.Open).
resume_first_start(){
  local name report
  [ "$slot" = 0 ] && [ "${#SLOT_UUIDS[@]}" = 1 ] && [ "$moving_shared" = 0 ] && [ -z "$primary_signer" ] || return 1
  [ "$ID_STATE" = kept ] || return 1
  name="$(installed_setting "$dir/.env" DENDRA_MINER_ID)" || return 1
  [ "$name" = "$MINER_ID" ] || return 1
  read_slot_keys list || return 1
  python3 -I -c '
import json, re, sys
key, = json.load(sys.stdin)
if key["name"] != sys.argv[1] or not re.fullmatch("dendra1[02-9ac-hj-np-z]{38}", key["address"]):
    sys.exit(1)
' "$name" <<< "$report" 2>/dev/null
}

read_slot_signer(){
  local report rc=0
  read_slot_keys address /data/keys || rc=$?
  if [ "$rc" = 125 ]; then
    why="Docker could not start the key check. Check Docker and retry"
    return 1
  fi
  if [ "$(grep -c '^identity=' <<< "$report")" != 1 ] || [ "$(grep -c '^address=' <<< "$report")" != 1 ]; then
    why="the key reader must return one identity and one address"
    return 1
  fi
  id="$(sed -n 's/^identity=//p' <<< "$report")"
  address="$(sed -n 's/^address=//p' <<< "$report")"
  if [ "$rc" = 3 ] && [ -z "$id$address" ] && [ "$(grep '^at_rest=' <<< "$report")" = at_rest=none ]; then
    if [ "$slot" = 0 ] && { [ "$moving_shared" = 1 ] || [ -n "$primary_signer" ]; }; then
      refuse "the original signing volume is empty"
    fi
    return 0
  fi
  if [ "$rc" = 0 ] && [[ $id =~ ^dm1[a-z0-9]+$ && $address =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]]; then
    return 0
  fi
  signer_reason "$(sed -n 's/^why=//p' <<< "$report")"
  if [ "$why" = "no identity resolved yet" ] && [ "$rc" = 3 ] && [ -z "$id$address" ] &&
    [ "$(grep '^at_rest=' <<< "$report")" = at_rest=encrypted ]; then
    resume_first_start && return 0
  fi
  return 1
}

protect_passphrase(){
  priv chmod 0700 "$SEC" || fail "cannot set the mode of $SEC"
  priv chmod 0400 "$PF" || fail "cannot set the mode of $PF"
  priv chown -h 65532:65532 "$SEC" "$PF" || fail "cannot give $SEC and $PF to 65532:65532 (the image's user)"
}

# An earlier restore can leave the passphrase readable only by the installing user or root.
repair_passphrase(){
  local SEC="$dir/secrets" PF="$dir/secrets/keyring-passphrase" owner user
  [ "${#SLOT_UUIDS[@]}" = 1 ] && [ "$slot" = 0 ] || return 1
  [ -d "$SEC" ] && [ ! -L "$SEC" ] && ! priv test -L "$PF" && priv test -f "$PF" && priv test -s "$PF" || return 1
  owner="$(priv stat -c '%u:%h' "$PF")" || return 1
  user="$(id -u)" || return 1
  case "$(stat -c %u "$SEC")" in
    0|"$user"|65532) ;;
    *) return 1 ;;
  esac
  case "$owner" in
    0:1|"$user:1"|65532:1) ;;
    *) return 1 ;;
  esac
  protect_passphrase
}

check_key_reader(){
  local attempt why=""
  for attempt in 1 2; do
    if [ -z "$reader" ]; then
      verify_release
      reader="$IMAGE"
      ensure_image "$reader" "read the signing keys"
    fi
    if [ "$why" = "permission denied" ]; then
      repair_passphrase
    fi
    read_slot_signer && return 0
    [ "$attempt" = 1 ] || break
    if [ -z "$IMAGE" ]; then
      say "The installed image could not check slot $slot ($why). Trying the signed release."
      reader=""
    elif [ "$why" != "permission denied" ]; then
      break
    fi
  done
  if [ "$why" = "no identity resolved yet" ]; then
    local step="If the key already has a dm1 name, write that name to /data/keys/resolved-identity."
    [ "$slot" = 0 ] || card_refusal "$why in $volume. $step"
    refuse "$why in $volume. $step"
  fi
  [ "$slot" = 0 ] || card_refusal "cannot verify the signing key of slot $slot ($why)"
  refuse "cannot verify the original signing key ($why). Restore $dir/secrets/keyring-passphrase or check --dir."
}

check_slot_signers(){
  local slot dir volume id address reader=""
  local -A addresses=() identities=()
  if [ -f "$ROOT_DIR/miner-image" ] && [ -f "$ROOT_ENV" ]; then
    reader="$(installed_setting "$ROOT_ENV" DENDRA_MINER_GO_IMAGE)" || reader=""
    [ "$reader" = "$(cat "$ROOT_DIR/miner-image")" ] || reader=""
    if [ -n "$reader" ] && ! (image_form "$reader" "installed image") 2>/dev/null; then
      reader=""
    fi
  fi
  if [ -n "$reader" ]; then
    ensure_image "$reader" "check the restored keys" retry || reader=""
  fi
  for slot in "${!key_volumes[@]}"; do
    dir="${key_dirs[slot]}"
    volume="${key_volumes[slot]}"
    check_key_reader
    [ -n "$id" ] || continue
    [ -z "${identities[$id]:-}${addresses[$address]:-}" ] ||
      card_refusal "two card slots have the same signing identity. Restore the matching backup for each card"
    if [ "$slot" = 0 ]; then
      [ -z "$primary_signer" ] || [ "$primary_signer" = "$address" ] ||
        refuse "the original signing address has changed"
      [ "$moving_shared" = 0 ] || primary_signer="$address"
    fi
    identities[$id]=1
    addresses[$address]=1
  done
}

# Check every accessible passphrase before downloading anything. The miner reads protected ones as their owner.
check_key_volumes(){
  local volumes slot suffix dir volume
  local -a key_dirs=() key_volumes=()
  volumes="$(docker volume ls -q)" || refuse "cannot list the installed key volumes"
  for slot in "${!SLOT_UUIDS[@]}"; do
    suffix=""
    dir="$ROOT_DIR"
    if [ "$slot" != 0 ]; then
      suffix="-g$slot"
      dir="$dir/gpu/$slot"
    fi
    volume="dendra-$NETWORK$suffix-miner-keys"
    if [ "$slot" = 0 ] && { [ "$moving_shared" = 1 ] || [ -n "$primary_signer" ]; }; then
      grep -Fxq "$volume" <<< "$volumes" || refuse "the original signing volume is missing"
      grep -Fxq "dendra-$NETWORK-miner-state" <<< "$volumes" || refuse "the original miner state volume is missing"
    fi
    if ! grep -Fxq "$volume" <<< "$volumes"; then
      continue
    fi
    if [ ! -d "$dir/secrets" ] || [ -x "$dir/secrets" ]; then
      if ! [ -s "$dir/secrets/keyring-passphrase" ]; then
        [ "$slot" = 0 ] || card_refusal "restore the matching passphrase for slot $slot"
        refuse "Restore $dir/secrets/keyring-passphrase for $volume or use --dir to select its installation."
      fi
    fi
    key_dirs[slot]="$dir"
    key_volumes[slot]="$volume"
  done
  [ "${#key_volumes[@]}" -gt 0 ] || return 0
  check_slot_signers
}
check_key_volumes

if [ "$IMAGE_FROM" = release ] && [ -z "$IMAGE" ]; then
  verify_release
fi

# A card the host lists is given to the engine only when Docker can hand it to a container, tested the way compose asks
# for it (the reservation of docker-compose.gpu.yml is driver nvidia, count all, capability gpu: docker run --gpus all),
# in the engine's own pinned image (x-ollama-image of docker-compose.yml): --entrypoint is required, for the image's
# entrypoint is ollama. A card that is seen and not handed over is a refusal, not a warning: a miner without its card
# serves no model (selftest/guard.go), and an update that started it without one would put a working engine back on the
# CPU. --no-gpu is the stated way to go without.
check_gpu(){
  case "$GPU_STATE" in
    seen)
      [ -r "$GPU_COMPOSE" ] || refuse "this host has an NVIDIA card, and $GPU_COMPOSE, which gives it to the engine, is not in this clone: use a clone of a release that ships it (or pass --no-gpu, for a machine that only judges); nothing was written"
      OLLAMA_IMAGE="$(sed -n 's/^x-ollama-image: &ollama-image "\(.*\)"$/\1/p' "$KITDIR/docker-compose.yml" | head -1)"
      [[ $OLLAMA_IMAGE =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] \
        || refuse "the engine's image that docker-compose.yml pins (its x-ollama-image line) cannot be read, so whether Docker hands the card to a container was not measured; nothing was written"
      say "[..] testing that Docker hands the card to a container, in the engine's image (the first run pulls that image)"
      # As the engine runs it (docker-compose.yml, service ollama: user 65532, no capability, no new privilege), for a host
      # whose device nodes only root can open would pass a test run as root and fail the engine.
      local device=all listed
      [ -z "$CARD_UUID" ] || device="device=$CARD_UUID"
      if gout="$(docker run --rm --gpus "$device" -u 65532:65532 --cap-drop ALL --security-opt no-new-privileges:true --entrypoint nvidia-smi "$OLLAMA_IMAGE" -L 2>&1)"; then
        if [ -n "$CARD_UUID" ]; then
          listed="$(sed -nE 's/^GPU [0-9]+: .+ [(]UUID: (GPU-[a-f0-9-]+)[)]$/\1/p' <<< "$gout")"
          if [ -z "$listed" ] && { [[ ",$saved_cards," == *",$CARD_UUID,"* ]] || [ "$discover_cards" = all ]; }; then exit 77; fi
          [ "$listed" = "$CARD_UUID" ] && [ "$(grep -c '^GPU ' <<< "$gout")" = 1 ] || refuse "Docker did not expose exactly $CARD_UUID"
        fi
        if [ "$NETWORK" = mainnet ] && [ -z "$CARD_UUID" ]; then
          grep -Eq '^GPU [0-9]+: .+ [(]UUID: GPU-[a-fA-F0-9-]+[)]$' <<< "$gout" || refuse "Docker did not report an NVIDIA card in the engine container"
        fi
        say "[ok] Docker hands the card to a container: it goes to the engine ($GPU_N seen, $GPU_NAME)"
      else
        if [ -n "$CARD_UUID" ]; then
          docker image inspect --format '{{.Id}}' "$OLLAMA_IMAGE" >/dev/null 2>&1 || exit 78
          if [ "$moving_shared" = 1 ] || [ "$discover_cards" = all ]; then exit 77; fi
          if [[ ",$saved_cards," == *",$CARD_UUID,"* ]]; then exit 77; fi
        fi
        local cause="Docker could not use the card"
        case "$gout" in
          *"could not select device driver"*) cause="Docker could not select device driver" ;;
          *"permission denied"*) cause="Docker reported permission denied" ;;
          *"cannot connect"*|*"Cannot connect"*) cause="Docker could not connect to its service" ;;
        esac
        # Whatever the cause, Docker's own last words follow it: bounded, printable ASCII only.
        local said
        said="$(printf '%s\n' "$gout" | grep -v '^[[:space:]]*$' | tail -2 | tr '\n\r\t' '   ' | LC_ALL=C tr -cd '[:print:]' | cut -c1-300)" || said=""
        [ -z "$said" ] || cause="$cause (docker said: $said)"
        refuse "$GPU_N NVIDIA cards seen. $cause. Check the NVIDIA container toolkit. If unconfigured, run sudo nvidia-ctk runtime configure --runtime=docker and restart Docker. Verify with docker run --rm --gpus $device -u 65532:65532 --cap-drop ALL --security-opt no-new-privileges:true --entrypoint nvidia-smi $OLLAMA_IMAGE -L. Use --no-gpu only to judge without a card. Nothing was written"
      fi ;;
    off) say "[i] --no-gpu: the engine gets no card ($GPU_N seen, $GPU_NAME)" ;;
    *)   say "[!] no NVIDIA card seen (nvidia-smi absent, failing or listing no card): the engine runs on the CPU, where the miner's serve guard refuses a model, so this machine serves no model. The judge (--judge on) runs on the CPU and is not affected." ;;
  esac
}
if [ -n "$SLOT_CARDS" ] && [ "$inventory_unread" = 0 ]; then
  checked="$(kit_card_memory "" partial)" || card_refusal "the NVIDIA inventory could not be confirmed"
  [ "$checked" = "$slot_readings" ] || card_refusal "the NVIDIA inventory changed during the check"
fi
working_cards=0
declare -A unconfirmed=()
for slot in "${!SLOT_UUIDS[@]}"; do
  CARD_UUID="${SLOT_UUIDS[slot]}"
  if [ -n "$CARD_UUID" ] && [ "${SLOT_MODELS[$CARD_UUID]}" = absent ]; then continue; fi
  [ -z "$CARD_UUID" ] || GPU_COMPOSE="$KITDIR/docker-compose.card.yml"
  # shellcheck disable=SC2030  # the subshell is deliberate: each card is checked with its own GPU_N and GPU_NAME, kept out of the installer
  rc=0
  if [ "$moving_shared" = 1 ]; then
    ( GPU_N=1; GPU_NAME="$CARD_UUID"; check_gpu ) >/dev/null 2>&1 || rc=$?
  else
    ( [ -z "$CARD_UUID" ] || { GPU_N=1; GPU_NAME="$CARD_UUID"; }; check_gpu ) || rc=$?
  fi
  if [ "$rc" != 0 ] && [ "$NETWORK" = mainnet ]; then
    rc=0
    # shellcheck disable=SC2030  # the probe runs in a subshell on purpose: GPU_N and GPU_NAME must not leak out
    ( [ -z "$CARD_UUID" ] || { GPU_N=1; GPU_NAME="$CARD_UUID"; }; check_gpu ) || rc=$?
  fi
  if [ "$rc" != 0 ]; then
    if [ "$moving_shared" = 1 ] && { [ "$rc" != 77 ] || [ "$discover_cards" != all ]; }; then
      card_refusal "Docker could not expose each selected card"
    fi
    if [ "$rc" = 78 ]; then
      if [[ ",$saved_cards," == *",$CARD_UUID,"* ]]; then
        unconfirmed[$CARD_UUID]=1
        say "The probe image is unavailable. Keeping the installed slot for $CARD_UUID. Check docker image ls and retry after the download finishes."
        continue
      fi
      if [ "$discover_cards" = all ] && [ -n "$saved_cards" ] && [ "$CARD_UUID" != "$replacement_new" ]; then
        SLOT_MODELS[$CARD_UUID]=absent
        say "Card $CARD_UUID is waiting for the probe image. Check docker image ls and retry after the download finishes."
        continue
      fi
      fail "the card probe image is unavailable"
    fi
    if [ "$rc" = 77 ]; then
      [ "$CARD_UUID" != "$replacement_new" ] || refuse "Docker could not confirm the replacement card"
      project=dendra-miner-mainnet; [ "$slot" = 0 ] || project="$project-g$slot"
      if [[ ",$saved_cards," != *",$CARD_UUID,"* ]] || slot_confirmed_absent "$CARD_UUID" || card_engine_failed "$project" "$CARD_UUID"; then
        SLOT_MODELS[$CARD_UUID]=absent
        say "Card $CARD_UUID is unavailable. Docker could not hand it to a container. Check nvidia-smi -L. The next daily visit looks at it again."
      else
        unconfirmed[$CARD_UUID]=1
        say "The probe could not confirm card $CARD_UUID. Keeping its installed binding. Check nvidia-smi -L and Docker GPU access before retrying."
      fi
      continue
    fi
    exit "$rc"
  fi
  working_cards=$((working_cards + 1))
done
if [ "$UPDATE_REPLAY:${DENDRA_CARD_VISIT:-}" = 1:1 ] && [ -n "$shared_reason" ]; then
  if ! grep -Fxq -- "$shared_reason" "$ROOT_DIR/.card-layout-reason" 2>/dev/null; then
    printf '%s\n' "$shared_reason" | put_file "$ROOT_DIR/.card-layout-reason" 0600 || fail "cannot record the card layout decision"
  fi
  exit 0
fi
if [ -n "$SLOT_CARDS" ]; then
  [ "$working_cards" -gt 0 ] || [ "$moving_shared" = 0 ] || card_refusal "Docker could not expose each selected card"
  [ "$working_cards" -gt 0 ] || refuse "Docker could not expose any selected card. The installed miners have been left running."
  if [ "$manual_settings" = 1 ] && [ "${#unconfirmed[@]}" -gt 0 ]; then
    refuse "Docker could not confirm every installed card for the requested settings. Run the installer again."
  fi
  reachable=()
  for card in "${SLOT_UUIDS[@]}"; do
    if [ "${SLOT_MODELS[$card]}" != absent ] || [[ ",$saved_cards," == *",$card,"* ]]; then reachable+=("$card"); fi
  done
  if [ "${#reachable[@]}" != "${#SLOT_UUIDS[@]}" ]; then
    [ "${#reachable[@]}" -gt 0 ] || refuse "Docker could not expose a supported card"
    SLOT_UUIDS=("${reachable[@]}")
    SLOT_CARDS="$(IFS=,; echo "${SLOT_UUIDS[*]}")"
    check_mainnet_disk
  fi
fi
if [ "$GPU_STATE" = seen ]; then GPU_STATE=on; GPU_ON=1; fi
# Without a card, and with the judge off, nothing on this machine would serve: refused, as a card Docker cannot hand over.
if [ "$GPU_ON" != 1 ] && [ "$JUDGE" = off ]; then
  refuse "With $([ "$GPU_STATE" = off ] && echo "--no-gpu" || echo "no visible NVIDIA card") and --judge off, this machine would serve nothing. Check nvidia-smi -L and Docker GPU access, or pass --judge on to judge on the CPU. Nothing was written."
fi

if [ "$NETWORK" = mainnet ]; then
  ensure_image "$IMAGE" "start the miner"
fi
# The daily budget probe of one identity decides whether its work model may be pulled now. An installed miner whose
# card memory cannot be read keeps its old containers: the update refuses before it writes anything, as v1.0.4 did
# (a paused model pull would leave the new release idle until the next daily visit). A first start has nothing to
# protect and starts paused until the daily check can verify the card.
declare -A budget_decided=()
BUDGET_DECIDED=""
work_budget(){ # <chain dir> <project> <card> <model>; sets BUDGET_DECIDED
  local dir="$1" project="$2" card="$3" model="$4" first=0 rows paused=""
  local why="Cannot check work model memory. Check the NVIDIA driver and run this installer again. The installed miner has been left running."
  [ ! -f "$dir/.work-model-paused" ] || paused=paused
  if [ -f "$dir/.env" ]; then
    model="$(installed_setting "$dir/.env" DENDRA_MODEL_ID)" || model=""
    [ "$model" = "$(installed_setting "$dir/dendra-miner.conf" models)" ] || model=""
  else first=1; model=""; fi
  if [ -n "$SLOT_CARDS" ]; then rows="$slot_readings"; else rows="$(kit_card_memory "$gl" partial)" || rows=""; fi
  if ! BUDGET_DECIDED="$(kit_work_model "$KITDIR" "$project" "$IMAGE" "$card" "$first" "$rows" "$model" "$paused" "$dir" "$WSL_DISTRO" "${NODE:-${D_node:-}}")"; then
    BUDGET_DECIDED=unread
    # A failed probe on a first start is tolerated only where the card layout is already shared or unread.
    [ "$first" = 0 ] || [ -n "$shared_reason" ] || [ "$inventory_unread" = 1 ] ||
      refuse "The kit could not choose a work model for this card. Correct the cause given in the lines above, then run this installer again. Nothing was started."
  fi
  [ "$BUDGET_DECIDED" != unread ] || [ "$first" = 1 ] || refuse "$why"
}
# Probe every installed identity before the first write, so that one unread card cannot leave the others replaced.
if [ "$NETWORK" = mainnet ] && [ "$GPU_STATE" = on ] && [ "$CPU_JUDGE" = 0 ]; then
  for b_slot in "${!SLOT_UUIDS[@]}"; do
    b_card="${SLOT_UUIDS[b_slot]}"; b_dir="$ROOT_DIR"; b_project="dendra-miner-$NETWORK"; b_model="$MODEL"
    [ "$b_slot" = 0 ] || { b_dir="$ROOT_DIR/gpu/$b_slot"; b_project="$b_project-g$b_slot"; }
    if [ -n "$b_card" ]; then
      b_model="${SLOT_MODELS[$b_card]:-}"
      [ "$b_model" != absent ] && [ -z "${unconfirmed[$b_card]:-}" ] || continue
    fi
    [ -f "$b_dir/.env" ] || continue
    work_budget "$b_dir" "$b_project" "$b_card" "$b_model"
    budget_decided[$b_slot]="$BUDGET_DECIDED"
  done
fi
# Check all installed choices under the same lock as withdrawals, before changing any slot.
check_staking_plans(){
  [ "${#saved_staking[@]}" -gt 0 ] || return 0
  local volumes slot suffix volume expected actual try
  volumes="$(docker volume ls -q)" || refuse "Cannot list the stake volumes. Check Docker and retry the plan."
  for slot in "${!saved_staking[@]}"; do
    suffix=""; [ "$slot" = 0 ] || suffix="-g$slot"
    volume="dendra-$NETWORK$suffix-miner-keys"
    expected="${saved_staking[$slot]}"
    if ! grep -Fxq "$volume" <<< "$volumes"; then
      [[ $expected = none || $expected = unread ]] || refuse "g$slot reported $expected but its keys volume $volume is missing. Restore the matching backup and retry."
      continue
    fi
    # The hourly pass of a running miner holds the same lock for as long as its transaction takes. An update must not fail on that.
    for try in 1 2 3 4 5 6; do
      actual="$(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
        --mount "type=volume,src=$volume,dst=/data/keys" "$IMAGE" stake check-policy)" && break
      [ "$try" != 6 ] || refuse "g$slot needs a locked check of $expected. Wait for any stake operation to finish and retry."
      sleep 10
    done
    if [ "$expected" = unread ] && [[ $actual =~ ^(none|off|minimum|unreadable|target[[:space:]]([1-9][0-9]{0,12}|10000000000000))$ ]]; then
      saved_staking[$slot]="$actual"
      continue
    fi
    [ "$actual" = "$expected" ] ||
      refuse "g$slot now has automatic staking set to $actual. The plan read $expected. Check the app and run the plan again."
  done
}
check_staking_plans

# Verify every keyring before creating a wallet or starting the first project.
declare -a slot_secrets_ready
check_slot_secrets(){
  # An unattended replay can reuse correctly protected files without a sudo password.
  # The installing user cannot traverse the 0700 secrets directory, so check it read-only as its owner.
  local dir="$ROOT_DIR" suffix=""
  if [ "$1" != 0 ]; then dir="$ROOT_DIR/gpu/$1"; suffix="-g$1"; fi
  local SEC="$dir/secrets" PF="$dir/secrets/keyring-passphrase" UPNPDIR="$dir/upnp"
  local SEC_READY=0 checker p VOLS v
  if [ "$legacy_replay" = 0 ] && [ -d "$SEC" ] && [ ! -L "$SEC" ] && [ "$(stat -c '%u:%g:%a' "$SEC")" = 65532:65532:700 ] &&
     [ -d "$UPNPDIR" ] && [ ! -L "$UPNPDIR" ] && [ "$(stat -c '%u:%g:%a' "$UPNPDIR")" = 65532:65532:755 ]; then
    checker="$(sed -n 's/^x-ollama-image: &ollama-image "\(.*\)"$/\1/p' "$KITDIR/docker-compose.yml" | head -1)"
    if [[ $checker =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] &&
       docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true \
         -u 65532:65532 --mount "type=bind,src=$SEC,dst=/secrets,readonly" --entrypoint /bin/sh "$checker" \
         -ec 'p=/secrets/keyring-passphrase; test ! -L "$p" && test -f "$p" && test -s "$p" && test "$(stat -c "%u:%g:%a" "$p")" = 65532:65532:400'; then
      SEC_READY=1
    fi
  fi
  if [ "$SEC_READY" = 0 ]; then
    if [ "$(id -u)" != 0 ]; then
      if [ "$UPDATE_REPLAY" = 1 ] && [ "$1" != 0 ] && [ -n "${DENDRA_KIT_UPDATE_CRON:-}" ] &&
         [ ! -e "$dir/.env" ] && [ ! -e "$SEC" ] && [ ! -L "$SEC" ] && ! sudo -n true 2>/dev/null; then
        VOLS="$(docker volume ls -q)" || refuse "cannot check for the original key volume of slot $1"
        ! grep -Fxq "dendra-$NETWORK$suffix-miner-keys" <<< "$VOLS" || refuse "restore the matching passphrase for slot $1 before starting it"
        slot_secrets_ready[$1]=new
        return 0
      fi
      command -v sudo >/dev/null 2>&1 || refuse "chown of the passphrase to 65532:65532 needs root and sudo is not installed: run as root; nothing was written"
      if [ -n "${DENDRA_KIT_UPDATE_CRON:-}" ] && ! sudo -n true; then
        refuse "the existing keyring files could not be reused without sudo; run the installer in a terminal"
      fi
    fi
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
        if [ "$v" = "dendra-$NETWORK$suffix-miner-keys" ]; then
          refuse "the volume $v exists but $PF does not: a new passphrase would not open those keys. Run this with the --dir that holds its passphrase, or back the volume up and remove it; nothing was written"
        fi
      done
    fi
  fi
  slot_secrets_ready[$1]="$SEC_READY"
}
for slot in "${!SLOT_UUIDS[@]}"; do
  card="${SLOT_UUIDS[slot]}"
  if [ "$slot" != 0 ] && [ -n "$card" ] && [ "${SLOT_MODELS[$card]}" = absent ]; then continue; fi
  if [ "$slot" != 0 ] && [ "$moving_shared" = 1 ]; then
    # A secondary permission failure cannot cancel the existing miner's update.
    readiness="$(check_slot_secrets "$slot" && echo "${slot_secrets_ready[slot]}")" || card_refusal "cannot verify the protected files for slot $slot"
    slot_secrets_ready[slot]="$readiness"
  else
    check_slot_secrets "$slot"
  fi
done

# Only create the group lock after all key checks and image pulls have succeeded.
if [ -n "$SLOT_CARDS" ]; then
  ( umask 022; mkdir -p "$ROOT_DIR" ) || fail "cannot create $ROOT_DIR"
  lock_kit_update
  reuse_payout
fi

# --- a new wallet, before anything is written (decision 3) ---------------------------------------------------------------
# wallet_create <dir>: the image makes the wallet on this terminal and writes its address, public, to <dir>/address.
# The words go from the container to this terminal and back, nowhere else: -it gives the container this terminal (the
# kit refuses anything else, wallet/terminal.go::OpenTerminal), --log-driver none keeps the output out of Docker's logs,
# --network none and --read-only leave it nothing to send or write but the address file. TestInstallerWalletNewIsTheTerminalOnly
# runs this line as it ships.
wallet_create(){
  docker run --rm -it --log-driver none --network none --ulimit memlock=-1:-1 --read-only --cap-drop ALL --security-opt no-new-privileges -u "$(id -u):$(id -g)" -e DENDRA_RENTED_HOST -e GOMAXPROCS=4 -v "$1:/out" "$IMAGE" wallet create --address-out /out/address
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


# The previous updater writes no option snapshot. Save it before the new settings replace .env.
save_legacy_update_args(){
  local pending="$CHAINDIR/.kit-update.pending" contents commit args
  [ "$UPDATE_REPLAY" = 1 ] && [ -n "$TAG" ] && [ -e "$pending" ] || return 0
  [ -f "$pending" ] && contents="$(cat -- "$pending")" || return 1
  grep -q '^original_args=' <<< "$contents" && return 0
  commit="$(git -C "$REPO" rev-parse --verify "refs/tags/$TAG^{commit}")" || return 1
  grep -Fxq -- "candidate=$TAG" <<< "$contents" &&
    grep -Fxq -- "candidate_commit=$commit" <<< "$contents" || return 1
  args="$(sed -n 's/^DENDRA_INSTALL_ARGS=//p' "$ENVF" | head -1)"
  [ -n "$args" ] || return 1
  printf '%s\noriginal_args=%s\n' "$contents" "$args" | put_file "$pending" 0600
}

save_legacy_update_args || fail "cannot save the previous installation options before replacing $ENVF"

# The revision label makes Compose remount the file when its contents change.
# The installing user owns the private directory. Only the file is mounted.
# shellcheck disable=SC2031  # GPU_N and GPU_NAME are the values read before the loop: the per-card subshell above must not leak
store_capacity_inventory(){
  local dir="$CHAINDIR/inventory" count=null node gpu body backend=none
  if [ "$GPU_N" -gt 0 ] || [ "$GPU_COUNT_KNOWN" = 1 ]; then count="$GPU_N"; fi
  # The judge backend the miner's own inventory names (chain/cmd/dendra-miner/telemetry.go::judgeBackend over
  # internal/judgerole/gate.go::ReadGate): "cpu" when the RAM was read and reaches the judge's floor, "none" otherwise,
  # whatever seat was chosen. The floor is JUDGE_MIN_MB, which the .env hands to the miner (DENDRA_MOE_CPU_MIN_RAM_MB).
  # A local list can exclude the default CPU judge (judgerole.ReadGate).
  # The capacity registry counts a CPU judge only from this field (capacity_server.py::present_hardware).
  if [ -n "$RAM_MB" ] && [ "$RAM_MB" -ge "$JUDGE_MIN_MB" ]; then backend=cpu; fi
  local allowed
  allowed="$(sed -n 's/^DENDRA_JUDGE_ALLOWLIST=//p' <<< "$ENGINE_KEPT")" || return 1
  if [[ -n $allowed && ,$allowed, != *,qwen3:30b-a3b-instruct-2507-q4_K_M,* ]]; then backend=none; fi
  node="$(printf 'capacity/%s/%s' "$CHAIN" "$MINER_ID" | sha256sum)" || return 1
  # The GPU name contains printable ASCII. Escape the two JSON string delimiters.
  gpu="${GPU_NAME//\\/\\\\}"
  gpu="${gpu//\"/\\\"}"
  body="$(printf '{"node_id":"%s","gpu":"%s","gpu_count":%s,"vram_mb":%s,"ram_mb":%s,"model":"%s","judge_backend":"%s"}' \
    "${node:0:16}" "$gpu" "$count" "${GPU_VRAM:-null}" "${RAM_MB:-null}" "$MODEL" "$backend")"
  CAPACITY_INPUT="$dir/capacity-inventory.json"
  CAPACITY_REV="$(printf '%s' "$body" | sha256sum)" || return 1
  CAPACITY_REV="${CAPACITY_REV%% *}"
  (umask 077; mkdir -p "$dir") && chmod 0700 "$dir" &&
    printf '%s\n' "$body" | put_file "$CAPACITY_INPUT" 0444
}

initial_hardware_snapshot(){
  compose run --rm --no-deps -T hw-reader probe --hw --out /data/hw --once || echo "The initial hardware snapshot is unavailable. The reader runs during operation." >&2
}

# Cron can create a new slot as the image user. Only a private staging directory is writable
# in the container. Publish the passphrase last, before Compose can create the key volume.
prepare_new_slot(){
  local stage="$CHAINDIR/.card-slot-setup" out image
  out="$stage/out"
  [ ! -L "$stage" ] && [ ! -L "$out" ] && (umask 077; mkdir -p "$out") &&
    [ -O "$stage" ] && [ "$(stat -c %a "$stage")" = 700 ] && [ -O "$out" ] && chmod 0733 "$out" || return 1
  image="$(sed -n 's/^x-ollama-image: &ollama-image "\(.*\)"$/\1/p' "$KITDIR/docker-compose.yml")"
  image_form "$image" "the slot permission helper"
  docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    -u 65532:65532 --mount "type=bind,src=$out,dst=/prepare" --entrypoint /bin/sh "$image" -ec '
      umask 077
      mkdir -p /prepare/secrets /prepare/upnp
      chmod 755 /prepare/upnp
      p=/prepare/secrets/keyring-passphrase
      rm -f "$p.tmp"
      head -c 32 /dev/urandom | od -An -vtx1 | tr -dc 0-9a-f > "$p.tmp"
      test "$(wc -c < "$p.tmp")" -eq 64
      chmod 400 "$p.tmp"
      mv -f "$p.tmp" "$p"
    ' || return 1
  if [ ! -e "$UPNPDIR" ]; then mv -Tn "$out/upnp" "$UPNPDIR" || return 1; fi
  [ ! -L "$UPNPDIR" ] && [ "$(stat -c '%u:%g:%a' "$UPNPDIR")" = 65532:65532:755 ] &&
    [ "$(stat -c '%u:%g:%a' "$out/secrets")" = 65532:65532:700 ] &&
    mv -Tn "$out/secrets" "$SEC" && [ ! -e "$out/secrets" ] || return 1
  rm -df -- "$out/upnp" "$out" "$stage"
}

prepare_slot_files(){
  local slot="$1" CHAINDIR="$ROOT_DIR"
  [ "$slot" = 0 ] || CHAINDIR="$ROOT_DIR/gpu/$slot"
  local SEC="$CHAINDIR/secrets" PF="$CHAINDIR/secrets/keyring-passphrase" UPNPDIR="$CHAINDIR/upnp"
  local SEC_READY="${slot_secrets_ready[slot]}"
  (umask 022; mkdir -p "$CHAINDIR") || fail "cannot prepare slot $slot"
  if [ "$SEC_READY" = new ]; then
    prepare_new_slot || fail "cannot prepare the protected files for new slot $slot"
    say "[ok] keyring passphrase created: $PF (0400, 65532:65532)"
  elif [ "$SEC_READY" = 1 ]; then
    say "[ok] keyring passphrase kept: $PF (0400, 65532:65532)"
  else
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
    protect_passphrase
    say "[ok] keyring passphrase $PASS_STATE: $PF (0400, 65532:65532)"

    # The forward the node's upnp service poses on the router is kept in this directory (upnp_cli.go::upnpCLI, --trace),
    # so that deploy/mainnet-miner/upnp.sh remove takes that forward off, and no other, at the uninstallation. The image's
    # user writes it; the kit's user sees whether it is there.
    priv mkdir -p "$UPNPDIR" || fail "cannot create $UPNPDIR"
    priv chmod 0755 "$UPNPDIR" || fail "cannot set the mode of $UPNPDIR"
    priv chown -h 65532:65532 "$UPNPDIR" || fail "cannot give $UPNPDIR to 65532:65532 (the image's user)"
  fi

}

write_staking_settings(){
  [ -z "$WALLET" ] || printf 'wallet=%s\n' "$WALLET"
  [ -z "$STAKE" ] || printf 'stake_max=%s\n' "$STAKE"
  [ "$NO_AUTO_STAKE" != 1 ] || printf 'auto_stake=off\n'
}

if [ "$NETWORK" = mainnet ] && ! [ /dev/fd/9 -ef "$ROOT_DIR/.kit-update.lock" ]; then
  # Keep a first single-slot install locked until it records the release.
  ( umask 022; mkdir -p "$ROOT_DIR" ) || fail "cannot create $ROOT_DIR"
  lock_kit_update
fi

# Read once under the update lock. A kit without this setting gets one random identifier for all its slots.
telemetry_rig(){
  local id=""
  if [ -f "$ROOT_ENV" ]; then id="$(installed_setting "$ROOT_ENV" DENDRA_RIG_ID)" || return 0; fi
  if [ -z "$id" ]; then id="$(head -c 16 /dev/urandom | od -An -vtx1 | tr -dc '0-9a-f')" || return 0; fi
  if [[ $id =~ ^[0-9a-f]{32}$ ]]; then printf '%s' "$id"; fi
}
rig_id=""
if [ "$NETWORK" = mainnet ]; then rig_id="$(telemetry_rig)"; fi

# An earlier installer reads the root slot list on rollback. Protect every
# advertised identity before the first replacement of the root settings.
for slot in "${!slot_secrets_ready[@]}"; do
  [ "$slot" != 0 ] || continue
  (prepare_slot_files "$slot") || card_refusal "the protected files for slot $slot could not be prepared"
done

if [ "$moving_shared" = 1 ]; then
  [[ ! -L $shared_snapshot && ( ! -e $shared_snapshot || -f $shared_snapshot ) &&
     ! -L $shared_conf && ( ! -e $shared_conf || -f $shared_conf ) ]] &&
    put_file "$shared_conf" 0644 < "$ROOT_DIR/dendra-miner.conf" &&
    put_file "$shared_snapshot" 0600 < "$ROOT_ENV" || card_refusal "cannot preserve the shared card layout"
  rollback_cards=("${SLOT_UUIDS[@]}")
  recover_shared=1
  trap 'finish_install "$?"' EXIT
  trap 'exit 143' TERM HUP INT
fi
hold_installed_judge

apply_identity(){
  local NODE_RPC_MODE="" node_services=() remove_orphans=()
  if [ "$NETWORK" = mainnet ]; then
    if [ "$SLOT:$NODE_MODE" = 0:on ] && [ "${#SLOT_UUIDS[@]}" -gt 1 ]; then
      NODE_RPC_MODE=share
    elif [ "$SLOT" != 0 ] && [ "$(installed_setting "$ROOT_ENV" DENDRA_NODE_RPC_MODE)" = share ]; then
      if docker network inspect dendra-mainnet-noderpc >/dev/null 2>&1; then
        NODE_RPC_MODE="link"
      else
        say "The shared node network is unavailable. Card g$SLOT will use the public RPC. Run the installer again after g0 starts to restore sharing."
      fi
    fi
    if [ -n "$NODE_RPC_MODE" ] && [ ! -r "$KITDIR/docker-compose.node-$NODE_RPC_MODE.yml" ]; then
      fail "the local RPC Compose file for g$SLOT is missing. Use a complete release clone and run the installer again."
    fi
  fi
  UPNPDIR="$CHAINDIR/upnp"
  ( umask 022; mkdir -p "$CHAINDIR/windows" ) || fail "cannot create $CHAINDIR"
  lock_kit_update
  if [ "$SLOT" = 0 ] && [ -e "$ROOT_ENV" ]; then
    current="$(sed -n 's/^DENDRA_SLOT_CARDS=//p' "$ROOT_ENV")" || refuse "cannot read the installed card list"
    [ "$current" = "$saved_cards" ] || refuse "the card selection changed during installation. Run the installer again"
  fi
  if ! [ /dev/fd/7 -ef "$CHAINDIR" ]; then
    exec 7< "$CHAINDIR" || fail "cannot open $CHAINDIR"
  fi
  flock -x 7 || fail "cannot lock $CHAINDIR"

  local work_paused=0 decided="" replaces=0 keep_stopped=0 engine=ollama model_wait=21600 COMPOSE_DEADLINE=""
  if [ "$NETWORK" = mainnet ] && [ "$GPU_STATE" = on ] && [ "$CPU_JUDGE" = 0 ] && [ "$primary_paused:$SLOT" != 1:0 ]; then
    # An installed identity was probed before the first write; a new slot is probed here and may start paused.
    if [ -n "${budget_decided[$SLOT]+set}" ]; then decided="${budget_decided[$SLOT]}"
    else work_budget "$CHAINDIR" "$PROJECT" "$CARD_UUID" "$MODEL"; decided="$BUDGET_DECIDED"; fi
    if [ "$decided" = insufficient ] || [ "$decided" = unread ]; then
      work_paused=1
      printf '%s\n' "$decided" | put_file "$CHAINDIR/.work-model-paused" 0600 || fail "Cannot record the paused model pull. Run this installer again."
      if [ "$decided" = unread ]; then
        say "Card memory is unread. The daily check will retry. Check the driver with nvidia-smi and look for the card."
      else
        say "Work is paused on this card. Close games or other programs using card memory."
      fi
      say "Run $(host_line "$(printf 'bash %q --dir %q' "$KITDIR/kit_update.sh" "$DIR")") to measure again. Check that the selected model starts."
      decided="$MODEL"
    fi
    if [ "$work_paused:$decided" != 1:auto ]; then
      MODEL_TAG="$(model_tag "$decided" < "$KITDIR/docker-compose.yml")"
      [ -n "$MODEL_TAG" ] || refuse "The kit could not verify the selected work model. Run this installer again."
    fi
    MODEL="$decided"
    if [ "$work_paused" = 0 ]; then say "Your card is compatible. Model: $(kit_model_name "$MODEL")."; fi
  fi

  [ "$SLOT" != 0 ] || prepare_slot_files 0

  # Record the outgoing alias and its source before replacing the settings. A later run can retry cleanup.
  if [ "$NETWORK" = mainnet ] && [ -r "$ENVF" ]; then
    old_model="$(sed -n 's/^DENDRA_MODEL_ID=//p' "$ENVF" | head -1)"
    old_tag="$(sed -n 's/^DENDRA_MODEL_TAG=//p' "$ENVF" | head -1)"
    if [ -n "$old_model" ] && [ -z "$old_tag" ]; then
      # v1.0.0 recorded the alias only. The previous signed tree supplies the original pin on update.
      old_tag="$(git -C "$REPO" show kit-before-update:deploy/mainnet-miner/docker-compose.yml 2>/dev/null | model_tag "$old_model")"
      [ -n "$old_tag" ] || old_tag="$(model_tag "$old_model" < "$KITDIR/docker-compose.yml")"
      [ -n "$old_tag" ] || old_tag="$old_model"
    fi
    if [[ $old_model =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ && $old_tag =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ ]] &&
       { [ "$old_model" != "$MODEL" ] || [ "$old_tag" != "$MODEL_TAG" ]; }; then
      retirement="$CHAINDIR/.model-retirement"
      queue=""
      if [ -e "$retirement" ] || [ -L "$retirement" ]; then
        [ -f "$retirement" ] && queue="$(cat -- "$retirement")" || fail "cannot read the retirement queue"
      fi
      { [ -z "$queue" ] || printf '%s\n' "$queue"
        printf '%s %s\n' "$old_model" "$old_tag"
      } | sort -u | put_file "$CHAINDIR/.model-retirement" 0600 || fail "cannot record the outgoing model"
    fi
  fi

  store_capacity_inventory || fail "cannot write the miner's capacity inventory"

  if [ -n "$TAG" ]; then
    helper_sha="$(sha256sum "$UPD/dendra-updater")" || fail "cannot hash the release verifier"
    helper_sha="${helper_sha%% *}"
    put_file "$CHAINDIR/dendra-updater" 0700 < "$UPD/dendra-updater" || fail "cannot install the release verifier"
    printf '%s\n' "$IMAGE" | put_file "$CHAINDIR/miner-image" 0600 || fail "cannot record the authenticated miner image"
  fi
  local app_release=""
  if [ "$NETWORK:$SLOT" = mainnet:0 ] && [ -f "$ENVF" ]; then
    app_release="$(sed -n '/^DENDRA_APP_RELEASE=/p' "$ENVF")" || fail "cannot read the installed release"
  fi
  {
    printf '# Written by deploy/mainnet-miner/install.sh for network %s (chain id %s); rewritten on every run.\n' "$NETWORK" "$CHAIN"
    printf 'network=%s\n' "$NETWORK"
    [ "$CPU_JUDGE" = 0 ] || echo 'engine=http://ollama-cpu:11434'
    [ -z "$CARD_UUID" ] || printf 'slot=%s\n' "$SLOT"
    printf 'models=%s\n' "$MODEL"
    printf 'judge=%s\n' "$JUDGE"
    [ "$DISK_REMOTE" = 1 ] || [ -z "$NODE" ] || printf 'node=%s\n' "$NODE"
    [ -z "$OWNER" ] || printf 'owner=%s\n' "$OWNER"
    write_staking_settings
    if [ "$NODE_MODE" = on ] || [ "$NODE_RPC_MODE" = link ]; then printf 'local_node=tcp://127.0.0.1:26657\n'; fi
  } | put_file "$CONF" 0644 mounted || fail "cannot write $CONF"

  # Keep the mounted lock inode across replays for every miner.
  if [[ -L "$CONF.jury-lock" || ( -e "$CONF.jury-lock" && ! -f "$CONF.jury-lock" ) ]] ||
     ! (umask 022; : >> "$CONF.jury-lock") || ! chmod 0644 "$CONF.jury-lock"; then
    fail "cannot prepare the jury update lock"
  fi

  config_digest="$(sha256sum < "$CONF")" || fail "cannot hash $CONF"
  # A manually edited cap can return to a previous digest while the running miner still has the old inode.
  config_file="$(stat -c '%d-%i' "$CONF")" || fail "cannot identify the mounted file $CONF"
  config_revision="${config_digest%% *}-$config_file"
  # The options of this run, for kit_update.sh to run it again as it was asked: each a plain token, one space between,
  # never --yes nor --accept-new-signers (a later run asks again), a new wallet recorded as its address, and --no-node
  # only when it was asked (a node left off for the memory or the declaration is decided again on each run).
  IARGS=(--network "$NETWORK")
  [ -z "$SLOT_CARDS" ] || IARGS+=(--gpus "$SLOT_CARDS")
  [ -z "$JUDGE_REQUEST" ] || IARGS+=(--judge "$JUDGE_REQUEST")
  [ "$AUTO_UPDATE" = 1 ] || IARGS+=(--no-auto-update)
  if [ "$OWNER_SIGNS" = 1 ]; then
    IARGS+=(--owner-signs --owner "$OWNER")
    [ -z "$WALLET" ] || IARGS+=(--wallet "$WALLET")
  else
    IARGS+=(--wallet "$WALLET")
  fi
  [ -z "$NODE" ] || IARGS+=(--node "$NODE")
  if [ -n "$STAKE" ]; then IARGS+=(--stake-max "$STAKE")
  elif [ "$SLOT:$machine_auto_cap" = 0:1 ]; then IARGS+=(--stake-max auto); fi
  [ "$NO_AUTO_STAKE" != 1 ] || IARGS+=(--no-auto-stake)
  [ "$NO_NODE" != 1 ] || IARGS+=(--no-node)
  [ "$NO_UPNP" != 1 ] || IARGS+=(--no-upnp)
  [ "$NO_GPU" != 1 ] || IARGS+=(--no-gpu)
  IARGS+=(--dir "$DIR")
  for t in "${IARGS[@]}"; do
    [[ $t =~ ^[A-Za-z0-9._:/@=+,-]+$ ]] || fail "the option value '${t//[^A-Za-z0-9._:\/@=+-]/?}' is not a plain token: the options of this run cannot be recorded for an update"
  done

  {
    printf '# Written by deploy/mainnet-miner/install.sh for network %s (chain id %s); rewritten on every run.\n' "$NETWORK" "$CHAIN"
    if [ -n "$TAG" ]; then printf '# Image of release %s, verified at consensus epoch %s.\n' "$TAG" "$CHAIN_EPOCH"; fi
    [ -z "$SIGNERS_SHA" ] || printf 'DENDRA_RELEASE_SIGNERS_SHA256=%s\n' "$SIGNERS_SHA"
    if [ -n "$TAG" ]; then printf 'DENDRA_UPDATER_SHA256=%s\n' "$helper_sha"; fi
    if [ "$SLOT" = 0 ] && [ -n "$NODE_PIN" ]; then printf 'DENDRA_NODE_GO_IMAGE=%s\n' "$NODE_PIN"; fi
    if [ "$NETWORK" = mainnet ]; then
      if [ -f "$ROOT_ENV" ] && [ "$(installed_setting "$ROOT_ENV" DENDRA_NOTICES | tr -d "\"'")" = 0 ]; then
        echo DENDRA_NOTICES=0
      fi
      # The operator's own alert line survives the rewrite. The app checks the address and says what to correct.
      if [ "$SLOT" = 0 ] && [ -f "$ROOT_ENV" ]; then alert_lines "$ROOT_ENV"; fi
      app_lan="${DENDRA_APP_LAN-}"
      if [ -z "${DENDRA_APP_LAN+x}" ] && [ -f "$ROOT_ENV" ]; then app_lan="$(installed_setting "$ROOT_ENV" DENDRA_APP_LAN)"; fi
      if [[ $app_lan =~ ^(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.)[0-9.]+$ ]]; then printf 'DENDRA_APP_LAN=%s\n' "$app_lan"; fi
      [ -z "$app_release" ] || printf '%s\n' "$app_release"
      printf 'DENDRA_APP_PUBLIC=%s/app-public\n' "$ROOT_DIR"
    fi
    printf 'DENDRA_NETWORK=%s\n' "$NETWORK"
    printf 'DENDRA_TUNING_CARDS=%s\n' "$HOST_CARD_COUNT"
    printf 'DENDRA_KIT_DIR=%s\n' "$KITDIR"
    [ -z "$rig_id" ] || printf 'DENDRA_RIG_ID=%s\n' "$rig_id"
    [ -z "$WSL_DISTRO" ] || printf 'DENDRA_WSL_DISTRO=%s\n' "$WSL_DISTRO"
    [ "$primary_paused:$SLOT" != 1:0 ] || echo DENDRA_CARD_PAUSED=1
    [ "$SLOT:$recover_shared" != 0:1 ] || echo DENDRA_SLOT_MIGRATING=1
    [ "$SLOT:$discover_cards" != 0:all ] || echo DENDRA_SLOT_DISCOVERY=all
    [ "$SLOT:$cards_agreed:$OWNER_SIGNS" != 0:all:0 ] || echo DENDRA_CARDS_AGREED=all
    if [ -n "$CARD_UUID" ]; then
      printf 'DENDRA_GPU_UUID=%s\nDENDRA_SLOT_SUFFIX=%s\n' "$CARD_UUID" "$SUFFIX"
      if [ "$SLOT" = 0 ] && [ -n "$primary_signer" ]; then printf 'DENDRA_SLOT_PRIMARY_SIGNER=%s\n' "$primary_signer"; fi
      [ "$SLOT" != 0 ] || printf 'DENDRA_SLOT_CARDS=%s\n' "$SLOT_CARDS"
    fi
    [ "$CPU_JUDGE" = 0 ] || printf 'DENDRA_MODEL_ENGINE=ollama-cpu\n'
    printf 'DENDRA_MOE_CPU_MIN_RAM_MB=%s\n' "$JUDGE_MIN_MB"
    if [ "$NODE_MODE" = on ] && [ "${NODE_PIN:-$IMAGE}" = "$IMAGE" ]; then
      echo DENDRA_NODE_HEALTH_VERB=node-health-and-usage
    fi
    printf 'DENDRA_MINER_ID=%s\n' "$MINER_ID"
    # These read-only host commands have no equivalent inside the isolated reader.
    docker_version="$(docker version --format '{{.Server.Version}}' 2>/dev/null)" || docker_version=""
    if [ -r /var/lib/dpkg/status ]; then echo DENDRA_INVENTORY_PACKAGE_STATUS=/var/lib/dpkg/status; fi
    toolkit_version="$(nvidia-ctk --version 2>/dev/null | awk '/version / {print $NF; exit}')" || toolkit_version=""
    [[ $docker_version =~ ^[0-9][0-9A-Za-z.+~-]{0,80}$ ]] && printf 'DENDRA_INVENTORY_DOCKER_VERSION=%s\n' "$docker_version"
    if [[ $toolkit_version =~ ^v?[0-9][0-9A-Za-z.+~-]{0,80}$ ]]; then
      printf 'DENDRA_INVENTORY_TOOLKIT_VERSION_AT_INSTALL=%s\nDENDRA_INVENTORY_TOOLKIT_OBSERVED_AT=%s\n' "$toolkit_version" "$(date -u +%FT%TZ)"
    fi
    if [ -e /etc/hive-release ] || [ -d /hive/bin ] || [ "${DENDRA_HIVEOS:-}" = 1 ]; then echo DENDRA_INVENTORY_HIVEOS=yes; else echo DENDRA_INVENTORY_HIVEOS=no; fi
    if [ -n "${RUNPOD_POD_ID:-}${CONTAINER_ID_VAST:-}${VAST_CONTAINERLABEL:-}" ]; then echo DENDRA_INVENTORY_CLOUD_POD=yes; elif [ ! -e /.dockerenv ] && [ ! -e /run/.containerenv ]; then echo DENDRA_INVENTORY_CLOUD_POD=no; fi
    printf 'DENDRA_MINER_GO_IMAGE=%s\n' "$IMAGE"
    [ "$work_paused" = 0 ] || echo DENDRA_WORK_MODEL_PAUSED=1
    printf 'DENDRA_MODEL_ID=%s\n' "$MODEL"
    [ -z "$MODEL_TAG" ] || printf 'DENDRA_MODEL_TAG=%s\n' "$MODEL_TAG"
    printf 'DENDRA_AUTO_UPDATE=%s\n' "$AUTO_UPDATE"
    printf 'DENDRA_CONFIG_REVISION=%s\n' "$config_revision"
    printf 'DENDRA_MINER_CONF=%s\n' "$CONF"
    printf 'DENDRA_SECRETS_DIR=%s\n' "$SEC"
    [ "$JUDGE" != on ] || write_judge_profile
    printf 'DENDRA_CAPACITY_INPUT=%s\nDENDRA_CAPACITY_REV=%s\n' "$CAPACITY_INPUT" "$CAPACITY_REV"
    [ -z "$RENTED" ] || printf 'DENDRA_RENTED_HOST=1\n'
    printf 'DENDRA_P2P_PORT=%s\nDENDRA_WAN_PORT=%s\n' "$HOST_PORT" "$WAN_PORT"
    [ -z "$LAN_PEERS" ] || printf 'DENDRA_LAN_PEERS=%s\n' "$LAN_PEERS"
    [ "$RELAYED" != on ] || printf 'DENDRA_P2P_RELAY=on\n'
    printf 'DENDRA_NODE_MODE=%s\n' "$NODE_MODE"
    printf 'DENDRA_NODE_WHY=%s\n' "$(node_reason)"
    if [ "$NETWORK" = mainnet ]; then printf 'DENDRA_CARD_SLOT=%s\n' "$SLOT"; fi
    if [ -n "$NODE_RPC_MODE" ]; then printf 'DENDRA_NODE_RPC_MODE=%s\n' "$NODE_RPC_MODE"; fi
    if [ "$SLOT:$DISK_REMOTE" = 0:1 ]; then
      printf 'DENDRA_NODE_DISK_FREE_GIB=%s\nDENDRA_NODE_DISK_NEED_GIB=%s\n' "$NODE_DISK_FREE_GIB" "$NODE_DISK_NEED_GIB"
    fi
    printf 'DENDRA_UPNP=%s\n' "$UPNP"
    printf 'DENDRA_UPNP_DIR=%s\n' "$UPNPDIR"
    # What this run decided about the card (on: docker-compose.gpu.yml is in every compose call; off: --no-gpu; none: no card
    # seen). A reading, never an input: every run decides it again.
    printf 'DENDRA_GPU=%s\n' "$GPU_STATE"
    [ -z "$WPF" ] || printf 'DENDRA_WINDOWS_PORT_FORWARD=%s\n' "$WPF"
    [ -z "$WSL_HOST_MOUNT" ] || printf 'DENDRA_WSL_HOST_MOUNT=%s\n' "$WSL_HOST_MOUNT"
    [ -z "$DOCKER_DESKTOP_MOUNT" ] || printf 'DENDRA_DOCKER_DESKTOP_MOUNT=%s\n' "$DOCKER_DESKTOP_MOUNT"
    [ -z "$SNAPSHOTTER_ROOT" ] || printf 'DENDRA_CONTAINERD_SNAPSHOTTER_ROOT=%s\n' "$SNAPSHOTTER_ROOT"
    [ -z "$CONTAINERD_ROOT" ] || printf 'DENDRA_CONTAINERD_ROOT=%s\n' "$CONTAINERD_ROOT"
    [ -z "$MIN_DISK_GB" ] || printf 'DENDRA_MIN_DISK_GB=%s\n' "$MIN_DISK_GB"
    [ -z "$MIN_DISK_GB_JUDGE" ] || printf 'DENDRA_MIN_DISK_GB_JUDGE=%s\n' "$MIN_DISK_GB_JUDGE"
    [ -z "$EXT" ] || printf 'DENDRA_EXTERNAL_ADDRESS=%s\n' "$EXT"
    [ -z "$WSL_DISK_PATH" ] || wsl_disk_probe "$WSL_DISK_PATH"
    printf 'DENDRA_INSTALL_ARGS=%s\n' "${IARGS[*]}"
    [ -z "$MODEL_SOURCE_RECORDS" ] || printf '%s\n' "$MODEL_SOURCE_RECORDS"
    printf '%s' "$JUDGE_KEPT"
    [ -z "$ENGINE_KEPT" ] || printf '%s\n' "$ENGINE_KEPT"
  } | put_file "$ENVF" 0600 || fail "cannot write $ENVF"
  say "[ok] wrote $CONF and $ENVF"

  [ "$NETWORK" != mainnet ] || write_model_disk "$SLOT"

  MEMORY_COMPOSE=""
  if [ -f "$KITDIR/docker-compose.memory.yml" ]; then
    # The host parent is private. Inside the read-only bind the miner runs as 65532.
    if (umask 077; mkdir -p "$CONF.hardware") && mkdir -p "$CONF.hardware/report" && chmod 755 "$CONF.hardware/report"; then
      MEMORY_COMPOSE="$KITDIR/docker-compose.memory.yml"
    else
      say "[!] Cannot prepare the private card memory report directory. Mining continues."
    fi
  fi
  if [ "$IMAGE_FROM" = release ]; then
    {
      printf 'services:\n  miner:\n    image: %s\n' "$IMAGE"
      if [ "$NODE_MODE" = on ]; then printf '  node:\n    image: %s\n' "${NODE_PIN:-$IMAGE}"; fi
    } > "$UPD/verified-images.yml" || fail "cannot prepare the verified Compose images"
  fi
  if [ "$NETWORK" = mainnet ]; then
    # shellcheck disable=SC2174  # mode 0755 is wanted on app-public only: its parent, ROOT_DIR, was created above
    [ ! -L "$ROOT_DIR/app-public" ] && mkdir -p -m 0755 "$ROOT_DIR/app-public" || fail "cannot prepare the app address directory"
  fi
  [ "$primary_paused:$SLOT" = 1:0 ] || [ -z "$(docker ps -q --filter "label=com.docker.compose.project=$PROJECT" \
    --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False 2>/dev/null)" ] || replaces=1
  # An update that comes by itself renews a miner stopped in the app or with control.sh stop, and leaves it stopped.
  if { [ "$UPDATE_REPLAY:$replaces:${DENDRA_KIT_UPDATE_CRON:-}" = 1:0:1 ] || [ "$UPDATE_CHANNEL" = package ]; } &&
     [ -e "$ROOT_DIR/app/stopped-$SLOT" ]; then keep_stopped=1; fi
  # From here a wait ends by itself: this machine's schedule and its miner wait for this run.
  [ "$UPDATE_REPLAY" = 0 ] || COMPOSE_DEADLINE=7200
  if ! compose pull; then
    # The shared project needs these release images too. Let the updater roll back.
    if [ "$recover_shared:$SLOT" = 1:0 ]; then
      echo "The primary project's release images could not be pulled." >&2
      exit 79
    fi
    fail "docker compose pull failed: the files are written; run this command again once the image is reachable"
  fi
  if [ "$SLOT:$INSTALLED_JUDGE:$JUDGE" = 0:on:off ]; then
    remove_judge_services || fail "cannot stop and remove the previous judge services"
  fi
  if [[ $'\n'$MODEL_SOURCE_SETTINGS == *$'\n'DENDRA_MODEL_IMPORT=?* ]]; then
    local import_services=() service
    [ "$primary_paused:$SLOT" = 1:0 ] || import_services+=(model-init)
    [ "$JUDGE" != on ] || import_services+=(judge-model-init)
    for service in "${import_services[@]}"; do
      compose import-run "$service" ||
        say "The import for $service failed. Check df -h and the download error above. Free space or restore the connection, then retry and check docker ps -a."
    done
  fi
  # The new miner starts only once its engine answers and its model is there and verified. Both are done here, while the old
  # miner works: a download that hangs, a full disk or an engine that does not start then stops nothing.
  if [ "$primary_paused:$SLOT" != 1:0 ] && { [ "$replaces" = 1 ] || [ "$UPDATE_REPLAY" = 1 ] ||
     { [ "$NETWORK" = mainnet ] && [ -n "$decided" ] && [ "$work_paused" = 0 ] && [ -f "$CHAINDIR/.work-model-paused" ]; }; }; then
    [ "$CPU_JUDGE" = 0 ] || engine=ollama-cpu
    # The release an update goes back to has its model on this machine already: it is read again, not downloaded.
    ! grep -qsx phase=rollback "$CHAINDIR/.kit-update.pending" || model_wait=3600
    COMPOSE_DEADLINE=900 compose up -d --no-build "$engine" </dev/null &&
      COMPOSE_DEADLINE="$model_wait" compose up --no-deps --exit-code-from model-init model-init </dev/null ||
      fail "the engine or its model could not be made ready, so the running miner was left as it is. The lines above say why. Check df -h, then run this command again"
    COMPOSE_DEADLINE=1200
  fi
  # --remove-orphans: a reinstall with the node off (--no-node, or the judge first) removes the node's container that an
  # earlier install started, since its compose file is no longer given; its volumes are kept.
  if [ "$primary_paused:$SLOT" = 1:0 ]; then
    if [ "$NODE_MODE" = on ]; then
      node_services=(node node-observer upnp)
      [ "${NODE_RPC_MODE:-}" != share ] || node_services+=(node-share)
      compose up -d --no-build "${node_services[@]}" || fail "cannot start the local node"
    fi
    if [ "$JUDGE" = on ]; then compose up -d --no-build judge-model-init || fail "cannot start the CPU judge engine"; fi
    remove_orphans=()
    [ "${DISK_REMOTE:-}" != 1 ] || remove_orphans=(--remove-orphans)
    if [ "${keep_stopped:-}" = 1 ]; then compose create --no-build miner || fail "Compose could not renew the stopped primary miner. Check docker ps -a and retry."
    else compose up -d --no-build --no-deps "${remove_orphans[@]}" miner || fail "cannot start the primary miner"; fi
  elif [ "$keep_stopped" = 1 ]; then
    mapfile -t node_services < <(compose config --services | grep -vx miner)
    { compose create --no-build --remove-orphans && compose up -d --no-build "${node_services[@]}"; } ||
      fail "the containers of slot $SLOT could not be renewed. Check docker ps -a"
    say "The miner of slot $SLOT was stopped by its owner and stays stopped on this release. Start it in the miner app."
  else
    if ! compose up -d --no-build --remove-orphans; then
      # Compose has removed the old miner by now. The container it created is started rather than left waiting.
      [ "$replaces" = 0 ] || start_left_containers "$KITDIR" "$SLOT" || say "The miner does not run. Check docker ps -a."
      fail "docker compose up failed: the files are written; read the compose output above and run this command again"
    fi
  fi
  if [ "$NETWORK" = mainnet ]; then
    # shellcheck source=deploy/mainnet-miner/card-slots.sh
    source "$KITDIR/card-slots.sh" || fail "cannot read the card slot installer"
    [ "$keep_stopped" = 1 ] || miner_stop_marker "$ROOT_DIR" "$SLOT" start || fail "cannot remove $ROOT_DIR/app/stopped-$SLOT, the stop request of slot $SLOT. Check its permissions with ls -l and run this command again"
  fi
  if [ "$NETWORK" = mainnet ] && [ -n "$decided" ] && [ "$work_paused" = 0 ]; then
    rm -f -- "$CHAINDIR/.work-model-paused" || fail "Cannot finish recording the model pull. Run this installer again."
  fi
  # The update lock keeps the new judge out of juries from here on.
  [ "$SLOT" != 0 ] || release_installed_judge || fail "the miner is still draining: the request in its keys volume could not be removed. Run this command again"

  if [ "$primary_paused:$SLOT" != 1:0 ]; then initial_hardware_snapshot; fi
  compose run --rm --no-deps -T inventory-init || echo "The initial capacity snapshot is unavailable. The miner refreshes it during operation." >&2

  # Even the v1.0.0 updater commits the transaction on this installer's exit code.
  if [ "$UPDATE_REPLAY:$keep_stopped" = 1:0 ] && [ -f "$ROOT_DIR/.kit-update.pending" ] &&
     ! grep -Fxq 'phase=rollback' "$ROOT_DIR/.kit-update.pending" 2>/dev/null; then
    timeout -k 2 300 bash "$KITDIR/miner-ready.sh" "$KITDIR" "$NETWORK$SUFFIX" "$IMAGE" ||
      fail "the miner did not report a fresh heartbeat for the expected image within 300 seconds of its start."
  fi


  if [ "$IMAGE_FROM" = release ] && [ "$SLOT" = 0 ]; then
    local schedule_rc=0
    start_schedule || schedule_rc=$?
    if [ "$schedule_rc" = 0 ]; then
      case "$SCHEDULER" in
        systemd) say "[ok] daily automatic update scheduled by the systemd timer $(timer_unit).timer. Log: $CHAINDIR/kit-update.log" ;;
        loop) say "[ok] daily automatic update scheduled by a background process of $(id -un). Log: $CHAINDIR/kit-update.log" ;;
      esac
      [ "$SCHEDULER" = package ] || request_proof || say "[!] The test visit of the update schedule could not be asked for in $CHAINDIR. Check df -h."
    else
      manual_update
      if [ "$NETWORK:$NODE_MODE" = mainnet:on ]; then
        say "Could not schedule the daily update, node watch and Docker recovery."
        say "Run $(host_line bash "$KITDIR/network-boot.sh" "$CHAINDIR")"
      fi
    fi
  fi
  if [ -s "$CHAINDIR/.model-retirement" ]; then
    timeout 68 bash "$KITDIR/model-cleanup.sh" "$KITDIR" "$CHAINDIR" "$NETWORK$SUFFIX" --wait || true
    [ ! -e "$CHAINDIR/.model-retirement" ] || say "[i] retired models are kept until the new model is ready; the next update or install checks again."
  fi

  say "[ok] the miner of network $NETWORK is started on g$SLOT: project $PROJECT"
  if [ "$SLOT:$DISK_REMOTE" = 0:1 ]; then say "The full node on g0 is off: $NODE_WHY"; fi
  if [ "$GPU_ON" = 1 ]; then
    say "The card goes to the engine. Check it from the container: $(host_line docker exec "$PROJECT-ollama-1" nvidia-smi -L)"
  fi
  if [ "$OWNER_SIGNS" = 1 ]; then
    say "The miner waits for its registration, which the wallet $OWNER signs. The wallet needs enough for the stake and fee."
    if [ -n "$RENTED" ]; then
      say "  Sign offline on your own computer using the procedure in the miner's log:"
      say "    $(host_line docker logs "$PROJECT-miner-1")"
    else
      say "  Sign on this machine's terminal (the 24 words are typed, never shown; the key is held in memory only):"
      say "    $(miner_line wallet sign)"
      say "  or offline, with the procedure the miner's log prints ($(host_line docker logs "$PROJECT-miner-1"))."
    fi
    say "Back up, together: the Docker volume dendra-$NETWORK$SUFFIX-miner-keys and the file $PF."
    say "  The signing wallet controls the stake. The payout address can be different."
  else
    say "The miner registers itself with this machine's key and the stake the chain requires. Its payout wallet is $WALLET."
    show_staking installed
    say "  Its progress, and the reason when it waits: $(miner_line status --json)"
    say "Back up, together: the Docker volume dendra-$NETWORK$SUFFIX-miner-keys and the file $PF."
    say "  They hold this machine's key, which registered the miner and holds its stake."
  fi
  say "  Read the passphrase for the backup with: sudo cat $PF"
  say "If this machine, its passphrase or the wallet's device is lost, the guided recovery says what to do:"
  say "    $(miner_line wallet recover)"
  say "Logs: $(host_line docker logs -f "$PROJECT-miner-1")"
}

# start_schedule -> the schedule of this release, in place of any other.
start_schedule(){
  local rc=0
  # shellcheck source=deploy/mainnet-miner/update-cron.sh
  source "$KITDIR/update-cron.sh"
  if [ "$UPDATE_CHANNEL" = kit ] && [ -n "$CRON_UNIT" ] && ! cron_running; then
    priv systemctl enable --now "$CRON_UNIT" || say "[!] systemctl could not enable and start $CRON_UNIT."
  fi
  schedule_kit || rc=$?
  publish_visits || :
  return "$rc"
}

restore_shared_layout(){
  local failed_slot="$1"
  restore_shared_snapshot || fail "cannot restore the shared card layout"
  recover_shared=0
  local reason="slot $failed_slot could not start in the per-card layout"
  say "Keeping the shared layout because $reason."
  local rc=0
  # The open settings file identifies this restart to the Windows cron check.
  DENDRA_CARD_VISIT='' run_shared_installer "$reason" 5<"$ROOT_ENV" || rc=$?
  # The old updater treats 75 as an operator stop, even if this move stopped the miner.
  [ "$rc" != 75 ] || exit 1
  [ "$rc" = 0 ] || exit "$rc"
  rm -f -- "$shared_snapshot" "$shared_conf" || say "The previous layout backup could not be removed."
  exit 0
}
if [ -n "$REPLACE_CARD" ]; then
  printf '%s\n' "$REPLACE_CARD" | put_file "$replacement_record" 0600 || fail "cannot record the pending card replacement"
fi
primary_paused=0
declare -a apply_slots=()
for slot in "${!SLOT_UUIDS[@]}"; do
  card="${SLOT_UUIDS[slot]}"; slotdir="$ROOT_DIR"
  [ "$slot" = 0 ] || slotdir="$ROOT_DIR/gpu/$slot"
  if [ -n "$card" ]; then
    if [ -n "${unconfirmed[$card]:-}" ]; then
      printf '%s\n' "$card" | put_file "$ROOT_DIR/.card-slot-$slot.pending" 0600 || fail "cannot record the pending startup of slot $slot"
      continue
    fi
    if [ "${SLOT_MODELS[$card]}" = absent ]; then
      pause_card_slot "$slot" "$card" || fail "cannot finish pausing slot $slot"
      if [ "$slot" != 0 ] && [ -f "$slotdir/.env" ] && [ "$manual_settings" = 1 ]; then
        # The next automatic replay reads this slot's own settings when the card returns.
        (identity_settings "$slot"
         set -o pipefail
         { sed -E '/^[[:space:]]*(wallet|stake_max|auto_stake)[[:space:]]*=/d' "$CONF" && write_staking_settings; } |
           put_file "$CONF" 0644 mounted) || fail "cannot record the payout and stake settings for paused slot $slot"
      fi
      if [ "$slot" = 0 ] && { [ "$card_visit" = 0 ] || ! grep -Fxq DENDRA_CARD_PAUSED=1 "$ROOT_ENV"; }; then
        primary_paused=1
        apply_slots+=(0)
      fi
      continue
    fi
    if [ "$card_visit" = 1 ] && [ -e "$slotdir/.env" ] && ! slot_waiting "$ROOT_DIR" "$slot" "$card"; then
      project=dendra-miner-mainnet; [ "$slot" = 0 ] || project="$project-g$slot"
      # The first secondary needs the primary to start the share before its own project joins.
      if [ "$slot:$NODE_MODE" != 0:on ] || [ "${#SLOT_UUIDS[@]}" -le 1 ] ||
         [ "$(installed_setting "$ROOT_ENV" DENDRA_NODE_RPC_MODE)" = share ]; then
        card_engine_failed "$project" "$card" || continue
      fi
    fi
    printf '%s\n' "$card" | put_file "$ROOT_DIR/.card-slot-$slot.pending" 0600 || fail "cannot record the pending startup of slot $slot"
  fi
  apply_slots+=("$slot")
done

# If the primary is already running or its card is absent, append bindings without recreating it.
if [ -n "$saved_cards" ] && [ "$saved_cards" != "$SLOT_CARDS" ] && [[ " ${apply_slots[*]} " != *" 0 "* ]]; then
  # The judge keeps running. Its lower limit is recorded for its next start, so that it leaves the new cards their memory.
  judge_limit=()
  [ "$JUDGE" != on ] || judge_limit=(-e "s/^DENDRA_JUDGE_MEMORY=.*/DENDRA_JUDGE_MEMORY=${JUDGE_AVAILABLE}m/")
  settings="$(sed -e "s/^DENDRA_SLOT_CARDS=.*/DENDRA_SLOT_CARDS=$SLOT_CARDS/" "${judge_limit[@]}" \
    -e "/^DENDRA_INSTALL_ARGS=/s/ --gpus $saved_cards / --gpus $SLOT_CARDS /" "$ROOT_ENV")" &&
    printf '%s\n' "$settings" | put_file "$ROOT_ENV" 0600 || fail "cannot record the new card bindings"
fi
# Written before anything starts, so that no later visit starts the search either.
if [ "$NETWORK:$NO_WEB_SEARCH" = mainnet:1 ]; then
  bash "$KITDIR/search.sh" "$ROOT_DIR" off </dev/null || say "The web search is not turned off yet. The lines above say why."
fi
# This tree is on the disk before a miner is replaced, and its schedule is there: a run that is cut from here on is finished within
# minutes, whatever the release that started it. An earlier kit has the daily visit only. The installation it goes back to when
# this one fails writes its own schedule again.
finishes_update=0
if [ "$UPDATE_REPLAY:$IMAGE_FROM" = 1:release ] && [ -f "$ROOT_DIR/.kit-update.pending" ] &&
   ! grep -Fxq 'phase=rollback' "$ROOT_DIR/.kit-update.pending"; then
  finishes_update=1
  sync -f "$KITDIR" 2>/dev/null || :
  { next_visit 600 && start_schedule; } || say "[!] The schedule that finishes an interrupted update could not be written before the miner is replaced."
fi
# What a slot does when this run is told to stop: a miner that was already removed comes back from the container Compose created.
leave_running(){
  trap '' PIPE
  [ "${replaces:-0}" = 0 ] || start_left_containers "$KITDIR" "$SLOT" >/dev/null 2>&1 || :
  exit 143
}
for slot in "${apply_slots[@]}"; do
  if [ "$UPDATE_REPLAY" = 1 ] && [ -n "${DENDRA_APP_REPAIR:-}" ] &&
     grep -Fqxs "$DENDRA_APP_REPAIR" "$ROOT_DIR/.kit-update.app"; then continue; fi
  # The existing project names and volumes bind each identity across every replay.
  rc=0
  ( trap leave_running TERM HUP; identity_settings "$slot"; apply_identity ) || { rc=$?; [ "$rc" -lt 128 ] || exit "$rc"; }
  if [ "$rc" != 0 ]; then
    [ "$rc" != 79 ] || exit 1
    [ "$recover_shared" = 1 ] || exit "$rc"
    restore_shared_layout "$slot"
  fi
  if [ -n "$SLOT_CARDS" ] && [ "$primary_paused:$slot" != 1:0 ]; then
    slotdir="$ROOT_DIR"; [ "$slot" = 0 ] || slotdir="$ROOT_DIR/gpu/$slot"
    rm -f -- "$ROOT_DIR/.card-slot-$slot.pending" "$slotdir/.card-slot-paused" || fail "cannot finish recording slot $slot"
  fi
done

if [ "$UPDATE_REPLAY" = 0 ] && [ -r "$KITDIR/memtest_run.py" ]; then
  ( umask 077; exec python3 -EsB "$KITDIR/memtest_run.py" --install --due "$ROOT_DIR" ) \
    7<&- 8>&- 9>&- </dev/null 2>&1 |
    host_log "$ROOT_DIR/dendra-miner.conf.hardware/memtest.log" >/dev/null 2>&1 7<&- 8>&- 9>&- &   # nobody waits for a test that can last hours
fi
if [ "$NETWORK" = mainnet ] && { [[ " ${apply_slots[*]} " == *" 0 "* ]] || [ "$recover_shared" = 1 ]; }; then
  source "$KITDIR/app-service.sh" || fail "cannot read the miner app installer"
  install_miner_app
  # shellcheck disable=SC2181  # a plain call keeps errexit live inside install_miner_app; `|| fail` would switch it off there
  if [ "$?" != 0 ]; then
    [ "$UPDATE_REPLAY" = 1 ] || fail "the miner app installation failed"
    # The miner has reported its heartbeat on this release. Going back would stop it twice for a page.
    say "[!] The kit reached ${TAG:-this release}, but its local app did not come back. Check port 47860 and journalctl -u dendra-miner-app.service, then run \`$(host_line bash "$KITDIR/kit_update.sh" --dir "$DIR")\`."
    # The next visits try the app again (kit_update.sh::retry_app). Everything else of this release is recorded below.
    git -C "$REPO" rev-parse --verify HEAD | put_file "$ROOT_DIR/.kit-update.app" 0600 || say "Cannot record the app retry. Check df -h."
    app_missing=1
  else rm -f -- "$ROOT_DIR/.kit-update.app"; fi
  if [ -n "$shared_reason" ]; then
    printf '%s\n' "$shared_reason" | put_file "$ROOT_DIR/.card-layout-reason" 0600 || fail "cannot record the card layout decision"
  elif [ -n "$SLOT_CARDS" ]; then
    rm -f -- "$ROOT_DIR/.card-layout-reason" || fail "cannot clear the card layout decision"
  fi
  # Publish the kit release after all slot replays have passed their heartbeat checks.
  release_env="$(sed -e '/^DENDRA_APP_RELEASE=/d' -e '/^DENDRA_SLOT_MIGRATING=/d' "$ROOT_ENV")" || fail "cannot read the installed settings"
  printf '%s\nDENDRA_APP_RELEASE=%s\n' "$release_env" "$TAG" |
    put_file "$ROOT_ENV" 0600 || fail "cannot record the installed release"
  # The new release has replayed the same slots and pulled their models. Its next
  # daily check must take a new snapshot before repairing any of these settings.
  if [ "$repair_layout" = 1 ] && [ -f "$ROOT_DIR/.kit-update.pending" ]; then
    retired="$(mktemp -d "$ROOT_DIR/.model-repaired.XXXXXX")" &&
      mv -T -- "$ROOT_DIR/.model-repair.pending" "$retired" || fail "cannot finish the previous model repair"
    rm -r -- "$retired" || say "The old model repair backup could not be removed."
  fi
  if [ "$recover_shared" = 1 ]; then
    recover_shared=0
    rm -f -- "$shared_snapshot" "$shared_conf" || say "The previous layout backup could not be removed."
  fi
fi
if [[ " ${apply_slots[*]} " == *" 0 "* ]] && [ -f "$ROOT_DIR/.judge-recheck.pending" ]; then
  rm -f -- "$ROOT_DIR/.judge-recheck.pending" || say "The old judge change record could not be removed."
fi

if [ "$UPDATE_REPLAY" = 0 ]; then rm -f -- "$ROOT_DIR/.kit-removed" || fail "cannot mark the installation active. Check permissions on $ROOT_DIR."; fi
if [ -n "$REPLACE_CARD" ]; then rm -f -- "$replacement_record" || fail "cannot finish recording the card replacement"; fi
# An updater of an earlier release leaves no date for the next visit. The cards that wait for a miner are looked at first.
if [ "$finishes_update" = 1 ]; then
  if [ "${card_visit_due:-0}" = 1 ]; then : > "$ROOT_DIR/.card-visit-due"; next_visit 600 || :
  else rm -f -- "$ROOT_DIR/.card-visit-due"; next_visit 87300 || :; fi
  # 75: this release is in place without its app. The updaters of v1.0.5 to v1.0.8 keep their marker on it and come back.
  [ "${app_missing:-0}" = 0 ] || { next_visit 600 || :; exit 75; }
fi
[[ " ${apply_slots[*]} " != *" 0 "* ]] || offer_further_cards say
# The web search comes last, and its outcome is not the installer's: the miner runs. An update brings it itself, once it has
# succeeded (kit_update.sh::bring_search), and the package of HiveOS once the logs are on the screen.
if [ "$NETWORK:$NO_WEB_SEARCH:$UPDATE_REPLAY:${DENDRA_HIVEOS:-}" = mainnet:0:0: ]; then
  # It can download for minutes, so the locks are given back first: a judge stays out of the juries while its lock is held.
  release_installed_judge || say "The miner is still draining. Wait for pending jobs and check docker ps before retrying."
  exec 7<&- 8>&- 9>&-
  timeout -k 10 900 bash "$KITDIR/search.sh" "$ROOT_DIR" installed </dev/null || :
fi
# The last line says whether updates will come by themselves. An installation never fails for that alone.
if [ "$IMAGE_FROM" = release ] && [[ " ${apply_slots[*]} " == *" 0 "* ]]; then
  if [ "$UPDATE_REPLAY" = 1 ]; then
    [ "$(schedule_value scheduler)" = package ] ||
      say "Automatic update: a test visit of the new schedule comes within two minutes. The miner app shows what it found."
  else
    release_installed_judge || :
    exec 7<&- 8>&- 9>&-
    verify_schedule "${DENDRA_SCHEDULE_WAIT_S:-150}" || :
  fi
fi
