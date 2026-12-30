#!/usr/bin/env bash
# The schedule of an installed kit: which program of this machine runs its visits, and the proof that it does.
# Sourced by install.sh, kit_update.sh, search.sh and deploy/uninstall.sh, after they set NETWORK, KITDIR, DIR and CHAINDIR.
#
# One scheduler per kit. cron when its daemon runs (update-cron.sh), else a systemd timer, else a small process of the
# installing user (loop), which ends with the machine. On a HiveOS rig the Dendra package makes the visits (package).
#
# Its files, in the chain's directory:
#   kit-update.schedule   the scheduler, and what the last test visit found
#   .kit-update.next      its date is when the next visit is due, so a visit missed while the computer was off is made late
#   .kit-update.probe     asks the scheduler for a test visit, which changes nothing and answers in kit-update.schedule
# Nothing here writes a schedule between two installations. An owner who removes it finds it removed (schedule_removal).

schedule_value(){ sed -n "s/^$1=//p" "$CHAINDIR/kit-update.schedule" 2>/dev/null | head -1; }

# Lock only while writing a chunk. A long model download must not hold up the
# node watch. Reuse the same inode so that two writers cannot lose each other.
host_log(){
  python3 -IB -c '
import fcntl, os, stat, sys
limit = 1 << 20
fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
if not stat.S_ISREG(os.fstat(fd).st_mode) or os.fstat(fd).st_nlink != 1:
    sys.exit("The log is not a private regular file. Check its path and permissions.")
with os.fdopen(fd, "r+b", buffering=0) as log:
    while True:
        chunk = os.read(0, 65536)
        if len(sys.argv) > 2:
            sys.stdout.buffer.write(chunk)
            sys.stdout.buffer.flush()
        fcntl.flock(fd, fcntl.LOCK_EX)
        if log.seek(0, 2) + len(chunk) > limit:
            log.seek(-limit // 2, 2)
            tail = log.read(limit // 2)
            log.seek(0)
            log.write(tail)
            log.truncate()
        log.write(chunk)
        fcntl.flock(fd, fcntl.LOCK_UN)
        if not chunk:
            break
' "$@" || {
    # A full disk must not send a broken pipe to the installer or node watch.
    if [ "${2:-}" = echo ]; then cat; else cat >/dev/null; fi
    return 1
  }
}
if [[ ${BASH_SOURCE[0]} == "$0" && ${1:-} == --log ]]; then host_log "$2"; exit $?; fi

# schedule_write <key=value>... -> those lines replace their namesakes, the others stay.
schedule_write(){
  local file="$CHAINDIR/kit-update.schedule" tmp pair
  tmp="$(mktemp "$file.XXXXXX")" || return 1
  if [ -f "$file" ]; then cat -- "$file" > "$tmp" || { rm -f -- "$tmp"; return 1; }; fi
  for pair in "$@"; do
    if ! sed -i "/^${pair%%=*}=/d" "$tmp" || ! printf '%s\n' "$pair" >> "$tmp"; then rm -f -- "$tmp"; return 1; fi
  done
  if ! chmod 0600 "$tmp" || ! mv -fT -- "$tmp" "$file"; then rm -f -- "$tmp"; return 1; fi
}

# What the miner's own process may read: it runs in a container that sees app-public only. No path, no name, no log text.
publish_visits(){
  local out="$CHAINDIR/app-public" kind proof since visit=0 at result reason target misses tmp record="$CHAINDIR/kit-update.result"
  [ "$NETWORK" = mainnet ] && [ -d "$out" ] && [ ! -L "$out" ] || return 0
  kind="$(schedule_value scheduler)"; proof="$(schedule_value proof)"
  [[ $kind =~ ^(cron|systemd|loop|package|none)$ ]] || kind=none
  [[ $proof =~ ^[a-z_]{1,32}$ ]] || proof=unproved
  if [ -f "$CHAINDIR/kit-update.last" ]; then visit="$(date -u -r "$CHAINDIR/kit-update.last" +%s)" || visit=0; fi
  result="$(sed -n 's/^result=//p' "$record" 2>/dev/null | head -1)"
  reason="$(sed -n 's/^reason=//p' "$record" 2>/dev/null | head -1)"
  target="$(sed -n 's/^candidate=//p' "$record" 2>/dev/null | head -1)"
  at="$(sed -n 's/^at=//p' "$record" 2>/dev/null | head -1)"
  if [ -n "$at" ]; then at="$(date -u -d "$at" +%s 2>/dev/null)" || at=0; fi
  [[ $result =~ ^[a-z]{1,16}$ ]] || result=none
  [[ $reason =~ ^[a-z_]{0,32}$ ]] || reason=""
  [[ $target =~ ^v[0-9]{1,6}[.][0-9]{1,6}[.][0-9]{1,6}$ ]] || target=""
  since="$(schedule_value since)"; [[ $since =~ ^[1-9][0-9]{0,11}$ ]] || since=0
  misses="$(sed -n 's/^misses=//p' "$CHAINDIR/.kit-update.retry" 2>/dev/null | head -1)"; [[ $misses =~ ^[1-9][0-9]{0,5}$ ]] || misses=0
  tmp="$(mktemp "$out/.kit-update.XXXXXX")" || return 1
  if ! printf '{"schedule":"%s","proof":"%s","since":%s,"visit":%s,"at":%s,"result":"%s","reason":"%s","target":"%s","misses":%s}\n' \
       "$kind" "$proof" "$since" "${visit:-0}" "${at:-0}" "$result" "$reason" "$target" "$misses" > "$tmp" ||
     ! chmod 0644 "$tmp" || ! mv -fT -- "$tmp" "$out/kit-update.json"; then
    rm -f -- "$tmp"
    return 1
  fi
}

# next_visit <seconds> -> the next visit is due then, whatever the scheduler.
next_visit(){
  local at tmp
  at="$(($(date -u +%s) + $1))" || return 1
  tmp="$(mktemp "$CHAINDIR/.kit-update.next.XXXXXX")" || return 1
  if ! printf '%s\n' "$at" > "$tmp" || ! touch -d "@$at" "$tmp" || ! mv -fT -- "$tmp" "$CHAINDIR/.kit-update.next"; then
    rm -f -- "$tmp"
    return 1
  fi
}

# still_ahead <unix time> -> 0 while that date is one to wait for. The kit writes none further than 7 days: one that is comes
# from a clock that was wrong. Neither that one nor a date that cannot be read holds a visit back.
still_ahead(){
  local left
  [[ $1 =~ ^[0-9]{1,12}$ ]] || return 1
  left=$((10#$1 - $(date -u +%s)))
  [ "$left" -gt 0 ] && [ "$left" -le 691200 ]
}
visit_due(){ ! still_ahead "$(head -1 "$CHAINDIR/.kit-update.next" 2>/dev/null)"; }

# own_update_lock -> the update lock, which only the installing user can open. Another user of the machine who held it would stop
# every visit.
own_update_lock(){
  (umask 077; : >> "$CHAINDIR/.kit-update.lock") 2>/dev/null || :
  chmod 0600 "$CHAINDIR/.kit-update.lock" 2>/dev/null || :
}

schedule_hash(){ printf '%s' "$1" | sha256sum | cut -c1-32; }

# --- the systemd timer ---
systemd_running(){ systemctl show --property=Version --value >/dev/null 2>&1; }

timer_unit(){ printf 'dendra-kit-%s-%s' "$NETWORK" "$(schedule_hash "$(realpath -m -- "$DIR")" | cut -c1-12)"; }

# timer_files -> 0 when a unit file of this kit's timer is on the machine, whether it runs or not.
timer_files(){ [ -e "/etc/systemd/system/$(timer_unit).timer" ] || [ -e "/etc/systemd/system/$(timer_unit).service" ]; }

# schedule_timer on|off: the timer starts one pass of schedule-tick.sh a minute. Persistent makes the pass a stopped
# computer missed; the pass itself reads which visit is due. An update that comes by itself has no password for sudo: a timer
# that already runs keeps its files then, since they only name schedule-tick.sh.
schedule_timer(){
  local unit units=/etc/systemd/system tmp file rc=0
  unit="$(timer_unit)"
  if [ "$1" = off ]; then
    timer_files || return 0
    priv systemctl disable --now "$unit.timer" >/dev/null 2>&1 || :
    priv rm -f -- "$units/$unit.timer" "$units/$unit.service" && priv systemctl daemon-reload
    return
  fi
  systemd_running || return 1
  tmp="$(mktemp -d "$CHAINDIR/.kit-timer.XXXXXX")" || return 1
  cat > "$tmp/$unit.service" <<UNIT
[Unit]
Description=Dendra kit: daily update, node watch and Docker recovery
After=network-online.target docker.service
Wants=network-online.target
[Service]
Type=oneshot
User=$(id -u)
ExecStart=/bin/bash -lc 'exec /bin/bash $CHAINDIR/schedule-tick.sh'
KillMode=process
TimeoutStartSec=2d
LogLevelMax=notice
UNIT
  cat > "$tmp/$unit.timer" <<UNIT
[Unit]
Description=Dendra kit: one pass a minute
[Timer]
OnCalendar=minutely
Persistent=true
AccuracySec=10s
[Install]
WantedBy=timers.target
UNIT
  for file in "$unit.service" "$unit.timer"; do
    if ! cmp -s "$tmp/$file" "$units/$file"; then
      priv install -m 0644 "$tmp/$file" "$units/$file" || { rc=1; break; }
      rc=2
    fi
  done
  rm -rf -- "$tmp"
  if [ "$rc" = 1 ]; then systemctl is-active --quiet "$unit.timer"; return; fi
  if [ "$rc" = 2 ]; then priv systemctl daemon-reload || return 1; fi
  if [ "$rc" = 2 ] || ! systemctl is-active --quiet "$unit.timer"; then priv systemctl enable --now "$unit.timer" || return 1; fi
  systemctl is-active --quiet "$unit.timer"
}

# timer_gives_way -> 1 when the timer of an earlier installation makes the visits and this run may not remove it. It keeps them
# then: one schedule, and one that works.
timer_gives_way(){ schedule_timer off || ! systemctl is-active --quiet "$(timer_unit).timer"; }

# --- the process of the installing user ---
# It runs schedule-tick.sh every minute in a login shell, as cron and the timer do, and ends once that file is gone. Of the shell
# that installs, it keeps what names the user and what Docker needs. It alone holds its lock: a program that a pass starts and
# leaves at work does not. It waits for that lock, which loop_running takes for an instant.
schedule_loop(){
  local tick="$CHAINDIR/schedule-tick.sh" name
  local -a kept=()
  [ "$1" = on ] || return 0
  for name in HOME USER LOGNAME SHELL PATH LANG XDG_RUNTIME_DIR DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG DOCKER_CERT_PATH DOCKER_TLS_VERIFY; do
    [ -z "${!name+set}" ] || kept+=("$name=${!name}")
  done
  # shellcheck disable=SC2016  # the loop reads its own arguments
  env -i "${kept[@]}" setsid nohup bash -c 'exec 4>>"$1"; flock -w 10 4 || exit 0
    while [ -f "$0" ]; do bash -lc "exec bash \"\$0\"" "$0" </dev/null 4>&-; sleep 60 4>&-; done' "$tick" "$CHAINDIR/.kit-update.loop" \
    </dev/null >/dev/null 2>&1 5<&- 6<&- 7<&- 8<&- 9<&- &
  loop_running
}
loop_running(){
  local n
  # A busy machine may take seconds to start it.
  for ((n = 0; n < 150; n++)); do
    ! flock -n "$CHAINDIR/.kit-update.loop" true 2>/dev/null || { sleep 0.1; continue; }
    return 0
  done
  return 1
}

write_tick(){
  local tmp
  tmp="$(mktemp "$CHAINDIR/.schedule-tick.XXXXXX")" || return 1
  if ! cat -- "$KITDIR/schedule-tick.sh" > "$tmp" || ! chmod 0700 "$tmp" || ! mv -fT -- "$tmp" "$CHAINDIR/schedule-tick.sh"; then
    rm -f -- "$tmp"
    return 1
  fi
}

# --- the choice ---
# crontab_usable -> 0 when this user may use crontab. An administrator can refuse it while cron runs.
crontab_usable(){
  local said
  command -v crontab >/dev/null 2>&1 || return 1
  said="$(crontab -l 2>&1)" || [[ ${said,,} == *"no crontab for "* ]]
}

# schedule_removal <scheduler> -> the command that takes the updates off this machine until its next installation.
schedule_removal(){
  printf 'bash %q --stop-updates --network %q --dir %q' "$KITDIR/kit_update.sh" "$NETWORK" "$DIR"
}

# Only the owner's own stop ends the visits. A kit that found no scheduler, or a line the owner wrote, still answers when it is called.
updates_stopped(){ [ "$(schedule_value scheduler):$(schedule_value stopped)" = none:1 ]; }
stop_updates(){
  local kind
  exec 9< "$CHAINDIR/.kit-update.lock" && flock -n 9 ||
    refuse "the installation lock is missing or busy. Wait for the installer and try again."
  [ ! -e "$PENDING" ] || refuse "an update is pending. Finish it with $(this_script --network "$NETWORK" --dir "$DIR") before stopping visits."
  [ "$(kitval DENDRA_NETWORK)" = "$NETWORK" ] && [ "$(kitval DENDRA_KIT_DIR)" = "$KITDIR" ] ||
    refuse "the installed network or clone differs from $NETWORK at $KITDIR. Run the command from the installed clone."
  kind=cron
  if [ -e "$CHAINDIR/kit-update.schedule" ] || [ -L "$CHAINDIR/kit-update.schedule" ]; then
    kind="$(sed -n 's/^scheduler=//p' "$CHAINDIR/kit-update.schedule")" ||
      refuse "the schedule could not be read. Check access to $CHAINDIR/kit-update.schedule and retry."
  fi
  case "$kind" in
    cron)
      source "$KITDIR/update-cron.sh" && install_kit_update_cron stop ||
        refuse "the crontab could not be verified. Check crontab -l as the installing user and retry." ;;
    systemd|loop) ;;
    none) return 0 ;;
    *) refuse "the scheduler is ${kind:-missing}. This command handles cron, systemd and the loop. Check $CHAINDIR/kit-update.schedule." ;;
  esac
  schedule_write scheduler=none proof=missing stopped=1 || failed "could not record the stop. Check write access to $CHAINDIR and retry."
  publish_visits || :
  say "Automatic updates are off until the next installation. Maintenance continues."
}

