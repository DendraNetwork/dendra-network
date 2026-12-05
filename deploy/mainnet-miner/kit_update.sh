#!/usr/bin/env bash
# deploy/mainnet-miner/kit_update.sh -- the signed update of an installed mainnet kit, within bounds.
#
# What it does, and nothing else: it moves this clone to the newest release tag origin publishes and replays the
# installation this kit recorded, from the tree of that tag:
#   bash deploy/mainnet-miner/install.sh $DENDRA_INSTALL_ARGS --yes
# where DENDRA_INSTALL_ARGS is read from the kit's .env (<dir>/<chain id>/.env, the options of the run that
# installed it, written by deploy/mainnet-miner/install.sh). Every bound is a refusal, not a warning:
#   * the candidate is a tag vMAJOR.MINOR.PATCH that origin publishes (never a local tag, never a branch), an
#     annotated tag object that names itself and a commit;
#   * the tag carries an SSH signature that verifies with this clone's docker/RELEASE_SIGNERS, never with the file
#     the candidate ships, under git's own namespace, with gpg.program pointed at /bin/false; and that file is the
#     one the kit recorded (DENDRA_RELEASE_SIGNERS_SHA256);
#   * the candidate ships the same docker/RELEASE_SIGNERS. A rotation of the signing keys is not followed here: it
#     stays a gesture on the machine (install.sh --accept-new-signers, after comparing the fingerprints);
#   * its docker/CONSENSUS_EPOCH matches the checkout or the local node's confirmed governed migration. A
#     higher, unconfirmed epoch is skipped. Within an epoch its
#     docker/KIT_VERSION is higher;
#   * its VERSION file says what its gates say and names a committed source (40 hexadecimal digits);
#   * the plan is printed before anything moves, and the run is logged under the kit (kit-update.log);
#   * the tree the clone leaves is kept on the branch kit-before-update, and a marker (.kit-update.pending) is
#     written before the checkout and removed when the update is done or undone: a run that finds it finishes the
#     interrupted update (the installation replayed from the new tree) instead of reading a clone already on the new
#     tag as nothing to do;
#   * a failed replay within an epoch restores the previous tree and installation. After a confirmed migration,
#     the successor stays checked out so the next run can finish its installation.
# Verified before use: the code that carries out the update after the move is the tag's. This file only selects,
# verifies and moves; the installation that follows is the install.sh of the verified tag, which verifies that same
# tag again, reads the recorded signers file and the signed revocations (revoke-<n> tags), pins the image the release
# signs and starts the kit. That installer refuses revoked tags.
# The first installation is never this file: it stays downloaded, read, run (deploy/install.sh).
#
# With cron running, the installer schedules a daily run unless given --no-auto-update. To update by hand:
#   bash deploy/mainnet-miner/kit_update.sh --plan    # print the plan
#   bash deploy/mainnet-miner/kit_update.sh           # apply it
# --cron records its visit in kit-update.last and appends to the kit's log. Use the same --dir as the installer if you changed it.
#
# Usage: bash deploy/mainnet-miner/kit_update.sh [--dir <dir>] [--network mainnet|testnet] [--plan | --cron]
#   --dir      where the per-chain-id directories are (default $HOME/dendra-miner, as install.sh)
#   --network  the network of the kit (default mainnet): its chain id is read from deploy/networks/<network>.conf
# Exit codes: 0 completed, 1 update failed (see the log for recovery), 2 refused, 3 could not measure.
# Environment: GIT_* variables are dropped, so that git reads this clone and no other.
set -u
export LC_ALL=C
# Everything runs inside main, called on the last line: bash reads a script as it runs, and the checkout below
# replaces this very file with the tag's, so no line of it is read after the move.

RELEASE_TAG_RE='^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$'
# The alphabet of a recorded installation: install.sh writes DENDRA_INSTALL_ARGS on plain tokens. A line with any
# other character is refused rather than handed to a shell.
ARGS_RE='^[A-Za-z0-9 :/._~%?=+@,-]+$'
MODE=apply; DIR=""; NET=mainnet; LOG=""; PENDING=""; ENVF=""

# Only an evaluated candidate is named. Record the outcome while the update lock is held.
APP_RESULT=skipped; APP_CANDIDATE=""
# shellcheck disable=SC2329  # finish_update calls it, and finish_update runs from the EXIT trap
app_update_result(){
  local outcome="$APP_RESULT" f
  case "$1" in 0) ;; 1) outcome=failed ;; 2) outcome=refused ;; *) outcome=unmeasured ;; esac
  f="$(mktemp "$CHAINDIR/.kit-update.result.XXXXXX")" || return 1
  { printf 'at=%s\nresult=%s\ncandidate=%s\n' "$(ts)" "$outcome" "$APP_CANDIDATE" > "$f" &&
    mv -fT -- "$f" "$CHAINDIR/kit-update.result"; } || { rm -f -- "$f"; return 1; }
}
# shellcheck disable=SC2329  # runs from the EXIT trap, whose command is a quoted string
finish_update(){
  local rc="$1"
  [ -z "$SIGNERS" ] || rm -f -- "$SIGNERS"
  if [ "$MODE" != plan ]; then
    app_update_result "$rc" || echo "Could not record update result." >&2
  fi
  exit "$rc"
}
ts(){ date -u +%FT%TZ 2>/dev/null; }
say(){
  if [ "$MODE" = cron ]; then printf '%s %s\n' "$(ts)" "$*"
  else printf '%s\n' "$*"; [ -z "$LOG" ] || printf '%s %s\n' "$(ts)" "$*" >> "$LOG" 2>/dev/null; fi
}
refuse(){ say "[kit-update] refused: $*"; say "[kit-update] nothing moved."; exit 2; }
unmeasured(){ say "[kit-update] not measured: $*"; say "[kit-update] nothing moved."; exit 3; }
failed(){ say "[kit-update] FAILED: $*"; exit 1; }
gate(){
  local value="${1%%$'\n'*}"
  value="${value%$'\r'}"
  [[ $value =~ ^[1-9][0-9]{0,8}$ ]] || return 1
  printf '%s' "$value"
}
kitval(){ tr -d '\r' < "$ENVF" | sed -n "s/^$1=//p" | head -1; }

