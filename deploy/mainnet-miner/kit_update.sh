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
#   * its docker/CONSENSUS_EPOCH is this clone's (another epoch is a new node binary and a governed upgrade, never an
#     automatic act: a release of a higher epoch is skipped and said, a lower one is never taken) and its
#     docker/KIT_VERSION is higher;
#   * its VERSION file says what its gates say and names a committed source (40 hexadecimal digits);
#   * the plan is printed before anything moves, and the run is logged under the kit (kit-update.log);
#   * the tree the clone leaves is kept on the branch kit-before-update, and a marker (.kit-update.pending) is
#     written before the checkout and removed when the update is done or undone: a run that finds it finishes the
#     interrupted update (the installation replayed from the new tree) instead of reading a clone already on the new
#     tag as nothing to do;
#   * when the replayed installation does not end well, the clone goes back to kit-before-update and the installation
#     is replayed from there.
# Verified before use: the code that carries out the update after the move is the tag's. This file only selects,
# verifies and moves; the installation that follows is the install.sh of the verified tag, which verifies that same
# tag again, reads the recorded signers file and the signed revocations (revoke-<n> tags), pins the image the release
# signs and starts the kit. A tag that was revoked is refused there, and rolled back here.
# The first installation is never this file: it stays downloaded, read, run (deploy/install.sh).
#
# How it is meant to be run. The kit writes no crontab (the uninstall contract of deploy/uninstall.sh: nothing of it
# outside the kit's directory and its compose project), so this file runs when someone starts it. By hand:
#   bash deploy/mainnet-miner/kit_update.sh --plan    # the plan only: nothing moves
#   bash deploy/mainnet-miner/kit_update.sh           # plan, then apply
# or from a scheduler the operator sets up and removes, for example a daily line of the user's crontab (`crontab -e`;
# the user that owns the clone and may run docker):
#   17 4 * * * bash /home/<user>/dendra-network-mainnet/deploy/mainnet-miner/kit_update.sh --cron
# --cron prints nothing and appends everything to the log. A kit installed with --dir <dir> is named to this file
# with the same --dir.
#
# Usage: bash deploy/mainnet-miner/kit_update.sh [--dir <dir>] [--network mainnet|testnet] [--plan | --cron]
#   --dir      where the per-chain-id directories are (default $HOME/dendra-miner, as install.sh)
#   --network  the network of the kit (default mainnet): its chain id is read from deploy/networks/<network>.conf
# Exit codes (three answers, never two): 0 nothing to do, or updated; 1 the update failed (rolled back, and the log
# says whether the rollback worked); 2 refused by a bound, nothing moved; 3 not measured (origin unreachable, a tool
# missing): nothing moved either.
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

ts(){ date -u +%FT%TZ 2>/dev/null; }
say(){
  if [ "$MODE" = cron ]; then printf '%s %s\n' "$(ts)" "$*"
  else printf '%s\n' "$*"; [ -z "$LOG" ] || printf '%s %s\n' "$(ts)" "$*" >> "$LOG" 2>/dev/null; fi
}
refuse(){ say "[kit-update] refused: $*"; say "[kit-update] nothing moved."; exit 2; }
unmeasured(){ say "[kit-update] not measured: $*"; say "[kit-update] nothing moved."; exit 3; }
failed(){ say "[kit-update] FAILED: $*"; exit 1; }
gate(){ printf '%s' "$1" | head -1 | tr -dc 0-9; }
kitval(){ tr -d '\r' < "$ENVF" | sed -n "s/^$1=//p" | head -1; }

# run_install -> the exit code of the recorded installation, from the tree the clone sits on now (output to the log).
run_install(){
  local rc
  if [ "$MODE" = cron ]; then ( cd "$REPO" && bash deploy/mainnet-miner/install.sh "${IWORDS[@]}" --yes ); rc=$?
  else ( cd "$REPO" && bash deploy/mainnet-miner/install.sh "${IWORDS[@]}" --yes ) 2>&1 | tee -a "$LOG"; rc=${PIPESTATUS[0]}; fi
  return "$rc"
}

