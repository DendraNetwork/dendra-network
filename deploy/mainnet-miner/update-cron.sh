#!/usr/bin/env bash
# Maintain one daily update per kit in the installing user's crontab, with the line that makes a visit late when the
# computer was off at its hour, finishes an update that was cut, and answers the installer's test visit.
read_kit_crontab(){
  if crontab -l > "$1" 2> "$2"; then return 0; fi
  if grep -qi '^no crontab for ' "$2" && [ ! -s "$1" ]; then return 2; fi
  say "[!] the crontab could not be read. Its entries were left in place. Check crontab -l as the installing user and retry once the list is readable."
  return 1
}

# 0 for this installation, 1 for an unrelated line, 2 for a possible duplicate.
historical_kit_cron(){
  local line="$1" script="$2" cron_dir="$3" cron_home="$4" job path args net='' dir='' found=0
  local fields='^[[:blank:]]*(@[a-z]+|([[:alnum:]*/,-]+[[:blank:]]+){4}[[:alnum:]*/,-]+)[[:blank:]]+(.+)$'
  local daily='^[[:blank:]]*[0-9]{1,2}[[:blank:]]+[0-9]{1,2}([[:blank:]]+[*]){3}[[:blank:]]+bash[[:blank:]]+(/[A-Za-z0-9/._-]+/kit_update[.]sh)[[:blank:]]+--cron([[:blank:]].*)?$'
  local mention="(^|[[:blank:]'\";&|()])(/[A-Za-z0-9/._-]+/kit_update[.]sh)([[:blank:]'\";&|()]|$)"
  local cron_arg="(^|[[:blank:]'\"])--cron([[:blank:]'\";&|()]|$)"
  local updater_name="kit_update[.]sh([[:blank:]'\";&|()]|$)"
  local -a words
  [[ $line =~ $fields ]] || return 1
  job="${BASH_REMATCH[3]}"
  if [[ ! $line =~ $daily ]]; then
    [[ $job =~ $cron_arg ]] || return 1
    [[ $job =~ $updater_name ]] || return 1
    while [[ $job =~ $mention ]]; do
      path="${BASH_REMATCH[2]}"
      [ "$(realpath -m -- "$path")" != "$script" ] || return 2
      job="${job#*"$path"}"
      found=1
    done
    [ "$found" = 1 ] || return 2
    return 1
  fi
  path="${BASH_REMATCH[2]}"; args="${BASH_REMATCH[3]}"
  [ "$(realpath -m -- "$path")" = "$script" ] || return 1
  read -r -a words <<< "$args"
  set -- "${words[@]}"
  while [ "$#" -gt 0 ]; do
    [ "$#" -ge 2 ] || return 2
    case "$1" in
      --network)
        # A previous installation can still own this unmarked cron entry.
        [[ -z $net && $2 =~ ^(mainnet|testnet)$ ]] || return 2
        net="$2" ;;
      --dir)
        [[ -z $dir && $2 =~ ^/[A-Za-z0-9/._-]*$ ]] || return 2
        dir="$2" ;;
      *) return 2 ;;
    esac
    shift 2
  done
  [ "${net:-mainnet}" = "$NETWORK" ] || return 1
  if [ -z "$dir" ]; then
    [[ $cron_home =~ ^/[A-Za-z0-9/._-]*$ ]] || return 2
    dir="$cron_home/dendra-miner"
  fi
  dir="$(realpath -m -- "$dir")" || return 2
  [ "$dir" = "$cron_dir" ]
}