# Read the running kit with its own CLI, including versions that predate this updater.
wait_for_jury(){
  case ",$(kitval COMPOSE_PROFILES)," in *,judge,*) ;; *) return 0 ;; esac
  local node rc ticket lock="$CHAINDIR/dendra-miner.conf.jury-lock"
  [[ ! -L "$lock" && ( ! -e "$lock" || -f "$lock" ) ]] || unmeasured "invalid judge update lock file"
  if ! [[ /proc/self/fd/8 -ef "$lock" ]]; then
    unset JURY_UPDATE_TICKET
    exec 8<>"$lock" || unmeasured "cannot open the judge update lock"
  fi
  flock -x -w 15 8 || unmeasured "the judge is still processing a declaration"
  ticket="${JURY_UPDATE_TICKET:-}"
  if [ -z "$ticket" ] || [ "$ticket" != "$(cat "$lock")" ]; then
    if ! ticket="$(cat /proc/sys/kernel/random/uuid)" || [ "${#ticket}" != 36 ] ||
       ! printf '%s\n' "$ticket" > "$lock"; then
      unmeasured "cannot identify the judge withdrawal"
    fi
  fi
  node="$(sed -n 's/^node=//p' "$CHAINDIR/dendra-miner.conf" | head -1)"
  [ -n "$node" ] || node="$(sed -n 's/^node=//p' "$REPO/deploy/networks/$NET.conf" | head -1)"
  python3 - "$NET" "$CHAIN" "$node" "${1:-180}" "$ticket" <<'PY'
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
import io
import json
import re
import subprocess
import tarfile
import sys
import time

network, chain, node, seconds, ticket = sys.argv[1:]
deadline = time.monotonic() + int(seconds)

def docker(*args, missing=False, binary=False):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError()
    r = subprocess.run(["docker", *args], capture_output=True, text=not binary, timeout=min(remaining, 15))
    if r.returncode:
        if missing and "rpc error: code = NotFound desc = no jury anchored for this job" in r.stderr:
            return None
        raise ValueError("the container or node did not answer")
    return r.stdout if binary else r.stdout.strip()

def withdrawal_height(judge, container):
    if "update_hold" in judge:
        hold = judge["update_hold"]
        if hold["ticket"] != ticket:
            raise ValueError("the judge has not confirmed this update")
        return hold["height"]

    # Older judges acknowledge the operator's exit --drain in their status.
    # Check that the request still exists and predates the confirmed withdrawal.
    note = judge["judge_declaration"]
    if note["draining"] is not True or note["state"] != "not_declared" or note["sent"] != "false":
        raise ValueError("the older judge must finish its drain before updating")
    raw = docker("cp", container + ":/data/keys/drain", "-", binary=True)
    with tarfile.open(fileobj=io.BytesIO(raw)) as archive:
        entry = archive.getmember("drain")
        if (not entry.isfile() or entry.size != 64 or entry.mtime >= note["at"]
                or not re.fullmatch(b"[a-f0-9]{64}", archive.extractfile(entry).read())):
            raise ValueError("the current drain has no confirmed withdrawal")
    return note["height"]

def has_seat():
    container = docker("ps", "-q", "--filter", "label=com.docker.compose.project=dendra-miner-"+network,
                       "--filter", "label=com.docker.compose.service=miner",
                       "--filter", "label=com.docker.compose.oneoff=False")
    if not container:
        raise ValueError("the miner is stopped")
    if len(container.split()) != 1:
        raise ValueError("ambiguous miner container")
    def read(*args, missing=False):
        raw = docker("exec", container, *args, missing=missing)
        return None if raw is None else json.loads(raw)
    blocks = read("dendra-miner", "status", "--json")["blocks"]
    mid = blocks["identity"]["id"]
    withdrawn = withdrawal_height(blocks["judge"], container)
    if type(withdrawn) is not int or withdrawn <= 0:
        raise ValueError("unreadable withdrawal height")
    status = read("dendrad", "status", "--node", node)
    sync = status["sync_info"]
    if (not isinstance(mid, str) or not mid.startswith("dm1") or status["node_info"]["network"] != chain
            or sync.get("catching_up") is not False or int(sync["latest_block_height"]) < withdrawn):
        raise ValueError("the identity or chain tip could not be confirmed")
    stamp = sync["latest_block_time"].replace("Z", "+00:00")
    # Python before 3.11 accepts microseconds but not CometBFT's nanoseconds.
    stamp = re.sub(r"[.]([0-9]+)", lambda match: "." + match[1][:6].ljust(6, "0"), stamp)
    block_time = datetime.fromisoformat(stamp)
    if abs((datetime.now(timezone.utc) - block_time).total_seconds()) > 120:
        raise ValueError("the node is behind the chain tip")
    flags = ["--output", "json", "--node", node, "--height", str(sync["latest_block_height"])]
    declaration = read("dendrad", "query", "jobs", "miner-judge", *flags, "--", mid)
    if not isinstance(declaration, dict) or set(declaration) - {"declared", "declared_height", "last_verdict_height", "missed_draws"}:
        raise ValueError("unreadable judge declaration")
    if "declared" in declaration and type(declaration["declared"]) is not bool:
        raise ValueError("unreadable judge declaration flag")
    if declaration.get("declared", False) is not False:
        return True
    def holds_job(job):
        state = job["state"].split("+")
        if "disputed" not in state or "resolved" in state:
            return False
        for kind in ([], ["--redo"]):
            jury = read("dendrad", "query", "jobs", "audit-committee", *kind, *flags, "--", job["job_id"], missing=True)
            if jury is None:
                continue
            if not isinstance(jury, dict) or not jury or set(jury) - {"members", "anchored_height"}:
                raise ValueError("unreadable jury")
            members = jury["members"]
            if not isinstance(members, list) or not all(isinstance(m, str) for m in members):
                raise ValueError("unreadable jury members")
            if mid in members:
                return True
        return False

    page = []
    seen = set()
    workers = 8
    with ThreadPoolExecutor(max_workers=workers) as pool:
        while True:
            doc = read("dendrad", "query", "jobs", "list-job", "--page-limit", "500", *page, *flags)
            if not isinstance(doc, dict) or not doc or set(doc) - {"job", "pagination"}:
                raise ValueError("unreadable job page")
            rows = doc.get("job", [])
            if not isinstance(rows, list):
                raise ValueError("unreadable jobs")
            # Avoid starting every remaining query after finding an open seat.
            for start in range(0, len(rows), workers):
                if any(pool.map(holds_job, rows[start:start + workers])):
                    return True
            key = doc.get("pagination", {}).get("next_key")
            if key is None or key == "":
                return False
            if not isinstance(key, str) or key in seen:
                raise ValueError("unreadable job cursor")
            seen.add(key)
            page = ["--page-key", key]