rollback(){ # rollback <why> -> exit 1 always: the previous tree is restored and its installation replayed
  local rc
  say "[kit-update] $1: going back to kit-before-update ($HEAD_NOW)."
  if [ -n "$BRANCH_NOW" ]; then git -C "$REPO" checkout -q -B "$BRANCH_NOW" kit-before-update 2>&1 | head -3
  else git -C "$REPO" checkout -q --detach kit-before-update 2>&1 | head -3; fi
  if [ "$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)" != "$HEAD_NOW" ]; then
    failed "the rollback did not put the clone back on $HEAD_NOW (the marker $PENDING stays, and the next run tries again): git checkout kit-before-update by hand, then bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --yes"
  fi
  rm -f "$PENDING"
  say "[kit-update] the previous tree is back. Replaying the recorded installation from it."
  run_install; rc=$?
  say "[kit-update] the rollback installation exited $rc. The update to $CAND failed and was undone. Read $LOG, then update by hand when the cause is known."
  exit 1
}

# replay <candidate> -- the clone sits on the candidate: the recorded installation is replayed from its tree.
replay(){
  local rc
  run_install; rc=$?
  say "[kit-update] the recorded installation exited $rc."
  case "$rc" in
    0) rm -f "$PENDING"; say "[kit-update] updated to $CAND. Done."; exit 0 ;;
    2) rollback "the installation refused on the new tree (exit 2)" ;;
    *) rollback "the installation failed on the new tree (exit $rc)" ;;
  esac
}

