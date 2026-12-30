#!/usr/bin/env bash
# Called after the verified mainnet image has started. The HTTP process runs as the installer.
install_miner_app() (
  set -eu
  root="$ROOT_DIR"; app="$root/app"; unit=dendra-miner-app.service; worker=dendra-miner-judge
  [ ! -L "$app" ] && [ ! -L "$root/app-public" ] || exit 1
  # shellcheck disable=SC2174  # mode 700 is wanted on the app directory only: its parent, ROOT_DIR, exists since install.sh made it
  mkdir -p -m 700 "$app"
  tmp="$(mktemp -d "$app/install.XXXXXX")"; trap 'rm -rf -- "$tmp"' EXIT
  cid="$(docker ps -aq --no-trunc --filter label=com.docker.compose.project=dendra-miner-mainnet --filter label=com.docker.compose.service=miner --filter label=com.docker.compose.oneoff=False)"
  [[ $cid =~ ^[a-f0-9]{64}$ ]]
  pin="$(installed_setting "$root/.env" DENDRA_MINER_GO_IMAGE)"
  image_form "$pin" "installed mainnet image"
  image_id="$(docker image inspect --format '{{.Id}}' "$pin")"
  [ -n "$image_id" ] && [ "$(docker inspect --format '{{.Image}}' "$cid")" = "$image_id" ] || exit 1
  docker cp "$cid:/usr/local/bin/dendra-miner" "$tmp/miner"
  clone="$(cd "$REPO" && pwd -P)"
  (umask 077; printf '%s\n' "$clone" > "$tmp/kit-clone")
  mv -fT "$tmp/kit-clone" "$app/kit-clone"
  chmod 0755 "$tmp/miner"
  if ! cmp -s "$tmp/miner" "$app/dendra-miner"; then mv -fT "$tmp/miner" "$app/dendra-miner"; fi
  cat > "$tmp/unit" <<UNIT
[Unit]
Description=Dendra mainnet miner app
After=network-online.target docker.service
Wants=network-online.target
[Service]
User=$(id -u)
ExecStart=$app/dendra-miner app --installation $root
Restart=always
RestartSec=2
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ReadWritePaths=$root
[Install]
WantedBy=multi-user.target
UNIT
  cat > "$tmp/$worker.path" <<UNIT
[Unit]
Description=Watch for a Dendra judge switch request
[Path]
PathExists=$app/judge-request.json
[Install]
WantedBy=multi-user.target
UNIT
  cat > "$tmp/$worker.service" <<UNIT
[Unit]
Description=Switch the Dendra mainnet judge
After=network-online.target docker.service
Wants=network-online.target
[Service]
User=$(id -u)
ExecStart=$app/dendra-miner app --installation $root --judge-worker
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ReadWritePaths=$root
UNIT
  cron_mode=0
  # Asked only when a unit has to change: a nightly visit with nothing to do leaves sudo alone.
  unprivileged() { [ -n "${DENDRA_KIT_UPDATE_CRON:-}" ] && [ "$(id -u)" != 0 ] && ! sudo -n true 2>/dev/null; }
  if [ -f "$app/cron-managed" ] || ! systemctl show --property=Version --value >/dev/null 2>&1 ||
     { [ ! -f "/etc/systemd/system/$unit" ] && unprivileged; }; then
    cron_mode=1
    source "$REPO/deploy/mainnet-miner/app-cron.sh"
    if command -v crontab >/dev/null 2>&1; then
      app_cron_entry "$root" install
      : > "$app/cron-managed"
      rm -f -- "$app/session-only"
    else
      : > "$app/session-only"
      say "[!] No crontab or systemd service is available. The app and background visits end when the machine restarts. Install and start cron, then run the installer again."
    fi
    nohup /usr/bin/flock -w 8 -F "$app/run.lock" "$app/dendra-miner" app --installation "$root" </dev/null >/dev/null 2>&1 7<&- 8<&- 9<&- &
  else
    app_changed=0
    worker_changed=0
    if ! cmp -s "$tmp/unit" "/etc/systemd/system/$unit"; then
      priv install -m 0644 "$tmp/unit" "/etc/systemd/system/$unit"
      app_changed=1
    fi
    for file in "$worker.path" "$worker.service"; do
      if ! cmp -s "$tmp/$file" "/etc/systemd/system/$file"; then
        worker_changed=1
        if ! unprivileged; then priv install -m 0644 "$tmp/$file" "/etc/systemd/system/$file"; fi
      fi
    done
    if [ "$app_changed" = 1 ] || { [ "$worker_changed" = 1 ] && ! unprivileged; }; then
      priv systemctl daemon-reload
    fi
    if { [ "$worker_changed" = 1 ] || ! systemctl is-active --quiet "$worker.path"; } && unprivileged; then
      source "$REPO/deploy/mainnet-miner/app-cron.sh"
      app_cron_entry "$root" judge
      : > "$app/judge-cron-managed"
    else
      if [ "$worker_changed" = 1 ] || ! systemctl is-active --quiet "$worker.path"; then
        priv systemctl enable --now "$worker.path"
      fi
      if [ -f "$app/judge-cron-managed" ]; then
        source "$REPO/deploy/mainnet-miner/app-cron.sh"
        app_cron_entry "$root" remove
        rm -f "$app/judge-cron-managed"
      fi
    fi
    if [ "$app_changed" = 1 ]; then
      priv systemctl enable "$unit"
      priv systemctl restart "$unit"
    elif ! systemctl is-active --quiet "$unit"; then priv systemctl start "$unit"; fi
  fi
  for file in install_app.sh dendra.svg; do
    install -m 0644 "$REPO/deploy/app/$file" "$tmp/$file"
    mv -fT "$tmp/$file" "$app/$file"
  done
  bash "$app/install_app.sh" "$root" || say "[!] The launcher of the miner app could not be written. Check who owns ~/.local with ls -ld ~/.local ~/.local/bin ~/.local/share. The app itself works in a browser."
  binary_id="$(stat -Lc '%d:%i' "$app/dendra-miner")"
  for ((n=0; n<30; n++)); do
    if [ "$(cat "$app/started" 2>/dev/null)" = "$binary_id" ] && [ -s "$root/app-public/url" ] && [ -s "$app/fingerprint" ] &&
       { { [ "$cron_mode" = 1 ] && ! /usr/bin/flock -n "$app/run.lock" true; } || { [ "$cron_mode" = 0 ] && systemctl is-active --quiet "$unit"; }; }; then
      say "Miner app: $(cat "$root/app-public/url")"
      say "HTTPS certificate SHA-256: $(cat "$app/fingerprint")"
      say "For a phone or another computer on your private network, run ~/.local/bin/dendra --connect."
      say "To unlock miner controls, read the current token with ~/.local/bin/dendra --token."
      exit 0
    fi
    sleep 1
  done
  if [ "$cron_mode" = 1 ]; then echo "The miner app did not start. Check the user crontab and run $app/dendra-miner app --installation $root for its diagnostic." >&2
  else echo "The miner app did not start. Read journalctl -u $unit." >&2; fi
  exit 1
)