result = 3
while time.monotonic() < deadline:
    try:
        if not has_seat():
            sys.exit(0)
        result = 2
    except (OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.TimeoutExpired, tarfile.TarError):
        result = 3
    time.sleep(min(5, max(0, deadline - time.monotonic())))
sys.exit(result)
PY
  rc=$?
  case "$rc" in
    0) export JURY_UPDATE_TICKET="$ticket"; return 0 ;;
    2) refuse "an audit or appeal seat is still open; the running judge will finish it before a later update" ;;
    *) unmeasured "the judge's withdrawal and seats could not be confirmed before the deadline (on an older kit, keep exit --drain active through the update)" ;;
  esac
}

# run_install -> the exit code of the recorded installation, from the tree the clone sits on now (output to the log).
run_install(){
  local rc
  # A cron run and an interrupted update recover the network settings from the installed kit.
  export DENDRA_P2P_PORT="${DENDRA_P2P_PORT:-$(kitval DENDRA_P2P_PORT)}"
  export DENDRA_LAN_PEERS="${DENDRA_LAN_PEERS:-$(kitval DENDRA_LAN_PEERS)}"
  export DENDRA_P2P_RELAY="${DENDRA_P2P_RELAY:-$(kitval DENDRA_P2P_RELAY)}"
  export DENDRA_WAN_PORT="${DENDRA_WAN_PORT:-$(kitval DENDRA_WAN_PORT)}"
  export DENDRA_WINDOWS_PORT_FORWARD="${DENDRA_WINDOWS_PORT_FORWARD:-$(kitval DENDRA_WINDOWS_PORT_FORWARD)}"
  export DENDRA_EXTERNAL_ADDRESS="${DENDRA_EXTERNAL_ADDRESS:-$(kitval DENDRA_EXTERNAL_ADDRESS)}"
  if [ "$MODE" = cron ]; then
    ( cd "$REPO" && DENDRA_KIT_UPDATE_CRON=1 bash deploy/mainnet-miner/install.sh "$@" --yes ); rc=$?
  else
    ( cd "$REPO" && bash deploy/mainnet-miner/install.sh "$@" --yes ) 2>&1 | tee -a "$LOG"; rc=${PIPESTATUS[0]}
  fi
  return "$rc"
}

rollback(){ # Record recovery and return failure after an unsuccessful installer replay.
  local rc out probe expected
  if [ "${CROSS_EPOCH:-0}" = 1 ]; then
    failed "$1. The node has already migrated. Keeping the signed successor checkout and the pending installer replay."
  fi
  say "[kit-update] $1: going back to kit-before-update ($HEAD_NOW)."
  write_pending rollback || failed "the rollback could not be recorded in $PENDING."
  # The restored tag may predate the probe. Keep the current copy across checkout.
  probe="$(cat -- "$KITDIR/miner-ready.sh" 2>/dev/null)" || probe=""
  if ! out="$(
    if [ -n "$BRANCH_NOW" ]; then git -C "$REPO" checkout -q --no-overwrite-ignore -B "$BRANCH_NOW" "$HEAD_NOW"
    else git -C "$REPO" checkout -q --no-overwrite-ignore --detach "$HEAD_NOW"; fi 2>&1
  )"; then
    failed "the previous tree could not be checked out. The pending marker stays in place. Git said: $out"
  fi
  [ "$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)" = "$HEAD_NOW" ] ||
    failed "the previous checkout does not match $HEAD_NOW. The pending marker stays in place."
  say "[kit-update] the previous tree is back. Replaying the recorded installation from it."
  run_install "${ORIGINAL_WORDS[@]}"; rc=$?
  if [ "$rc" = 0 ]; then
    expected="$(awk '/^DENDRA_MINER_GO_IMAGE=/{sub(/^[^=]*=/,""); sub(/\r$/,""); print; n++} END{if(n!=1)exit 1}' "$ENVF")" &&
      [ -n "$probe" ] &&
      timeout -k 2 120 bash -s -- "$KITDIR" "$NET" "$expected" <<< "$probe" ||
      failed "the restored miner did not report a fresh heartbeat for its image. The pending marker stays in place. Read $LOG."
    rm -f -- "$PENDING" || failed "the completed rollback marker could not be removed."
  else
    failed "the rollback installation exited $rc. The pending marker stays in place. Read $LOG."
  fi
  say "[kit-update] the rollback installation exited $rc. The update to $CAND failed and was undone. Read $LOG, then update by hand when the cause is known."
  exit 1
}

# replay <candidate> -- the clone sits on the candidate: the recorded installation is replayed from its tree.
replay(){
  local rc
  run_install "${IWORDS[@]}"; rc=$?
  say "[kit-update] the recorded installation exited $rc."
  case "$rc" in
    0) rm -f -- "$PENDING" || failed "the completed update marker could not be removed."; APP_RESULT=updated; say "[kit-update] updated to $CAND. Done."; exit 0 ;;
    75) say "[kit-update] the judge deferred installation. The marker stays for the next run."; exit 3 ;;
    2) rollback "the installation refused on the new tree (exit 2)" ;;
    *) rollback "the installation failed on the new tree (exit $rc)" ;;
  esac
}

