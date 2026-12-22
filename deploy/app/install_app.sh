#!/usr/bin/env bash
# Install the browser entry for this user's mainnet installation.
set -eu
here="$(cd "$(dirname "$0")" && pwd -P)"
root="${1:-$HOME/dendra-miner/dendra}"
[[ $root =~ ^/[a-zA-Z0-9._/-]+$ && -r "$root/.env" ]] || { echo "Mainnet installation unreadable." >&2; exit 1; }
bin="$HOME/.local/bin/dendra"; desk="$HOME/.local/share/applications/dendra.desktop"
icon="$HOME/.local/share/icons/hicolor/scalable/apps/dendra.svg"
mkdir -p "$(dirname "$bin")"
tmp="$(mktemp "$bin.XXXXXX")"; trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp" <<LAUNCH
#!/bin/sh
# Dendra mainnet browser launcher
root='$root'
LAUNCH
cat >> "$tmp" <<'LAUNCH'
case "${1:-}" in
 --connect)
     url="$(cat "$root/app-public/url")" || exit 1
     finger="$(cat "$root/app/fingerprint")" || exit 1
     case "$url" in https://*:47860) ;; *) exit 1 ;; esac
     case "$finger" in *[!A-F0-9]*) exit 1 ;; esac
     [ "${#finger}" -eq 64 ] || exit 1
     printf '%s\n' "On the same private network, open $url" \
       "This rig signs its own HTTPS certificate, so your browser may warn you." \
       "Open certificate details and compare every SHA-256 digit with this rig:" \
       "$finger" \
       "Ignore separators and letter case only. If you cannot verify it, stop." \
       "For controls, run ~/.local/bin/dendra --token privately on this rig." \
       "Enter it only in Unlock. Never put it in a link." \
       "A loopback address works only on the rig. After an address change, run this again." \
       "WSL 2 needs the Windows kit's LAN setup. If unreachable, open Dendra Miner from Start."
     ;;
 --token) exec cat "$root/app/access-token" ;;
 --fingerprint) exec cat "$root/app/fingerprint" ;;
 --local-url) exec cat "$root/app-public/local-url" ;;
 --url) exec cat "$root/app-public/url" ;;
 '') url="$(cat "$root/app-public/url")" || exit 1
     case "$url" in https://*:47860) exec xdg-open "$url" ;; *) exit 1 ;; esac ;;
 *) exit 2 ;;
esac
LAUNCH
chmod 755 "$tmp"; mv -fT -- "$tmp" "$bin"
if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ] || [ -f "$desk" ] || compgen -G "/usr/share/xsessions/*.desktop" >/dev/null || compgen -G "/usr/share/wayland-sessions/*.desktop" >/dev/null; then
  mkdir -p "$(dirname "$desk")" "$(dirname "$icon")"
  install -m 644 "$here/dendra.svg" "$icon"
  cat > "$desk" <<MENU
[Desktop Entry]
Type=Application
Name=Dendra
Comment=Open your mainnet miner
Exec="$bin"
Icon=dendra
Terminal=false
Categories=Network;Utility;
MENU
fi
