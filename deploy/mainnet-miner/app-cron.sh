#!/usr/bin/env bash
# A noninteractive migration can use the installing user's running cron.
app_cron_entry() (
  set -eu
  root="$1"; mode="$2"
  [[ $root =~ ^/[a-zA-Z0-9._/-]+$ ]]
  exec 8<"$HOME"; flock -x 8
  tmp="$(mktemp -d)"; trap 'rm -rf -- "$tmp"' EXIT
  read_tab() {
    crontab -l > "$1" 2> "$tmp/error" || { [ ! -s "$1" ] && grep -iq '^no crontab for ' "$tmp/error"; }
  }
  line="* * * * * /usr/bin/flock -n -F $root/app/run.lock $root/app/dendra-miner app --installation $root >/dev/null 2>&1 # dendra-miner-app"
  judge="* * * * * $root/app/dendra-miner app --installation $root --judge-worker >/dev/null 2>&1 # dendra-miner-judge"
  read_tab "$tmp/before"
  awk -v line="$line" -v judge="$judge" '$0 != line && $0 != judge' "$tmp/before" > "$tmp/after"
  [ "$mode" != install ] || printf '%s\n' "$line" >> "$tmp/after"
  [ "$mode" = remove ] || printf '%s\n' "$judge" >> "$tmp/after"
  if ! cmp -s "$tmp/before" "$tmp/after"; then
    read_tab "$tmp/current"
    cmp -s "$tmp/before" "$tmp/current" || exit 1
    crontab "$tmp/after"
    read_tab "$tmp/current"
    cmp -s "$tmp/after" "$tmp/current"
  fi
)