# schedule_kit -> SCHEDULER, with every other scheduler of this kit removed. The caller has read whether cron runs
# (cron_running, install.sh) and defines priv, NODE_MODE and say.
schedule_kit(){
  local rc=0
  SCHEDULER=none
  [ -s "$CHAINDIR/.kit-update.next" ] || next_visit 87300 || return 1
  if [ "${UPDATE_CHANNEL:-}" = package ]; then
    SCHEDULER=package
    schedule_write scheduler=package proof=package "since=$(date -u +%s)" || return 1
    if command -v crontab >/dev/null 2>&1 && cron_running && schedule_timer off && install_kit_update_cron 0; then
      rm -f -- "$CHAINDIR/schedule-tick.sh"
      return
    fi
    AUTO_UPDATE=0 install_kit_update_cron ||
      say "[!] An earlier schedule of this kit could not be removed. Check crontab -l and systemctl list-timers 'dendra-kit-*', because the Dendra package makes the visits on this rig."
    write_tick && schedule_loop on || { say "[!] Maintenance could not start. Start cron and restart the Dendra package."; return 1; }
    return
  fi
  if command -v crontab >/dev/null 2>&1 && cron_running && timer_gives_way; then
    install_kit_update_cron 1 || rc=$?
    # The table changed under this run, or one read failed: once more before another scheduler is taken.
    if [ "$rc" = 1 ]; then sleep 1; rc=0; install_kit_update_cron 1 || rc=$?; fi
    # The line of an earlier run is still there and could not be renewed. A second schedule beside it would be one too many.
    if [ "$rc" = 1 ] && cron_line_present; then rc=0; fi
    # 2: a line this kit did not write also runs its updater. A second schedule would not help its owner.
    [ "$rc" != 2 ] || { schedule_write scheduler=none proof=duplicate stopped=; return 2; }
    if [ "$rc" = 0 ]; then
      SCHEDULER=cron
      rm -f -- "$CHAINDIR/schedule-tick.sh"
      ! timer_files ||
        say "[!] The kit's systemd timer $(timer_unit).timer is off and its files are still there. Cron makes the visits now. To remove them, run sudo rm /etc/systemd/system/$(timer_unit).timer /etc/systemd/system/$(timer_unit).service"
      schedule_write scheduler=cron "proof=${1:-waiting}" "since=$(date -u +%s)"
      return
    fi
  fi
  write_tick || return 1
  if schedule_timer on; then SCHEDULER=systemd
  elif schedule_loop on; then SCHEDULER=loop; fi
  # A line left in the crontab would wake up beside the new schedule as soon as cron starts.
  if [ "$SCHEDULER" != none ] && command -v crontab >/dev/null 2>&1; then
    AUTO_UPDATE=0 install_kit_update_cron || say "[!] The kit's lines in the crontab could not be removed. Check crontab -l as the installing user, because $SCHEDULER makes the visits now."
  fi
  if [ "$SCHEDULER" = none ]; then rm -f -- "$CHAINDIR/schedule-tick.sh"; schedule_write scheduler=none proof=missing stopped=; return 1; fi
  schedule_write "scheduler=$SCHEDULER" "proof=${1:-waiting}" "since=$(date -u +%s)"
}

