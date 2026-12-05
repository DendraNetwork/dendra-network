#!/usr/bin/env bash
# install_app.sh -- put the Dendra application in this user's applications menu (Linux).
#
# What it writes, and nothing else (all under $HOME, no root needed):
#   ~/.local/bin/dendra-testnet                          a two-line launcher for deploy/testnet-app/dendra_app.py
#   ~/.local/share/applications/dendra-testnet.desktop   the menu entry
#   ~/.local/share/icons/hicolor/scalable/apps/dendra-testnet.svg
# The user opens this application in the default browser.
#
# Usage:  bash deploy/testnet-app/install_app.sh            # install or update the entry
#         bash deploy/testnet-app/install_app.sh --remove   # remove the three files
set -u
HERE="$(cd "$(dirname "$0")" && pwd)"
BIN="$HOME/.local/bin/dendra-testnet"
DESK="$HOME/.local/share/applications/dendra-testnet.desktop"
ICON="$HOME/.local/share/icons/hicolor/scalable/apps/dendra-testnet.svg"

if [ "${1:-}" = "--remove" ]; then
  rm -f "$BIN" "$DESK" "$ICON"
  echo "[app] removed the launcher, the menu entry and the icon."
  exit 0
fi
command -v python3 >/dev/null 2>&1 || { echo "[app] refused: python3 is required."; exit 2; }
[ -f "$HERE/dendra_app.py" ] || { echo "[app] refused: $HERE/dendra_app.py is missing."; exit 2; }

mkdir -p "$(dirname "$BIN")" "$(dirname "$DESK")" "$(dirname "$ICON")"
# The launcher names the application by its absolute path in this clone: moving the clone means
# running this script again, which it says rather than pointing at a file that is gone.
cat > "$BIN" <<EOF
#!/bin/sh
exec python3 "$HERE/dendra_app.py" "\$@"
EOF
chmod 755 "$BIN"
cp "$HERE/dendra.svg" "$ICON"
cat > "$DESK" <<EOF
[Desktop Entry]
Type=Application
Name=Dendra Testnet
Comment=Run and watch your Dendra miner
Exec=$BIN
Icon=dendra-testnet
Terminal=false
Categories=Network;Utility;
EOF
chmod 644 "$DESK"
command -v update-desktop-database >/dev/null 2>&1 && update-desktop-database "$(dirname "$DESK")" >/dev/null 2>&1
echo "[app] Dendra is in your applications menu (launcher: $BIN)."
