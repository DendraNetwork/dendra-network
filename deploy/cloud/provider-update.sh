#!/usr/bin/env bash
# Run on the operator's machine. The adapter controls one pod and its attached volume.
set -euo pipefail
umask 077
root=$(cd "$(dirname "$0")/../.." && pwd)
die() { echo "[pod update] $*" >&2; exit 1; }
usage() {
    echo "Usage: provider-update.sh verify <tag> <epoch> | apply <adapter> <state-dir> <target-tag> <epoch> <running-tag> | recover <adapter> <state-dir> <epoch> [legacy-tag]" >&2
    exit 2
}
pin() {
    case $1 in v0.*|v1.0.0|v1.0.1) die "This release predates the mainnet pod." ;; esac
    local base=()
    if [[ -n ${DENDRA_RELEASE_BASE:-} ]]; then base=(--base "$DENDRA_RELEASE_BASE"); fi
    dendra-updater image-pin --kit "$root" --file cloud-image.txt --tag "$1" --min-epoch "$2" "${base[@]}"
}
image() { [[ $1 =~ ^ghcr\.io/dendranetwork/dendra-miner-cloud@sha256:[0-9a-f]{64}$ ]]; }
case ${1:-} in
    verify) [[ $# == 3 ]] || usage; pin "$2" "$3"; exit ;;
    apply) [[ $# == 6 ]] || usage; epoch=$5 ;;
    recover) [[ $# == 4 || $# == 5 ]] || usage; epoch=$4 ;;
    *) usage ;;
esac
[[ $epoch =~ ^[1-9][0-9]*$ ]] || die "Supply the current consensus epoch."
action=$1 adapter=$2 state=$3
[[ -x $adapter ]] || die "Adapter is not executable."
mkdir -p -- "$state"
exec 8>"$state/lock"
flock -n 8 || die "An update is in progress."
journal=$state/pending
legacy_tag=
if [[ $action == recover ]]; then legacy_tag=${5:-}; fi
# Keep the lock in an outstanding provider call if the controller is killed.
driver() { timeout --kill-after=10s 40m "$adapter" "$@"; }
healthy() {
    local running observed
    running=$(driver current) && [[ $running == "$1" ]] &&
        observed=$(driver healthy "$1") && [[ $observed == "$2" ]] &&
        running=$(driver current) && [[ $running == "$1" ]]
}
finish() { rm -- "$journal"; sync -f "$state"; }
rollback() {
    local saved verified
    mapfile -t saved < "$journal"
    if [[ ${#saved[@]} == 2 && -n $legacy_tag ]]; then saved+=("$legacy_tag"); fi
    [[ ${#saved[@]} == 3 ]] && image "${saved[0]}" && [[ ${saved[1]} =~ ^dm1[a-z0-9]+$ ]] ||
        die "Unreadable recovery journal. Inspect the running pod."
    verified=$(pin "${saved[2]}" "$epoch") && [[ $verified == "${saved[0]}" ]] ||
        die "Recovery release verification failed. Keep the journal and inspect the running pod."
    driver replace "${saved[0]}" && healthy "${saved[0]}" "${saved[1]}" ||
        die "Recovery unconfirmed. Keep the journal and run recover again."
    finish
    echo "[pod update] Recovered ${saved[0]} for ${saved[1]}."
}
if [[ -f $journal ]]; then
    rollback
    [[ $action == recover ]] || die "Interrupted update recovered. Re-run apply to start another update."
    exit 0
fi
[[ $action == apply ]] || { echo "[pod update] No pending update."; exit 0; }
target=$(pin "$4" "$5") && image "$target" || die "Release verification failed."
old=$(driver current) && image "$old" || die "Cannot read the running image digest."
identity=$(driver healthy "$old") && [[ $identity =~ ^dm1[a-z0-9]+$ ]] &&
    observed=$(driver current) && [[ $observed == "$old" ]] || die "Cannot establish a healthy starting identity."
[[ $target != "$old" ]] || { echo "[pod update] Already healthy at $target."; exit 0; }
verified=$(pin "$6" "$epoch") && [[ $verified == "$old" ]] || die "Running digest does not match a verified recovery release."
printf '%s\n' "$old" "$identity" "$6" > "$journal.new"
mv -- "$journal.new" "$journal"
sync -f "$state"
on_exit() {
    local rc=$?
    trap - EXIT INT TERM HUP
    if [[ -f $journal ]]; then rollback; fi
    exit "$rc"
}
trap on_exit EXIT
trap 'exit 1' INT TERM HUP
driver replace "$target" && healthy "$target" "$identity" || die "Candidate failed its health check."
finish
echo "[pod update] Healthy at $target for $identity."