# --- the proof ---
# request_proof -> asks for a test visit. The scheduler makes it at its next pass, in its own environment.
request_proof(){
  local nonce
  nonce="$(tr -d - < /proc/sys/kernel/random/uuid)" && [ "${#nonce}" = 32 ] || return 1
  schedule_write proof=waiting "asked=$nonce" answered= || return 1
  (umask 077; printf '%s\n' "$nonce" > "$CHAINDIR/.kit-update.probe.new") &&
    mv -fT -- "$CHAINDIR/.kit-update.probe.new" "$CHAINDIR/.kit-update.probe"
}

# answer_proof -> the test visit, run by the scheduler (kit_update.sh --due). It reads what a real visit needs, then makes a whole
# visit up to the point where something would change, and writes the first thing that is in the way.
answer_proof(){
  local probe="$CHAINDIR/.kit-update.probe" log="$CHAINDIR/kit-update.log" nonce found=ok tool path said rc=0
  # The installer asks for the test before it lets go of the update lock. The pass of the next minute answers then.
  if command -v flock >/dev/null 2>&1 && [ -w "$CHAINDIR/.kit-update.lock" ]; then ( flock -w 20 9 ) 9>> "$CHAINDIR/.kit-update.lock" || return 0; fi
  read -r nonce < "$probe" 2>/dev/null
  rm -f -- "$probe"
  [[ $nonce =~ ^[a-f0-9]{32}$ ]] || return 0
  for tool in git ssh-keygen sha256sum flock timeout python3 docker; do
    command -v "$tool" >/dev/null 2>&1 || { found="no_${tool//-/_}"; break; }
  done
  if [ "$found" = ok ] && { [ -z "${HOME:-}" ] || [ ! -w "$HOME" ]; }; then found=no_home; fi
  if [ "$found" = ok ] && ! timeout -k 2 30 docker ps -q >/dev/null 2>&1; then found=no_docker_access; fi
  if [ "$found" = ok ] && ! git -C "$REPO" rev-parse --verify HEAD >/dev/null 2>&1; then found=no_clone_access; fi
  if [ "$found" = ok ] && [ -n "$(git -C "$REPO" status --porcelain --untracked-files=no 2>/dev/null)" ]; then found=local_changes; fi
  if [ "$found" = ok ] && ! timeout -k 2 60 git -C "$REPO" ls-remote --tags origin >/dev/null 2>&1; then found=no_origin; fi
  if [ "$found" = ok ] && [ "$(sed -n 's/^DENDRA_GPU=//p' "$CHAINDIR/.env" | head -1)" = on ]; then
    path="$PATH:${DENDRA_NVIDIA_DIRS-/usr/lib/wsl/lib:/usr/local/nvidia/bin:/opt/nvidia/bin}"
    ( PATH="$path"; command -v nvidia-smi >/dev/null 2>&1 ) || found=no_nvidia_smi
  fi
  if [ "$found" = ok ] && ! ( : >> "$log" && : >> "$CHAINDIR/.kit-update.lock" ) 2>/dev/null; then found=no_write; fi
  if [ "$found" = ok ]; then
    said="$(timeout -k 5 120 bash "$KITDIR/kit_update.sh" --rehearse --network "$NETWORK" --dir "$DIR" 2>&1)" || rc=$?
    # A release for network rules that this node has not confirmed waits for the vote, not for this machine.
    case "$rc:${said##*$'\n'}" in
      0:*|*:step=epoch) ;;
      124:*|137:*) found=no_origin ;;
      *:step=[a-z]*) found="${said##*step=}" ;;
      *) found=settings ;;
    esac
    [ "$found" = ok ] || while IFS= read -r path; do printf '%s test visit: %s\n' "$(date -u +%FT%TZ)" "$path"; done <<< "$said" | host_log "$log"
  fi
  schedule_write "proof=$found" "answered=$nonce" "proved_at=$(date -u +%FT%TZ)" || return 1
  publish_visits
}

