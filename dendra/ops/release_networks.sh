#!/usr/bin/env bash
# Read the shipped network files from a local release image under its application uid.
# Usage: release_networks.sh <image> <network-dir> <image-role>
set -euo pipefail

if [[ $# != 3 ]]; then
    echo "Usage: $0 <image> <network-dir> <image-role>" >&2
    exit 1
fi
image=$1
case "$3" in
    # These jobs share the Go miner's release steps. Their Dockerfiles ship no network files.
    dendra-gateway|dendra-relay|dendra-rpc-gate|dendra-accounts) exit 0 ;;
    dendra-miner-go|dendra-miner-cloud|dendra-node) ;;
    *) printf 'Unknown network probe image role: %s\n' "$3" >&2; exit 1 ;;
esac
shopt -s nullglob
files=("$2"/*.conf)
if (( ${#files[@]} == 0 )); then
    printf 'No network declarations in %s for %s\n' "$2" "$image" >&2
    exit 1
fi
files+=("$2"/*.conf.sig)
paths=(/app/RELEASE_SIGNERS)
for file in "${files[@]}"; do
    paths+=("/app/networks/${file##*/}")
done

# The release runtime check already cached this pinned static reader. The Go
# miner image is distroless, so the probe cannot rely on its having a shell.
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
helper=$(PYTHONPATH="$root/.github" python3 -B -c 'from check_image import HELPER; print(HELPER)')
work=$(mktemp -d)
container="release-networks-${work##*.}"
seed="$container-helper"
cleanup() {
    timeout -k 2s 10s docker rm -fv "$container" "$seed" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT
timeout -k 5s 30s docker create --name "$seed" --pull never --network none "$helper" >/dev/null
timeout -k 5s 30s docker cp "$seed:/bin/busybox" "$work/busybox"
chmod 0755 "$work/busybox"

reader=/.release-networks/busybox
options=(--user 65532:65532 --entrypoint "$reader")
command=(sh -eu)
if [[ $3 == dendra-node || $3 == dendra-miner-cloud ]]; then
    # The node and cloud images start as root. Switch to an unprivileged
    # uid before opening any file, with only the caps for that switch.
    options=(--cap-add SETUID --cap-add SETGID --entrypoint /usr/bin/setpriv)
    command=(--reuid=65532 --regid=65532 --clear-groups "$reader" sh -eu)
fi
# The shell program is expanded by the reader inside the container.
# shellcheck disable=SC2016
timeout -k 5s 30s docker run --rm --name "$container" --pull never --network none --no-healthcheck \
    --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=$work/busybox,dst=$reader,readonly" \
    "${options[@]}" "$image" "${command[@]}" -c '
    set -o pipefail
    reader=$1 image=$2
    shift 2
    uid=$("$reader" id -u)
    if [ "$uid" = 0 ]; then
        printf "Refusing to read network files as root in %s\n" "$image" >&2
        exit 1
    fi
    status=0
    for path do
        if [ -f "$path" ] && bytes=$("$reader" cat "$path" | "$reader" wc -c); then
            [ "$bytes" -gt 0 ] || status=1
        else
            bytes=?
            status=1
        fi
        printf "image=%s file=%s user=%s bytes=%s\n" "$image" "$path" "$uid" "$bytes"
    done
    exit "$status"
' release-networks "$reader" "$image" "${paths[@]}"