verify_candidate(){
  local a e epoch tmp tag_object cand_hdr sig_fmt why d='-----'
  tag_object="$(git -C "$REPO" rev-parse -q --verify "refs/tags/$CAND" 2>/dev/null)" || refuse "the tag object of $CAND cannot be read."
  [ "$(git -C "$REPO" cat-file -t "$tag_object" 2>/dev/null)" = tag ] || refuse "$CAND is not an annotated tag: it carries no signature to verify."
  # The tag object must name itself and a commit: a signature covers the header, not the name a forge publishes it
  # under, so the signed object of an older release republished under a newer name would otherwise pass.
  cand_hdr="$(git -C "$REPO" cat-file tag "$tag_object" 2>/dev/null | tr -d '\r' | awk 'NF == 0 { exit } $1 == "tag" || $1 == "type" { print $1 "=" $2 }')"
  { printf '%s\n' "$cand_hdr" | grep -qxF -- "tag=$CAND" && printf '%s\n' "$cand_hdr" | grep -qxF -- "type=commit"; } \
    || refuse "the tag object published as $CAND does not name itself as a release tag of a commit (its header: $(printf '%s' "$cand_hdr" | tr '\n' ' ')): the signed object of another release under a newer name is not followed."
  CAND_COMMIT="$(git -C "$REPO" rev-parse -q --verify "$tag_object^{commit}" 2>/dev/null)"
  [ -n "$CAND_COMMIT" ] || refuse "the commit of $CAND cannot be read."
  if [ "$RESUMING" = 1 ]; then
    [ "$CAND_COMMIT" = "$resume_commit" ] || refuse "$CAND no longer names the recorded candidate commit."
  elif [ "$CAND_COMMIT" = "$HEAD_NOW" ]; then
    say "[kit-update] this clone already carries the tree of $CAND: nothing to do."
    exit 0
  fi
  epoch="$(gate "$(git -C "$REPO" show "$CAND_COMMIT:docker/CONSENSUS_EPOCH" 2>/dev/null)")"
  [ "$epoch" = "$EPOCH_NOW" ] || refuse "$CAND does not carry the previous kit's consensus epoch ($EPOCH_NOW)."
  KIT_CAND="$(gate "$(git -C "$REPO" show "$CAND_COMMIT:docker/KIT_VERSION" 2>/dev/null)")"
  [ -n "$KIT_CAND" ] || refuse "the docker/KIT_VERSION of $CAND cannot be read from its tree."
  if [ "$KIT_CAND" -lt "$KIT_NOW" ] || { [ "$KIT_CAND" = "$KIT_NOW" ] && [ "$CROSS_EPOCH" = 0 ]; }; then
    [ "$RESUMING" = 0 ] || refuse "$CAND does not carry a newer kit than the previous checkout (kit $KIT_NOW)."
    say "[kit-update] the newest release $CAND carries no newer kit than this clone (kit $KIT_NOW): nothing newer to move to."; exit 0
  fi
  # The candidate's VERSION: its own account of its gates and of the commit it was generated from.
  tmp="$(git -C "$REPO" show "$CAND_COMMIT:VERSION" 2>/dev/null | tr -d '\r')"
  [ -n "$tmp" ] || refuse "$CAND carries no VERSION file: not a tree the generator published."
  a="$(printf '%s\n' "$tmp" | sed -n 's/^kit_version=//p' | head -1 | tr -dc 0-9)"
  e="$(printf '%s\n' "$tmp" | sed -n 's/^consensus_epoch=//p' | head -1 | tr -dc 0-9)"
  V_SRC="$(printf '%s\n' "$tmp" | sed -n 's/^source_commit=//p' | head -1)"
  [ "$a" = "$KIT_CAND" ] && [ "$e" = "$EPOCH_NOW" ] || refuse "the VERSION of $CAND (kit_version=${a:-?} consensus_epoch=${e:-?}) disagrees with its gates (kit_version=$KIT_CAND consensus_epoch=$EPOCH_NOW): not a tree the generator certified."
  if [ "${#V_SRC}" != 40 ] || [ -n "$(printf '%s' "$V_SRC" | tr -d '0-9a-f')" ]; then
    refuse "the VERSION of $CAND names no committed source (source_commit=${V_SRC:-absent}; the generator writes the 40 hexadecimal digits of a commit): refused even under a good signature."
  fi
  # The signature, with this clone's file and nothing else: the block must be an SSH one, and git verifies with
  # gpg.program pointed at /bin/false, so a tag signed with gpg (checked by git against this host's keyring, where
  # docker/RELEASE_SIGNERS counts for nothing) fails.
  sig_fmt="$(git -C "$REPO" cat-file tag "$tag_object" 2>/dev/null | grep "^${d}BEGIN " | tail -1)"
  [ "$sig_fmt" = "${d}BEGIN SSH SIGNATURE${d}" ] || refuse "the tag $CAND carries ${sig_fmt:-no signature block}: the project signs its releases with an SSH key named in docker/RELEASE_SIGNERS, and nothing else is verified."
  why="$(git -C "$REPO" -c gpg.program=/bin/false -c gpg.ssh.allowedSignersFile="$SIGNERS" verify-tag "$tag_object" 2>&1)" \
    || refuse "the tag $CAND does not verify with this clone's docker/RELEASE_SIGNERS. git said: $(printf '%s' "$why" | head -3 | tr '\n' ' ')"
  VKEY="$(printf '%s' "$why" | grep -o 'SHA256:[A-Za-z0-9+/=]*' | head -1)"
  git -C "$REPO" cat-file -e "$CAND_COMMIT:docker/RELEASE_SIGNERS" 2>/dev/null || refuse "$CAND carries no docker/RELEASE_SIGNERS."
  tmp="$(set -o pipefail; git -C "$REPO" show "$CAND_COMMIT:docker/RELEASE_SIGNERS" 2>/dev/null | sha256sum | cut -d' ' -f1)" || refuse "the signers of $CAND could not be read."
  [ "$tmp" = "$SIG_SHA" ] || refuse "the docker/RELEASE_SIGNERS of $CAND (sha256 $tmp) is not the file this kit recorded ($SIG_SHA): a change of signing keys is not followed by itself. Compare the fingerprints with the ones the project announced, then: git checkout --detach refs/tags/$CAND and bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --accept-new-signers --yes, by hand."
  git -C "$REPO" cat-file -e "$CAND_COMMIT:deploy/mainnet-miner/install.sh" 2>/dev/null || refuse "$CAND carries no deploy/mainnet-miner/install.sh: the installation could not be replayed from its tree."

  # Both candidate and rollback probes run on the host. Check the cron PATH before
  # recording a transaction or replaying one that was interrupted.
  if [ "$MODE" != plan ]; then
    command -v timeout >/dev/null || unmeasured "install timeout to check the miner after an update."
    python3 -IB -c 'from time import time_ns; import calendar, datetime, json, re' 2>/dev/null ||
      unmeasured "install python3 (3.7 or later) on the updater PATH to check the miner after an update."
  fi
}