# proof_text <found> <scheduler> -> what it means and the gesture.
proof_text(){
  local where="in the environment of $2"
  case "$1" in
    no_docker_access) echo "docker ps failed $where. Check that $(id -un) may use Docker without sudo (groups), then log in again." ;;
    no_clone_access) echo "git could not read the clone $REPO $where. Check its owner with ls -ld $REPO." ;;
    local_changes) echo "the clone has changed files, and an update never overwrites them. Run git -C $REPO status --short, then restore them with git checkout -- <file>." ;;
    no_origin) echo "git could not reach the project's repository $where. Check the connection with git -C $REPO ls-remote --tags origin." ;;
    no_nvidia_smi) echo "nvidia-smi is not in the PATH $where. Add its folder to the PATH in ~/.profile." ;;
    no_write) echo "$(id -un) cannot write in kit-update.log or .kit-update.lock of $CHAINDIR. An earlier run with sudo may own them. Run sudo chown $(id -un) $CHAINDIR/kit-update.log $CHAINDIR/.kit-update.lock." ;;
    no_home) echo "HOME is not set or not writable $where. Set HOME to the folder of $(id -un)." ;;
    no_*) echo "${1#no_} is not in the PATH $where. Install it, or add its folder to the PATH in ~/.profile." ;;
    *) echo "it stops at the step \"$1\". The end of $CHAINDIR/kit-update.log says why." ;;
  esac
}

