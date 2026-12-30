#!/usr/bin/env bash
# deploy/mainnet-miner/upnp.sh -- the router forward of the mainnet kit's node, taken off at the uninstallation.
#
# Earlier kits can leave port mappings that still need removal.
#   bash deploy/mainnet-miner/upnp.sh remove [--dir DIR] [--network mainnet|testnet]
#
# The node's upnp service asks the router to forward the peer port (TCP 26656) to this machine. It renews a five-minute lease
# and keeps the mapping in <dir>/<chain id>/upnp/forward.json (upnp_cli.go::upnpCLI, --trace): the gateway, the
# external port, the internal address. `remove` takes off that forward and no other:
#   * it does nothing when the kit runs under Windows that forwards the port itself (DENDRA_WINDOWS_PORT_FORWARD in
#     the kit's .env): no UPnP request is made from Linux there;
#   * it does nothing when no kit is installed in this directory, or the kit kept no forward;
#   * otherwise it runs the kit's own image, pinned by digest, on the host's network, as `dendra-miner upnp --remove`:
#     the forward is deleted only while the gateway that took it still shows it to the same address under the kit's
#     description (upnp_cli.go::upnpRemove); a forward that now goes elsewhere is left in place.
# It can be run again at any time: once nothing of the kit's is left, it has nothing to do.
#
# --dir is the --dir of install.sh (default ~/dendra-miner); --network names the kit (default mainnet).
# Exit: 0 nothing of the kit's is left to take off (taken off now, never posed, no gateway answers, or Windows forwards
# the port); 1 a real error, and the forward stays kept (the kit cannot be read, Docker is missing, the gateway
# answers and does not take it off); 2 the arguments are refused.
set -u

say(){ printf '[upnp] %s\n' "$*"; }
refuse(){ say "refused: $*"; say "Check the installation folder with pwd. From the original clone run bash deploy/mainnet-miner/upnp.sh remove and check the router for the old rule."; exit 2; }
failed(){ say "FAILED: $*"; say "Check the installation folder and run docker ps. Check the router for a rule left by this miner."; exit 1; }

[ "${1:-}" = remove ] || refuse "usage: upnp.sh remove [--dir DIR] [--network mainnet|testnet]"
shift
DIR=""; NET=mainnet
while [ $# -gt 0 ]; do case "$1" in
  --dir) [ $# -ge 2 ] && [ -n "$2" ] || refuse "--dir needs a directory"; DIR="$2"; shift 2 ;;
  --network) [ $# -ge 2 ] && [ -n "$2" ] || refuse "--network needs a name"; NET="$2"; shift 2 ;;
  *) name='(value hidden)'; case $1 in -*) name="$(printf '%s' "${1%%=*}" | tr -cd 'A-Za-z0-9-' | cut -c1-40)" ;; esac
     refuse "unknown argument $name. Nothing after an equals sign is printed." ;;
esac; done
case "$NET" in mainnet|testnet) : ;; *) refuse "--network $(printf '%s' "$NET" | tr -cd 'A-Za-z0-9' | cut -c1-20) is not mainnet or testnet" ;; esac

KITDIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd -P)"
REPO="${KITDIR%/deploy/mainnet-miner}"
[ "$REPO" != "$KITDIR" ] || refuse "this script must run from deploy/mainnet-miner/ of the clone ($KITDIR)"
[ -n "$DIR" ] || { [ -n "${HOME:-}" ] || refuse "HOME is not set: pass --dir"; DIR="$HOME/dendra-miner"; }
case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac
while [ "${#DIR}" -gt 1 ] && [ "${DIR%/}" != "$DIR" ]; do DIR="${DIR%/}"; done
[[ $DIR =~ ^/[A-Za-z0-9._/-]+$ ]] || refuse "the directory $DIR has characters the kit cannot carry (letters, digits and ._/-)"

# The kit: <dir>/<chain id>/.env, the chain id read from the declaration of the clone's tree (as install.sh names it).
CHAIN="$(tr -d '\r' < "$REPO/deploy/networks/$NET.conf" 2>/dev/null | sed -n 's/^chain_id=//p' | head -1 | tr -d '[:space:]')"
[[ $CHAIN =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || failed "deploy/networks/$NET.conf of this clone declares no chain id: the kit cannot be named, and a forward it kept cannot be found"
CHAINDIR="$DIR/$CHAIN"; ENVF="$CHAINDIR/.env"
if [ ! -e "$ENVF" ]; then say "no kit is installed in $CHAINDIR: no forward of it to take off."; exit 0; fi
[ -r "$ENVF" ] || failed "$ENVF cannot be read by this user: run as the user that installed the kit, or as root"
kitval(){ tr -d '\r' < "$ENVF" | sed -n "s/^$1=//p" | head -1; }

WPF="$(kitval DENDRA_WINDOWS_PORT_FORWARD)"
if [ -n "$WPF" ]; then say "Windows forwards the port to this system (DENDRA_WINDOWS_PORT_FORWARD=$WPF): no UPnP request is made from Linux."; exit 0; fi

UPD="$(kitval DENDRA_UPNP_DIR)"
[ -n "$UPD" ] || UPD="$CHAINDIR/upnp"
[[ $UPD =~ ^/[A-Za-z0-9._/-]+$ ]] || failed "DENDRA_UPNP_DIR of $ENVF is not an absolute path of letters, digits and ._/-"
TRACE="$UPD/forward.json"
if [ ! -e "$TRACE" ]; then say "this kit kept no forward ($TRACE): nothing to take off."; exit 0; fi

IMAGE="$(kitval DENDRA_MINER_GO_IMAGE)"
[[ $IMAGE =~ ^[a-z0-9][A-Za-z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] \
  || failed "the kit's image (DENDRA_MINER_GO_IMAGE of $ENVF) is not pinned by digest: the forward kept in $TRACE stays; take it off on the router's page"
command -v docker >/dev/null 2>&1 || failed "Docker is not installed: the forward kept in $TRACE stays; take it off on the router's page"

say "taking off the forward this kit kept in $TRACE, with $IMAGE."
docker run --rm --pull missing --network host --user 65532:65532 --read-only --cap-drop ALL \
  --security-opt no-new-privileges:true -e GOMAXPROCS=4 -v "$UPD:/data/trace" "$IMAGE" upnp --remove --trace /data/trace/forward.json
rc=$?
[ "$rc" = 0 ] || failed "the forward kept in $TRACE was not taken off (exit $rc): it stays kept; run this again, or take it off on the router's page"
exit 0