pending_value(){ sed -n "s/^$1=//p" <<< "$pending" | head -1; }

write_pending(){
  local tmp
  tmp="$(mktemp "$CHAINDIR/.kit-update.XXXXXX")" || return 1
  if ! printf 'candidate=%s\ncandidate_commit=%s\nfrom=%s\nbranch=%s\noriginal_args=%s\nphase=%s\nwritten=%s\n' \
    "$CAND" "$CAND_COMMIT" "$HEAD_NOW" "$BRANCH_NOW" "$RERUN" "$1" "$(ts)" > "$tmp" ||
    ! mv -fT -- "$tmp" "$PENDING"; then
    rm -f -- "$tmp"
    return 1
  fi
}

# Retry each installed card's own queue, including on days with no new release.
retry_model_cleanup(){
  local cards slot dir suffix
  local -a uuids=("")
  cards="$(kitval DENDRA_SLOT_CARDS)"
  if [ -n "$cards" ]; then
    [[ $cards =~ ^GPU-[a-f0-9-]+(,GPU-[a-f0-9-]+)*$ ]] || return 1
    IFS=, read -ra uuids <<< "$cards"
    [ "${#uuids[@]}" -le 64 ] || return 1
  fi
  for slot in "${!uuids[@]}"; do
    dir="$CHAINDIR"; suffix=""
    if [ "$slot" != 0 ]; then
      dir="$CHAINDIR/gpu/$slot"; suffix="-g$slot"
      [ ! -L "$CHAINDIR/gpu" ] && [ ! -L "$dir" ] || continue
    fi
    [ -s "$dir/.model-retirement" ] || continue
    if [ -n "$cards" ]; then
      [ "$(sed -n 's/^DENDRA_GPU_UUID=//p' "$dir/.env")" = "${uuids[slot]}" ] || continue
    fi
    # shellcheck disable=SC2094  # fd 7 only holds the flock on the directory; model-cleanup.sh gets its path, not the descriptor
    ( flock -n 7 && timeout 60 bash "$KITDIR/model-cleanup.sh" "$KITDIR" "$dir" "$NET$suffix" ) 7<"$dir" || true
  done
}