main(){
  local a t n e tags cand_hdr why sig_fmt d='-----' tmp from bb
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

  KITDIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd -P)"
  REPO="${KITDIR%/deploy/mainnet-miner}"
  [ "$REPO" != "$KITDIR" ] || refuse "this script must run from deploy/mainnet-miner/ of the clone ($KITDIR)"
  [ -n "$DIR" ] || { [ -n "${HOME:-}" ] || refuse "HOME is not set: pass --dir"; DIR="$HOME/dendra-miner"; }
  case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac
  while [ "${#DIR}" -gt 1 ] && [ "${DIR%/}" != "$DIR" ]; do DIR="${DIR%/}"; done
  [[ $DIR =~ ^/[A-Za-z0-9._/-]+$ ]] || refuse "the directory $DIR has characters the kit cannot carry (letters, digits and ._/-)"

  for t in git ssh-keygen sha256sum flock; do command -v "$t" >/dev/null 2>&1 || unmeasured "$t is not installed: without it no tag can be read or verified."; done

  # The kit of this clone: <dir>/<chain id>/.env, the chain id read from the declaration of the clone's tree.
  CHAIN="$(tr -d '\r' < "$REPO/deploy/networks/$NET.conf" 2>/dev/null | sed -n 's/^chain_id=//p' | head -1 | tr -d '[:space:]')"
  [[ $CHAIN =~ ^[a-z0-9][a-z0-9-]{2,49}$ ]] || refuse "deploy/networks/$NET.conf of this clone declares no chain id: no kit can be named"
  CHAINDIR="$DIR/$CHAIN"; ENVF="$CHAINDIR/.env"; LOG="$CHAINDIR/kit-update.log"; PENDING="$CHAINDIR/.kit-update.pending"
  [ -r "$ENVF" ] || { LOG=""; refuse "no kit here: $ENVF is not readable (a kit installed with another --dir? pass the same --dir)"; }
  [ "$MODE" != cron ] || exec >> "$LOG" 2>&1
  exec 9> "$CHAINDIR/.kit-update.lock" || refuse "the lock $CHAINDIR/.kit-update.lock cannot be made"
  flock -n 9 || refuse "another run of this file holds $CHAINDIR/.kit-update.lock: it is not run twice at once"

  # The recorded installation, read under the lock.
  RERUN="$(kitval DENDRA_INSTALL_ARGS)"
  [ -n "$RERUN" ] || refuse "no recorded installation in $ENVF (DENDRA_INSTALL_ARGS): this kit was installed by an install.sh older than this file. Run deploy/mainnet-miner/install.sh once by hand, with your options; it records them."
  [[ $RERUN =~ $ARGS_RE ]] || refuse "the recorded installation holds a character this file does not hand to a shell (allowed: letters, digits, space and : / . _ ~ % ? = + @ , -). Run install.sh by hand."
  read -r -a RWORDS <<< "$RERUN"
  IWORDS=()
  for ((n = 0; n < ${#RWORDS[@]}; n++)); do
    case "${RWORDS[$n]}" in
      --accept-new-signers) refuse "the recorded installation carries --accept-new-signers, a gesture of one run that is never replayed: replayed it would accept any docker/RELEASE_SIGNERS without an operator reading the fingerprints. Run install.sh by hand without it; it records the installation again." ;;
      --image) refuse "the recorded installation carries --image, which a mainnet kit refuses: run install.sh by hand." ;;
      --yes) continue ;;
      --wallet) [ "${RWORDS[$((n + 1))]:-}" != new ] || refuse "the recorded installation carries --wallet new: replayed, it would make another wallet. Run install.sh by hand with the wallet's address." ;;
      --network) [ "${RWORDS[$((n + 1))]:-}" = "$NET" ] || refuse "the recorded installation names network ${RWORDS[$((n + 1))]:-none}, not $NET (--network)" ;;
    esac
    IWORDS+=("${RWORDS[$n]}")
  done

  # This clone.
  git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1 || refuse "$REPO is not a git clone: the kit cannot be moved to a tag."
  tmp="$(git -C "$REPO" status --porcelain --untracked-files=no 2>/dev/null)"
  [ -z "$tmp" ] || refuse "the clone carries local changes to tracked files; an update would carry or lose them:$(printf '\n%s' "$tmp" | head -5)"
  HEAD_NOW="$(git -C "$REPO" rev-parse -q --verify HEAD 2>/dev/null)"
  [ -n "$HEAD_NOW" ] || refuse "the clone has no readable HEAD."
  BRANCH_NOW="$(git -C "$REPO" symbolic-ref -q --short HEAD 2>/dev/null || true)"
  TAG_NOW="$(git -C "$REPO" describe --exact-match --tags HEAD 2>/dev/null | head -1 | tr -d '\r')"
  [[ $TAG_NOW =~ $RELEASE_TAG_RE ]] || TAG_NOW=""
  KIT_NOW="$(gate "$(cat "$REPO/docker/KIT_VERSION" 2>/dev/null)")"
  EPOCH_NOW="$(gate "$(cat "$REPO/docker/CONSENSUS_EPOCH" 2>/dev/null)")"
  [ -n "$KIT_NOW" ] && [ -n "$EPOCH_NOW" ] || refuse "the gates of this clone (docker/KIT_VERSION, docker/CONSENSUS_EPOCH) cannot be read."
  SIGNERS="$REPO/docker/RELEASE_SIGNERS"
  [ -r "$SIGNERS" ] || refuse "docker/RELEASE_SIGNERS is absent from this clone: a release tag cannot be verified, and a signature is required before anything moves."
  SIG_SHA="$(sha256sum "$SIGNERS" | cut -d' ' -f1)"
  SIG_REC="$(kitval DENDRA_RELEASE_SIGNERS_SHA256)"
  [ -n "$SIG_REC" ] || refuse "this kit recorded no signers file (DENDRA_RELEASE_SIGNERS_SHA256 is absent from $ENVF): there is no trust root to verify a tag with. Run install.sh by hand; it records the file."
  [ "$SIG_REC" = "$SIG_SHA" ] || refuse "docker/RELEASE_SIGNERS of this clone (sha256 $SIG_SHA) is not the file this kit recorded ($SIG_REC): the trust root changed under the kit. install.sh --accept-new-signers records a new one on purpose; nothing is verified with a file the kit did not record."

  # An update interrupted after its checkout is finished before anything else is read.
  if [ -r "$PENDING" ]; then
    CAND="$(sed -n 's/^candidate=//p' "$PENDING" | head -1 | tr -d '\r')"; from="$(sed -n 's/^from=//p' "$PENDING" | head -1 | tr -d '\r')"
    bb="$(sed -n 's/^branch=//p' "$PENDING" | head -1 | tr -d '\r')"; CAND_COMMIT="$(sed -n 's/^candidate_commit=//p' "$PENDING" | head -1 | tr -d '\r')"
    say "[kit-update] an update to ${CAND:-?} was interrupted after its checkout (marker $PENDING)."
    [[ $CAND =~ $RELEASE_TAG_RE ]] && [ -n "$from" ] && [ -n "$CAND_COMMIT" ] || refuse "the marker is unreadable (candidate, candidate_commit or from missing): finish by hand, then remove it."
    [ "$MODE" != plan ] || { say "[kit-update] --plan: the next run replays the recorded installation from $CAND when the clone sits on it, or drops the marker. Nothing moved."; exit 0; }
    if [ "$HEAD_NOW" = "$CAND_COMMIT" ]; then
      HEAD_NOW="$from"; BRANCH_NOW="$bb"
      say "[kit-update] the clone sits on $CAND: replaying the recorded installation from it."
      replay
    fi
    say "[kit-update] the clone is not on $CAND: the marker is dropped, and this run starts again."
    rm -f "$PENDING"
  fi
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
    [ -z "$HIGHER" ] || refuse "$HIGHER changes the network rules this clone runs: that is a new node binary and a governed upgrade, never an automatic act. Read the announcement, then move by hand."
    say "[kit-update] this clone sits on ${TAG_NOW:-its tree}, the newest release of its network rules origin publishes: nothing to do."; exit 0
  fi
  [ -z "$HIGHER" ] || say "[kit-update] note: skipped, they change the network rules (a governed upgrade, never an automatic act): $HIGHER"
  [ "$(git -C "$REPO" cat-file -t "refs/tags/$CAND" 2>/dev/null)" = tag ] || refuse "$CAND is not an annotated tag: it carries no signature to verify."
  # The tag object must name itself and a commit: a signature covers the header, not the name a forge publishes it
  # under, so the signed object of an older release republished under a newer name would otherwise pass.
  cand_hdr="$(git -C "$REPO" cat-file tag "refs/tags/$CAND" 2>/dev/null | tr -d '\r' | awk 'NF == 0 { exit } $1 == "tag" || $1 == "type" { print $1 "=" $2 }')"
  { printf '%s\n' "$cand_hdr" | grep -qxF -- "tag=$CAND" && printf '%s\n' "$cand_hdr" | grep -qxF -- "type=commit"; } \
    || refuse "the tag object published as $CAND does not name itself as a release tag of a commit (its header: $(printf '%s' "$cand_hdr" | tr '\n' ' ')): the signed object of another release under a newer name is not followed."
  CAND_COMMIT="$(git -C "$REPO" rev-parse -q --verify "refs/tags/$CAND^{commit}" 2>/dev/null)"
  [ -n "$CAND_COMMIT" ] || refuse "the commit of $CAND cannot be read."
  [ "$CAND_COMMIT" != "$HEAD_NOW" ] || { say "[kit-update] this clone already carries the tree of $CAND: nothing to do."; exit 0; }
  KIT_CAND="$(gate "$(git -C "$REPO" show "refs/tags/$CAND:docker/KIT_VERSION" 2>/dev/null)")"
  [ -n "$KIT_CAND" ] || refuse "the docker/KIT_VERSION of $CAND cannot be read from its tree."
  if ! [ "$KIT_CAND" -gt "$KIT_NOW" ] 2>/dev/null; then
    say "[kit-update] the newest release $CAND carries no newer kit than this clone (kit $KIT_NOW): nothing newer to move to."; exit 0
  fi
  # The candidate's VERSION: its own account of its gates and of the commit it was generated from.
  tmp="$(git -C "$REPO" show "refs/tags/$CAND:VERSION" 2>/dev/null | tr -d '\r')"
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
  sig_fmt="$(git -C "$REPO" cat-file tag "refs/tags/$CAND" 2>/dev/null | grep "^${d}BEGIN " | tail -1)"
  [ "$sig_fmt" = "${d}BEGIN SSH SIGNATURE${d}" ] || refuse "the tag $CAND carries ${sig_fmt:-no signature block}: the project signs its releases with an SSH key named in docker/RELEASE_SIGNERS, and nothing else is verified."
  why="$(git -C "$REPO" -c gpg.program=/bin/false -c gpg.ssh.allowedSignersFile="$SIGNERS" verify-tag "refs/tags/$CAND" 2>&1)" \
    || refuse "the tag $CAND does not verify with this clone's docker/RELEASE_SIGNERS. git said: $(printf '%s' "$why" | head -3 | tr '\n' ' ')"
  VKEY="$(printf '%s' "$why" | grep -o 'SHA256:[A-Za-z0-9+/=]*' | head -1)"
  git -C "$REPO" cat-file -e "refs/tags/$CAND:docker/RELEASE_SIGNERS" 2>/dev/null || refuse "$CAND carries no docker/RELEASE_SIGNERS."
  tmp="$(git -C "$REPO" show "refs/tags/$CAND:docker/RELEASE_SIGNERS" 2>/dev/null | sha256sum | cut -d' ' -f1)"
  [ "$tmp" = "$SIG_SHA" ] || refuse "the docker/RELEASE_SIGNERS of $CAND (sha256 $tmp) is not the file this kit recorded ($SIG_SHA): a change of signing keys is not followed by itself. Compare the fingerprints with the ones the project announced, then: git checkout --detach refs/tags/$CAND and bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --accept-new-signers --yes, by hand."
  git -C "$REPO" cat-file -e "refs/tags/$CAND:deploy/mainnet-miner/install.sh" 2>/dev/null || refuse "$CAND carries no deploy/mainnet-miner/install.sh: the installation could not be replayed from its tree."

  say "[kit-update] plan:"
  say "  from   ${TAG_NOW:-$HEAD_NOW}${BRANCH_NOW:+ (branch $BRANCH_NOW)}"
  say "  to     $CAND ($CAND_COMMIT), kit $KIT_CAND (this clone: kit $KIT_NOW), source ${V_SRC:0:12}"
  say "  tag    SSH signature verified with $SIGNERS (key ${VKEY:-?}); the candidate ships the same file ($SIG_SHA)"
  say "  1. git branch -f kit-before-update $HEAD_NOW   (the tree the clone leaves stays there until the next update)"
  say "  2. git checkout --detach refs/tags/$CAND         (never a branch; the marker $PENDING is written first, removed when done or undone)"
  say "  3. bash deploy/mainnet-miner/install.sh ${IWORDS[*]} --yes   (from the new tree)"
  say "  4. on a refused or failed installation: back to kit-before-update, then step 3 again from there"
  say "  log    $LOG"
  [ "$MODE" != plan ] || { say "[kit-update] --plan: nothing moved."; exit 0; }

  git -C "$REPO" branch -f kit-before-update "$HEAD_NOW" >/dev/null 2>&1 || refuse "the tree the clone leaves could not be kept on kit-before-update."
  printf 'candidate=%s\ncandidate_commit=%s\nfrom=%s\nbranch=%s\nwritten=%s\n' "$CAND" "$CAND_COMMIT" "$HEAD_NOW" "$BRANCH_NOW" "$(ts)" > "$PENDING" \
    || refuse "the marker $PENDING could not be written: an interrupted update could not be finished by the next run."
  if ! tmp="$(git -C "$REPO" checkout -q --detach "refs/tags/$CAND" 2>&1)"; then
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
