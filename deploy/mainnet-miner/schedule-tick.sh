#!/usr/bin/env bash
# One pass of the kit's schedule, once a minute, on a machine where no cron runs. The installer copies this file into the chain's
# directory (update-schedule.sh::write_tick) and the systemd timer or the loop runs that copy. It holds what the crontab lines
# hold elsewhere (update-cron.sh::install_kit_update_cron): the visit that is due, the node watch, the recovery after a restart
# of Docker, and the hourly memory check. The copy stays when an update goes back to a release that has no such file.
set -u
cd "$(dirname "${BASH_SOURCE[0]}")" || exit 0
root="$PWD"
value(){ sed -n "s/^$1=//p" .env 2>/dev/null | head -1; }
kit="$(value DENDRA_KIT_DIR)"
network="$(value DENDRA_NETWORK)"
[[ $kit == /* && $network == mainnet && -d $kit ]] || exit 0
# The next pass waits for this one, so each part of it ends by itself. A visit has limits of its own, and they add up to a day.
limited(){ if command -v timeout >/dev/null 2>&1; then timeout -k 60 "$@"; else shift; "$@"; fi; }

# A date that is empty, or that a wrong clock wrote, is due too (update-schedule.sh::still_ahead).
if ! grep -Exq 'scheduler=(none|package)' kit-update.schedule &&
   { [ -e .kit-update.probe ] || [ ! -s .kit-update.next ] ||
     [ -n "$(find .kit-update.next '(' -mmin +0 -o -newermt '+8 days' ')' 2>/dev/null)" ]; }; then
  if grep -qE '^[[:space:]]*--due\)' "$kit/kit_update.sh" 2>/dev/null; then
    limited 93600 bash "$kit/kit_update.sh" --due --network "$network" --dir "${root%/*}" >/dev/null 2>&1
  else
    # An older release came back. It knows the daily visit only.
    rm -f -- .kit-update.probe
    date -u -d '+1 day' +%s > .kit-update.next; touch -d '+1 day' .kit-update.next
    limited 93600 bash "$kit/kit_update.sh" --cron --network "$network" --dir "${root%/*}" >/dev/null 2>&1
  fi
fi
if [ "$network" = mainnet ] && [ "$(value DENDRA_NODE_MODE)" = on ]; then
  limited 7200 bash "$kit/control.sh" --dir "${root%/*}" watch 2>&1 | { bash "$kit/update-schedule.sh" --log node-watch.log; cat >/dev/null; }
  changed(){ [ -e "$1" ] && { [ "$1" -nt "$2" ] || [ "$1" -ot "$2" ]; }; }
  if changed /run/docker.pid app/network-checked || changed /run/docker.sock app/network-socket; then
    timeout -k 2 15 bash "$kit/network-boot.sh" "$root" /run/docker.pid /run/docker.sock >/dev/null 2>&1
  fi
fi
if [ -r "$kit/memtest_run.py" ] && [ -d dendra-miner.conf.hardware ] &&
   [ -z "$(find dendra-miner.conf.hardware/memtest.passed -mmin -60 2>/dev/null)" ]; then
  : > dendra-miner.conf.hardware/memtest.passed
  ( umask 077; limited 7200 python3 -EsB "$kit/memtest_run.py" --due "$root" 2>&1 | { bash "$kit/update-schedule.sh" --log dendra-miner.conf.hardware/memtest.log; cat >/dev/null; } )
fi
exit 0