# verify_schedule <seconds> -> waits for the answer and says it in one line. It never fails an installation.
verify_schedule(){
  local until kind asked found again
  kind="$(schedule_value scheduler)"
  again="$(printf 'bash %q --verify-schedule --network %q --dir %q' "$KITDIR/kit_update.sh" "$NETWORK" "$DIR")"
  [ -z "${WSL_DISTRO:-}" ] || again="wsl.exe -d $WSL_DISTRO --exec $again"
  case "$kind" in
    package) say "[ok] Automatic update: this rig updates through its Dendra package. Select the new release in the flight sheet when the miner's log names one."; return 0 ;;
    cron|systemd|loop) ;;
    *) case "$(schedule_value proof)" in
         duplicate) say "[!] Automatic update: not scheduled. Another line of your crontab may already run this kit's updater. Remove that line with crontab -e, then run the installer again." ;;
         *) say "[!] Automatic update: not scheduled. This machine runs neither cron nor systemd for $(id -un), and no background process could start. Install and start cron, then run the installer again." ;;
       esac
       publish_visits || :
       return 1 ;;
  esac
  asked="$(schedule_value asked)"
  [ "$1" = 0 ] || say "[..] testing the automatic update: $kind runs a test visit, which changes nothing, within two minutes"
  until=$((SECONDS + $1))
  while [ "$(schedule_value answered)" != "$asked" ] || [ -z "$asked" ]; do
    if [ "$SECONDS" -ge "$until" ]; then
      schedule_write proof=silent || :
      publish_visits || :
      say "[!] Automatic update: $kind did not run the test visit within $1 seconds. Check $(scheduler_check "$kind"), then test it again with: $again"
      return 1
    fi
    sleep 1
  done
  found="$(schedule_value proof)"
  if [ "$found" != ok ]; then
    say "[!] Automatic update: $kind runs it, but a visit cannot update this kit yet: $(proof_text "$found" "$kind") Then test it again with: $again"
    return 1
  fi
  say "[ok] Automatic update: verified. ${kind^} ran a test visit at $(schedule_value proved_at) and changed nothing. New signed releases install by themselves, checked once a day."
  [ "$kind" != loop ] || say "    No cron and no systemd run here, so a background process of $(id -un) makes the visits. It ends when this machine restarts. Updates stop then, and a miner whose update was cut by that restart stays off. After each restart, start the visits again with: $again"
}
scheduler_check(){
  case "$1" in
    cron) echo "that cron runs (ps -C cron,crond) and that crontab -l lists the kit's lines" ;;
    systemd) echo "systemctl status $(timer_unit).timer" ;;
    *) echo "that the process of schedule-tick.sh runs (pgrep -af schedule-tick.sh)" ;;
  esac
}

# cron_line_present -> 0 when the daily line of this kit is in the crontab, 1 when it is not, 2 when the table cannot be read.
cron_line_present(){
  local table
  command -v crontab >/dev/null 2>&1 || return 1
  table="$(crontab -l 2>&1)" || { [[ ${table,,} == *"no crontab for "* ]] && return 1; return 2; }
  [[ $table == *" # dendra-kit-update:$NETWORK:$(schedule_hash "$(realpath -m -- "$DIR")")"* ]]
}

# schedule_present -> 0 when this kit's schedule is where the installer put it, 1 when it was removed, 2 when it cannot be read.
# An installation of an earlier release left no record: its line in the crontab says that it is there, nothing says it is not.
schedule_present(){
  case "$(schedule_value scheduler)" in
    cron) cron_line_present ;;
    '') cron_line_present || return 2 ;;
    systemd) systemctl is-active --quiet "$(timer_unit).timer" ;;
    loop) [ -f "$CHAINDIR/schedule-tick.sh" ] && ! flock -n "$CHAINDIR/.kit-update.loop" true 2>/dev/null ;;
    package) return 0 ;;
    none) return 1 ;;
    *) return 2 ;;
  esac
}