# The installer passes the scheduler state. Uninstall calls without arguments to remove all managed jobs.
# "stop" keeps every job except this kit's daily and late visits.
install_kit_update_cron(){
  local schedule_update="${1:-$AUTO_UPDATE}" script="$KITDIR/kit_update.sh" tmp mark seed hour minute line cron_dir old_net old_dir old_mark before_state after_state legacy_state
  local install_memory=$#
  local jobs_written=0 ambiguous='' line_number=0 cron_home="$HOME"
  # Match earlier scheduled entries exactly when replacing a kit job.
  local entry_re="^[0-9]+ [0-9]+ [*] [*] [*] bash -lc 'bash /[A-Za-z0-9/._-]+/kit_update[.]sh --cron --network (mainnet|testnet) --dir (/[A-Za-z0-9/._-]*)' # dendra-kit-update:(mainnet|testnet):([0-9a-f]{32})$"
  local home_re='^[[:blank:]]*HOME[[:blank:]]*=[[:blank:]]*(.*[^[:blank:]])?[[:blank:]]*$'
  if ! command -v crontab >/dev/null 2>&1; then
    [ "$schedule_update" = 0 ] || return 1
    return 0
  fi
  [[ $script =~ ^/[A-Za-z0-9/._-]+$ ]] || { say "[!] the clone path cannot be used in a crontab command. Use a path without spaces and check the schedule with crontab -l."; return 1; }
  [ -r "$script" ] || { say "[!] $script is missing. The update schedule could not be changed. Restore the release files and check crontab -l after retrying."; return 1; }
  cron_dir="$(realpath -e -- "$DIR")" || return 1
  [[ $cron_dir =~ ^/[A-Za-z0-9/._-]+$ ]] || return 1
  mark="# dendra-kit-update:$NETWORK:$(printf '%s' "$cron_dir" | sha256sum | cut -c1-32)"
  (
    # A crontab rewrite affects every kit installed by this user.
    flock -x 8 || return 1
    tmp="$(mktemp -d)" || return 1
    trap 'rm -rf "$tmp"' EXIT
    before_state=0
    read_kit_crontab "$tmp/before" "$tmp/error" || before_state=$?
    [ "$before_state" != 1 ] || return 1
    seed="$( { cat /etc/machine-id 2>/dev/null || hostname 2>/dev/null || echo machine; } | sha256sum | cut -c1-8)"
    [[ $seed =~ ^[0-9a-f]{8}$ ]] || return 1
    hour=$((16#${seed:0:4} % 24)); minute=$((16#${seed:4:4} % 60))
    # Keep the managed jobs under the environment of the entry they replace. An update-schedule.sh that knows no --log (an
    # older release that came back) reads nothing: cat keeps the node watch from a broken pipe.
    write_jobs(){
      [ "$schedule_update" != stop ] || return 0
      [ "$jobs_written" = 0 ] || return 0
      if [ "$install_memory" != 0 ] && [ -r "$KITDIR/memtest_run.py" ]; then
        printf '%s * * * * umask 077 && python3 -EsB %s/memtest_run.py --due %s 2>&1 | { bash %s/update-schedule.sh --log %s/dendra-miner.conf.hardware/memtest.log; cat >/dev/null; } # dendra-memory:%s:%s\n' \
          "$(((minute + 17) % 60))" "$KITDIR" "$CHAINDIR" "$KITDIR" "$CHAINDIR" "$NETWORK" "${mark##*:}" || return 1
      fi
      if [ "$schedule_update" = 1 ]; then
        local entry="$minute $hour * * * bash -lc 'bash $script --cron --network $NETWORK --dir $cron_dir' $mark"
        printf '%s\n' "$entry" || return 1
        # The date of .kit-update.next is when the next visit is due (update-schedule.sh::next_visit). An empty one, or one
        # that a wrong clock wrote, is due too (still_ahead). The line does nothing once the daily one is gone (kit_update.sh).
        # Earlier kits remove a line with the last mark, so none of them runs it after an update was undone.
        printf "* * * * * cd %s && { test -e .kit-update.probe || ! test -s .kit-update.next || test -n \"\$(find .kit-update.next '(' -mmin +0 -o -newermt '+8 days' ')' 2>/dev/null)\"; } && bash -lc 'bash %s --due --network %s --dir %s' >/dev/null 2>&1 # dendra-kit-update, late visits # dendra-node-watch:%s:%s\n" \
          "$CHAINDIR" "$script" "$NETWORK" "$cron_dir" "$NETWORK" "${mark##*:}" || return 1
      fi
      if [ "$install_memory" != 0 ] && [ "$NETWORK" = mainnet ] && [ "$NODE_MODE" = on ] &&
         { [ "$schedule_update" = 1 ] || grep -Fxqs DENDRA_NODE_MODE=on "$CHAINDIR/.env"; }; then
          [ -r "$KITDIR/control.sh" ] || return 1
          printf "* * * * * bash -lc 'bash %s/control.sh --dir %s watch 2>&1 | { bash %s/update-schedule.sh --log %s/node-watch.log; cat >/dev/null; }' # dendra-node-watch:%s:%s\n" \
            "$KITDIR" "$cron_dir" "$KITDIR" "$CHAINDIR" "$NETWORK" "${mark##*:}" || return 1
          local checked="$CHAINDIR/app/network-checked" socket="$CHAINDIR/app/network-socket"
          local pid_changed="test -e /run/docker.pid && { test /run/docker.pid -nt $checked || test /run/docker.pid -ot $checked; }"
          local socket_changed="test -e /run/docker.sock && { test /run/docker.sock -nt $socket || test /run/docker.sock -ot $socket; }"
          local changed="{ $pid_changed || { $socket_changed; }; }"
          local guard=DENDRA_NODE_MODE=on
          # Keep the older opt-in only for an installation that never recorded a node mode.
          if ! grep -q '^DENDRA_NODE_MODE=' "$CHAINDIR/.env"; then guard=DENDRA_AUTO_UPDATE=1; fi
          printf "* * * * * %s && grep -Fxqs %s %s/.env && bash -lc 'timeout -k 2 15 bash %s/network-boot.sh %s /run/docker.pid /run/docker.sock' >/dev/null 2>&1 # dendra-node-watch:%s:%s\n" \
            "$changed" "$guard" "$CHAINDIR" "$KITDIR" "$CHAINDIR" "$NETWORK" "${mark##*:}" || return 1
      fi
      jobs_written=1
    }
    while IFS= read -r line || [ -n "$line" ]; do
      line_number=$((line_number + 1))
      if [[ $line == *" # dendra-memory:$NETWORK:${mark##*:}" || $line == *" # dendra-node-watch:$NETWORK:${mark##*:}" ]]; then
        if [[ $schedule_update == stop && $line != *" # dendra-kit-update, late visits # dendra-node-watch:"* ]]; then
          printf '%s\n' "$line" || return 1
        fi
        continue
      fi
      if [[ $line =~ $home_re ]]; then
        cron_home="${BASH_REMATCH[1]}"
        case "$cron_home" in
          \"*\") cron_home="${cron_home:1:-1}" ;;
          \'*\') cron_home="${cron_home:1:-1}" ;;
        esac
      elif [[ $line =~ $entry_re ]]; then
        old_net="${BASH_REMATCH[1]}"; old_dir="${BASH_REMATCH[2]}"; old_mark="${BASH_REMATCH[3]}:${BASH_REMATCH[4]}"
        # Earlier kits hashed the spelling they were given.
        if [ "$old_net" = "$NETWORK" ] && [ "$old_mark" = "$NETWORK:$(printf '%s' "$old_dir" | sha256sum | cut -c1-32)" ] &&
           [ "$(realpath -m -- "$old_dir")" = "$cron_dir" ]; then
          write_jobs || return 1
          continue
        fi
      else
        legacy_state=0
        historical_kit_cron "$line" "$script" "$cron_dir" "$cron_home" || legacy_state=$?
        case "$legacy_state" in
          0) write_jobs || return 1; continue ;;
          2) ambiguous="${ambiguous:+$ambiguous, }$line_number" ;;
        esac
      fi
      printf '%s\n' "$line" || return 1
    done < "$tmp/before" > "$tmp/after" || return 1
    if [ -n "$ambiguous" ]; then
      say "[!] A possible duplicate updater job for $script needs review at line(s) $ambiguous of crontab -l."
      [ "$schedule_update" = 0 ] || return 2
    fi
    write_jobs >> "$tmp/after" || return 1
    if ! cmp -s "$tmp/before" "$tmp/after"; then
      [ "$schedule_update" != stop ] || [ -s "$tmp/after" ] || printf '# Dendra update visits removed.\n' > "$tmp/after" || return 1
      after_state=0
      read_kit_crontab "$tmp/current" "$tmp/error" || after_state=$?
      [ "$after_state" != 1 ] || return 1
      if [ "$before_state" != "$after_state" ] || ! cmp -s "$tmp/before" "$tmp/current"; then
        say "[!] the crontab changed while the update schedule was prepared. Its entries were left in place. Check crontab -l as the installing user and retry once the list is readable."
        return 1
      fi
      crontab "$tmp/after" || return 1
      crontab -l > "$tmp/check" && cmp -s "$tmp/after" "$tmp/check" || return 1
    fi
    if [ "$schedule_update" = 1 ]; then
      say "[ok] daily automatic update scheduled at $hour:$(printf '%02d' "$minute"), local time. Log: $CHAINDIR/kit-update.log"
    fi
  ) 8<"$HOME"
}