main(){
  local t n e tags installed auto_update tmp from bb pending phase resume_commit RESUMING=0
  if [ "${1:-}" = --installed-jury ]; then
    [ "$#" = 4 ] || refuse "the installer did not identify its judge"
    NET="$2"; CHAIN="$3"; CHAINDIR="$4"; ENVF="$CHAINDIR/.env"
    [[ /proc/self/fd/8 -ef "$CHAINDIR/dendra-miner.conf.jury-lock" ]] ||
      refuse "the installer must keep the judge lock through restart"
    KITDIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)" || exit 3
    REPO="${KITDIR%/deploy/mainnet-miner}"
    wait_for_jury
    return 0
  fi
  unset JURY_UPDATE_TICKET
  while [ $# -gt 0 ]; do case "$1" in
    --plan) MODE=plan; shift ;;
    --cron) MODE=cron; shift ;;
    --dir) [ $# -ge 2 ] && [ -n "$2" ] || { printf '[kit-update] --dir needs a directory\n' >&2; exit 2; }; DIR="$2"; shift 2 ;;
    --network) [ $# -ge 2 ] && [ -n "$2" ] || { printf '[kit-update] --network needs a name\n' >&2; exit 2; }; NET="$2"; shift 2 ;;
    -h|--help) awk 'NR>1{ if ($0 !~ /^#/) exit; print }' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) printf '[kit-update] unknown argument: %s (see --help)\n' "$(printf '%s' "$1" | cut -c1-40)" >&2; exit 2 ;;
  esac; done
  case "$NET" in mainnet|testnet) : ;; *) printf '[kit-update] --network %s is not mainnet or testnet\n' "$(printf '%s' "$NET" | tr -cd 'A-Za-z0-9' | cut -c1-20)" >&2; exit 2 ;; esac
  for t in $(compgen -e); do case "$t" in GIT_*) unset "$t" ;; esac; done
  export GIT_NO_REPLACE_OBJECTS=1

  KITDIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd -P)"
  REPO="${KITDIR%/deploy/mainnet-miner}"
  [ "$REPO" != "$KITDIR" ] || refuse "this script must run from deploy/mainnet-miner/ of the clone ($KITDIR)"
  [ -n "$DIR" ] || { [ -n "${HOME:-}" ] || refuse "HOME is not set: pass --dir"; DIR="$HOME/dendra-miner"; }
  case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac
  DIR="$(realpath -m -- "$DIR")" || refuse "the installation directory could not be resolved"
  [[ $DIR =~ ^/[A-Za-z0-9._/-]+$ ]] || refuse "the directory $DIR has characters the kit cannot carry (letters, digits and ._/-)"

  # The kit of this clone: <dir>/<chain id>/.env, the chain id read from the declaration of the clone's tree.
  CHAIN="$(tr -d '\r' < "$REPO/deploy/networks/$NET.conf" 2>/dev/null | sed -n 's/^chain_id=//p' | head -1 | tr -d '[:space:]')"
  [[ $CHAIN =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || refuse "deploy/networks/$NET.conf of this clone declares no chain id: no kit can be named"
  CHAINDIR="$DIR/$CHAIN"; ENVF="$CHAINDIR/.env"; LOG="$CHAINDIR/kit-update.log"; PENDING="$CHAINDIR/.kit-update.pending"
  [ -r "$ENVF" ] || { LOG=""; refuse "no kit here: $ENVF is not readable (a kit installed with another --dir? pass the same --dir)"; }
  if [ "$MODE" = cron ]; then
    # The mtime records the visit even when the log, the update lock or origin is unavailable.
    tmp="$(mktemp "$CHAINDIR/.kit-update.last.XXXXXX")" || failed "could not create the visit record." >&2
    if ! ts > "$tmp" || ! mv -fT -- "$tmp" "$CHAINDIR/kit-update.last"; then
      rm -f -- "$tmp"
      failed "could not record the scheduled visit." >&2
    fi
    exec >> "$LOG" 2>&1 || exit 1
  fi
  for t in git ssh-keygen sha256sum flock; do command -v "$t" >/dev/null 2>&1 || unmeasured "$t is not installed: without it no tag can be read or verified."; done
  exec 9>> "$CHAINDIR/.kit-update.lock" || refuse "the lock $CHAINDIR/.kit-update.lock cannot be made"
  flock -n 9 || refuse "another run holds the update lock $CHAINDIR/.kit-update.lock"

  SIGNERS=""
  trap 'finish_update "$?"' EXIT
  if [ "$MODE" != plan ]; then
    if [ "$NET" = mainnet ] && [ -x "$CHAINDIR/app/dendra-miner" ] && [ -s "$CHAINDIR/app-public/url" ] &&
       [ -f "$CHAINDIR/app/install_app.sh" ]; then
      bash "$CHAINDIR/app/install_app.sh" "$CHAINDIR" || failed "could not renew the miner app launcher."
    fi
  fi
  auto_update="$(kitval DENDRA_AUTO_UPDATE)"
  if [ "$MODE" = cron ] && [ "$auto_update" = 0 ]; then
    say "[kit-update] automatic updates are off."
    exit 0
  fi

  # --network locates the directory. Only its installed record authorizes a project.
  local installed_net
  installed_net="$(awk '/^DENDRA_NETWORK=/{sub(/^DENDRA_NETWORK=/,""); sub(/\r$/,""); print; n++} END{if(n!=1)exit 1}' "$ENVF")" &&
    [ "$installed_net" = "$NET" ] || refuse "$ENVF must name the requested network once in DENDRA_NETWORK."

  # This clone.
  git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1 || refuse "$REPO is not a git clone: the kit cannot be moved to a tag."
  tmp="$(git -C "$REPO" status --porcelain --untracked-files=no 2>/dev/null)" || refuse "the state of the clone could not be read."
  [ -z "$tmp" ] || refuse "the clone carries local changes to tracked files; an update would carry or lose them:$(printf '\n%s' "$tmp" | head -5)"
  HEAD_NOW="$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)"
  [ -n "$HEAD_NOW" ] || refuse "the clone has no readable HEAD."
  BRANCH_NOW="$(git -C "$REPO" symbolic-ref -q --short HEAD 2>/dev/null || true)"
  TAG_NOW="$(git -C "$REPO" describe --exact-match --tags HEAD 2>/dev/null | head -1 | tr -d '\r')"
  [[ $TAG_NOW =~ $RELEASE_TAG_RE ]] || TAG_NOW=""
  KIT_NOW="$(gate "$(cat "$REPO/docker/KIT_VERSION" 2>/dev/null)")"
  EPOCH_NOW="$(gate "$(cat "$REPO/docker/CONSENSUS_EPOCH" 2>/dev/null)")"
  [ -n "$KIT_NOW" ] && [ -n "$EPOCH_NOW" ] || refuse "the gates of this clone (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) cannot be read."
  SIGNERS="$(mktemp "$CHAINDIR/.release-signers.XXXXXX")" || unmeasured "cannot save the installed release signers."
  cat "$REPO/docker/RELEASE_SIGNERS" > "$SIGNERS" || refuse "docker/RELEASE_SIGNERS is absent from this clone."

  [ -r "$SIGNERS" ] || refuse "docker/RELEASE_SIGNERS is absent from this clone: a release tag cannot be verified, and a signature is required before anything moves."
  SIG_SHA="$(sha256sum "$SIGNERS" | cut -d' ' -f1)"
  SIG_REC="$(kitval DENDRA_RELEASE_SIGNERS_SHA256)"
  [ -n "$SIG_REC" ] || refuse "this kit recorded no signers file (DENDRA_RELEASE_SIGNERS_SHA256 is absent from $ENVF): there is no trust root to verify a tag with. Run install.sh by hand; it records the file."
  [ "$SIG_REC" = "$SIG_SHA" ] || refuse "docker/RELEASE_SIGNERS of this clone (sha256 $SIG_SHA) is not the file this kit recorded ($SIG_REC): the trust root changed under the kit. install.sh --accept-new-signers records a new one on purpose; nothing is verified with a file the kit did not record."

  # A marker names the transaction. Only the tag and the saved rollback tree can authorize replay.
  if [ -e "$PENDING" ] || [ -L "$PENDING" ]; then
    pending="$(cat -- "$PENDING")" || refuse "the pending update marker could not be read."
    CAND="$(pending_value candidate)"; resume_commit="$(pending_value candidate_commit)"
    from="$(pending_value from)"; bb="$(pending_value branch)"; phase="$(pending_value phase)"
    [[ $CAND =~ $RELEASE_TAG_RE && $resume_commit =~ ^[0-9a-f]{40,64}$ && $from =~ ^[0-9a-f]{40,64}$ ]] ||
      refuse "the pending update marker has invalid candidate or checkout fields."
    case "$phase" in ''|install|rollback) ;; *) refuse "the pending update marker has an invalid phase." ;; esac
    say "[kit-update] an update to $CAND was interrupted (marker $PENDING)."
    if [ "$HEAD_NOW" = "$from" ] && [ "$phase" != rollback ]; then
      [ "$MODE" = plan ] || rm -f -- "$PENDING" || failed "the pending update marker could not be removed."
    elif [ "$HEAD_NOW" = "$resume_commit" ] || { [ "$HEAD_NOW" = "$from" ] && [ "$phase" = rollback ]; }; then
      [ "$(git -C "$REPO" rev-parse --verify refs/heads/kit-before-update 2>/dev/null)" = "$from" ] ||
        refuse "the pending update does not match the saved rollback tree."
      [ -z "$bb" ] || git -C "$REPO" check-ref-format "refs/heads/$bb" || refuse "the pending update has an invalid previous branch."
      KIT_NOW="$(gate "$(git -C "$REPO" show "$from:docker/KIT_VERSION" 2>/dev/null)")"
      EPOCH_NOW="$(gate "$(git -C "$REPO" show "$from:docker/CONSENSUS_EPOCH" 2>/dev/null)")"
      [ -n "$KIT_NOW" ] && [ -n "$EPOCH_NOW" ] || refuse "the gates of the saved rollback tree could not be read."
      tmp="$(set -o pipefail; git -C "$REPO" show "$from:docker/RELEASE_SIGNERS" | sha256sum | cut -d' ' -f1)" ||
        refuse "the signers of the saved rollback tree could not be read."
      [ "$tmp" = "$SIG_SHA" ] || refuse "the saved rollback tree does not carry the recorded signers."
      BRANCH_NOW="$bb"; RESUMING=1
      RERUN="$(pending_value original_args)"
      [ -n "$RERUN" ] || refuse "the pending update has no original installation options. Recover the previous installation by hand."
    else
      refuse "the current checkout does not match either tree of the pending update."
    fi
  fi
  CROSS_EPOCH=0
  if [ -e "$CHAINDIR/node-upgrade.json" ] || [ -e "$CHAINDIR/node-pin.json" ] || [ -n "$(kitval DENDRA_NODE_GO_IMAGE)" ]; then
    local confirmed applied node_pin extra
    confirmed="$(bash "$KITDIR/control.sh" --dir "$DIR" replay-pin)" || refuse "the governed node state could not be confirmed."
    if [ "$confirmed" != staged ]; then
      read -r applied node_pin extra <<< "$confirmed"
      [[ $applied =~ ^[1-9][0-9]{0,8}$ && $node_pin =~ ^ghcr[.]io/dendranetwork/dendra-miner-go@sha256:[0-9a-f]{64}$ && -z $extra ]] ||
        refuse "unreadable governed node receipt."
      [ "$applied" = "$EPOCH_NOW" ] || [ "$applied" = "$((EPOCH_NOW+1))" ] || refuse "the applied epoch disagrees with the checkout."
      [ "$applied" = "$EPOCH_NOW" ] || CROSS_EPOCH=1
      EPOCH_NOW="$applied"
    fi
  fi
  # The recorded installation, read under the lock.
  if [ "$RESUMING" = 0 ]; then RERUN="$(kitval DENDRA_INSTALL_ARGS)"; fi
  [ -n "$RERUN" ] || refuse "no recorded installation in $ENVF (DENDRA_INSTALL_ARGS): this kit was installed by an install.sh older than this file. Run deploy/mainnet-miner/install.sh once by hand, with your options; it records them."
  [[ $RERUN =~ $ARGS_RE ]] || refuse "the recorded installation holds a character this file does not hand to a shell (allowed: letters, digits, space and : / . _ ~ % ? = + @ , -). Run install.sh by hand."
  read -r -a RWORDS <<< "$RERUN"
  IWORDS=(); ORIGINAL_WORDS=()
  for ((n = 0; n < ${#RWORDS[@]}; n++)); do
    case "${RWORDS[$n]}" in
      --accept-new-signers) refuse "the recorded installation carries --accept-new-signers, a gesture of one run that is never replayed: replayed it would accept any docker/RELEASE_SIGNERS without an operator reading the fingerprints. Run install.sh by hand without it; it records the installation again." ;;
      --image) refuse "the recorded installation carries --image, which a mainnet kit refuses: run install.sh by hand." ;;
      --yes) continue ;;
      --model)
        [ -n "${RWORDS[n + 1]:-}" ] && [[ ${RWORDS[n + 1]} != --* ]] || refuse "the recorded --model has no value"
        if [ "$NET" = mainnet ]; then
          ORIGINAL_WORDS+=("--model" "${RWORDS[n + 1]}")
          n=$((n + 1))
          continue
        fi ;;
      --no-auto-update)
        [ "$MODE" != cron ] || { say "[kit-update] automatic updates are off."; exit 0; } ;;
      --wallet) [ "${RWORDS[$((n + 1))]:-}" != new ] || refuse "the recorded installation carries --wallet new: replayed, it would make another wallet. Run install.sh by hand with the wallet's address." ;;
      --network) [ "${RWORDS[$((n + 1))]:-}" = "$NET" ] || refuse "the recorded installation names network ${RWORDS[$((n + 1))]:-none}, not $NET (--network)" ;;
    esac
    IWORDS+=("${RWORDS[$n]}"); ORIGINAL_WORDS+=("${RWORDS[$n]}")
  done

  # Uninstall can keep the settings for a later reinstall. A managed cron entry must not revive it.
  if [ "$MODE" = cron ]; then
    installed="$(docker ps -aq --filter "label=com.docker.compose.project=dendra-miner-$installed_net" \
      --filter "label=com.docker.compose.project.working_dir=$KITDIR" \
      --filter "label=com.docker.compose.service=miner")" || unmeasured "Docker could not confirm the installed project."
    [ -n "$installed" ] || { say "[kit-update] no installed miner container belongs to this clone; skipping the update."; exit 0; }
  fi

  if [ "$RESUMING" = 1 ]; then
    verify_candidate
    APP_CANDIDATE="$CAND"; APP_RESULT=checked
    [ "$MODE" != plan ] || { say "[kit-update] --plan: verified the interrupted update to $CAND. Nothing moved."; exit 0; }
    if [ "$phase" = rollback ]; then
      HEAD_NOW="$from"
      wait_for_jury
      rollback "resuming the interrupted rollback"
    fi
    if [ "$HEAD_NOW" = "$CAND_COMMIT" ]; then
      HEAD_NOW="$from"
      say "[kit-update] the clone sits on verified release $CAND. Replaying the recorded installation."
      wait_for_jury
      replay
    fi
    refuse "the current checkout does not match the verified release."
  fi
  [ "$MODE" = plan ] || retry_model_cleanup
  say "[kit-update] this clone: ${TAG_NOW:-not at a release tag}${BRANCH_NOW:+ (branch $BRANCH_NOW)} $HEAD_NOW"

  # The candidate: the newest release tag origin publishes at this clone's epoch.
  tmp="$(git -C "$REPO" ls-remote --tags origin 2>/dev/null)" || unmeasured "origin did not answer git ls-remote: whether a newer release exists is unknown."
  tags="$(printf '%s\n' "$tmp" | awk 'NF >= 2 { print $2 }' | sed -n 's#^refs/tags/##p' | grep -v '[{][}]$' | grep -E "$RELEASE_TAG_RE" | sort -rV | head -20)"
  [ -n "$tags" ] || { say "[kit-update] origin publishes no release tag of the form vMAJOR.MINOR.PATCH: nothing to update to."; exit 0; }
  CAND=""; HIGHER=""
  for t in $tags; do
    if [ "$t" = "$TAG_NOW" ]; then break; fi
    # The tag alone, fetched by its full name: git refuses to move a tag this clone already holds under that name, so a
    # tag that changed upstream is a refusal here, never a silent update.
    if ! tmp="$(git -C "$REPO" fetch --no-tags origin "refs/tags/$t:refs/tags/$t" 2>&1)"; then
      refuse "the tag $t could not be fetched, or it differs from the $t this clone already holds (a tag that moved upstream is not followed). git said: $(printf '%s' "$tmp" | grep -v '^From ' | head -3 | tr '\n' ' ')"
    fi
    e="$(gate "$(git -C "$REPO" show "refs/tags/$t:docker/CONSENSUS_EPOCH" 2>/dev/null)")"
    [ -n "$e" ] || refuse "the docker/CONSENSUS_EPOCH of $t cannot be read from its tree."
    if [ "$e" -gt "$EPOCH_NOW" ] 2>/dev/null; then HIGHER="${HIGHER:+$HIGHER }$t"; continue; fi
    [ "$e" = "$EPOCH_NOW" ] || break   # older network rules: never taken
    CAND="$t"; break
  done
  if [ -z "$CAND" ]; then
    [ -z "$HIGHER" ] || refuse "$HIGHER changes the network rules this clone runs: the governed upgrade has not been confirmed on this local node."
    APP_RESULT=current; [ "$TAG_NOW" != "$(kitval DENDRA_APP_RELEASE)" ] || APP_CANDIDATE="$TAG_NOW"
    say "[kit-update] this clone sits on ${TAG_NOW:-its tree}, the newest release of its network rules origin publishes: nothing to do."; exit 0
  fi
  [ -z "$HIGHER" ] || say "[kit-update] note: skipped, they change the network rules (a governed upgrade the local node has not confirmed): $HIGHER"
  verify_candidate
  APP_CANDIDATE="$CAND"; APP_RESULT=checked

  say "[kit-update] plan:"
  say "  from   ${TAG_NOW:-$HEAD_NOW}${BRANCH_NOW:+ (branch $BRANCH_NOW)}"
  say "  to     $CAND ($CAND_COMMIT), kit $KIT_CAND (this clone: kit $KIT_NOW), source ${V_SRC:0:12}"
  say "  tag    SSH signature verified with $SIGNERS (key ${VKEY:-?}); the candidate ships the same file ($SIG_SHA)"
  say "  1. git branch -f kit-before-update $HEAD_NOW   (the tree the clone leaves stays there until the next update)"
  say "  2. git checkout --no-overwrite-ignore --detach $CAND_COMMIT         (never a branch; the marker $PENDING is written first, removed when done or undone)"
  say "  3. bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --yes   (from the new tree; on mainnet it reads the cards again)"
  if [ "$CROSS_EPOCH" = 1 ]; then
    say "  4. if installation fails, keep the successor checkout and retry its installation on the next run"
  else
    say "  4. if installation fails, return to kit-before-update and replay its installation"
  fi
  say "  log    $LOG"
  [ "$MODE" != plan ] || { say "[kit-update] --plan: nothing moved."; exit 0; }

  wait_for_jury
  git -C "$REPO" branch -f kit-before-update "$HEAD_NOW" >/dev/null 2>&1 || refuse "the tree the clone leaves could not be kept on kit-before-update."
  write_pending install ||
    refuse "the marker $PENDING could not be written: an interrupted update could not be finished by the next run."
  if ! tmp="$(git -C "$REPO" checkout -q --no-overwrite-ignore --detach "$CAND_COMMIT" 2>&1)"; then
    rm -f "$PENDING"
    refuse "the tree of $CAND would overwrite files git does not track, or cannot be checked out. git said: $(printf '%s' "$tmp" | head -4 | tr '\n' ' ')"
  fi
  [ "$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)" = "$CAND_COMMIT" ] || failed "the clone is not on $CAND_COMMIT after the checkout (the marker $PENDING stays: the next run brings the clone back)."
  say "[kit-update] the clone sits on $CAND. Replaying the recorded installation."
  replay
}
# main ends in an exit; this one holds if it ever returns, so that nothing past it is read (SC2317 on purpose). The
# group is read whole before it runs.
# shellcheck disable=SC2317
{ main "$@"; exit $?; }
