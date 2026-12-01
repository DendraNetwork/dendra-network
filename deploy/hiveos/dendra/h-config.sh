#!/usr/bin/env bash
# h-config.sh -- HiveOS runs it before h-run.sh. It turns the flight sheet's fields into the configuration
# file h-run.sh reads (CUSTOM_CONFIG_FILENAME, from h-manifest.conf), and decides nothing else:
#   CUSTOM_TEMPLATE     "Wallet and worker template": set it to %WAL% alone. The wallet is the owner address
#                       (dendra1...) of the mainnet miner: h-run.sh passes it to install.sh as --owner.
#   CUSTOM_URL          "Pool URL": optional. The network-info.txt of the network to join; empty, the public
#                       network's, as deploy/install.sh names it.
#   CUSTOM_USER_CONFIG  "Extra config arguments": KEY=VALUE, one per line, from this allow-list only:
#                         YES=1             consent. Without it nothing is installed or started: h-run.sh
#                                           prints the installer's plan (install.sh --check) and waits.
#                         ROLE=judge|miner  judge by default (install.sh --judge); ROLE=miner declines the
#                                           judge seat (install.sh --miner). A rig without a usable NVIDIA card
#                                           mines nothing: install.sh applies deploy/hw_probe.sh --role.
#                         LIGHT=1           read the chain from the network's public RPC instead of running a
#                                           node on this rig (install.sh --no-node).
#                         MODEL=<id>        the served model id (install.sh --model), text-8gb by default: one
#                                           id of letters, digits and . _ : / - (the rule of deploy/install.sh),
#                                           never auto.
#                       The owner address is printed below and by h-run.sh before anything starts: check it
#                       before YES=1.
# A key outside the allow-list is ignored, and named. A value outside its allowed set, and any value that
# carries a quote, a dollar sign, a backquote, a space or any other character outside letters, digits and
# . _ : / @ , = ? % + ~ - is refused, never cleaned up: the refusal is written into the file, and h-run.sh
# then starts nothing and says why.
# The payout address is checked with the miner's own rule (final_season_address.py::payable_address, shipped
# in this package's lib/ from the release it was built from): an address one character off is refused here,
# before anything is installed. A refused wallet is printed only when it starts with dendra1 (a checksum error
# is worth seeing); anything else -- a recovery phrase, a private key in whatever encoding -- is refused
# without being printed or written.
# The configuration is read back before it is reported as written; when it cannot be written, the previous one
# is overwritten with a refusal or removed, never left for h-run.sh to apply.
# HiveOS sources this file: it returns, it never exits, and it leaves no setting of its own behind.

_dendra_hive_payable(){ # <lib dir> <address> -> 0 payable | 1 refused | 3 not verifiable; the reason on stdout
  [ -r "$1/final_season_address.py" ] || { echo "the address check is not in this package ($1)"; return 3; }
  command -v python3 >/dev/null 2>&1 || { echo "python3 is required to verify the address checksum, and this rig has none"; return 3; }
  python3 -I -c '
import sys
sys.path.insert(0, sys.argv[1])
try:
    from final_season_address import payable_address
except Exception as e:
    print("the address check could not be loaded: " + type(e).__name__)
    sys.exit(3)
why = payable_address(sys.argv[2])
print(why)
sys.exit(1 if why else 0)' "$1" "$2" 2>/dev/null
}

_dendra_hive_config(){
  local here conf tmp wallet url line k v why rc shown body back refused="" ignored="" seen=" " yes=0 role=judge light=0 model=text-8gb
  here="$(cd "$(dirname "${BASH_SOURCE[0]}")" 2>/dev/null && pwd)"
  conf="${DENDRA_HIVE_CONF:-${CUSTOM_CONFIG_FILENAME:-$here/dendra.conf}}"
  wallet="${CUSTOM_TEMPLATE:-}"
  url="${CUSTOM_URL:-}"

  # the payout address -- required, checked, and never echoed when it looks like a secret
  if [ -z "$wallet" ]; then
    refused="${refused}the flight sheet names no wallet: set the wallet to your payout address (dendra1...) and the template to %WAL%
"
  else
    case "$wallet" in
      *[[:space:]]*)
        refused="${refused}the wallet holds several words: it looks like a recovery phrase, which never belongs in a flight sheet (its value is not printed); if it is real, treat it as exposed
"; wallet="" ;;
    esac
  fi
  if [ -n "$wallet" ] && printf '%s\n' "$wallet" | grep -Eqx '(0x)?[0-9A-Fa-f]{64}'; then
    refused="${refused}the wallet looks like a private key, which never belongs in a flight sheet (its value is not printed); if it is real, treat it as exposed
"; wallet=""
  fi
  if [ -n "$wallet" ]; then
    case "$wallet" in
      *[!A-Za-z0-9]*)
        refused="${refused}the wallet holds characters no address has: set the template to %WAL% alone, with no worker name (its value is not printed)
"; wallet="" ;;
    esac
  fi
  if [ -n "$wallet" ]; then
    why="$(_dendra_hive_payable "$here/lib" "$wallet")"; rc=$?
    # The value is shown only when it is meant as an address (dendra1...): a checksum error is then worth
    # seeing. Anything else -- a private key in another encoding, words run together -- is never printed.
    case "$wallet" in
      dendra1*|DENDRA1*) shown="the wallet $wallet" ;;
      *) shown="the wallet (its value is not printed: it does not start with dendra1)" ;;
    esac
    case "$rc" in
      0) wallet="$(printf '%s' "$wallet" | tr 'A-Z' 'a-z')" ;;
      1) refused="${refused}$shown is not a payable address: ${why:-refused}
"; wallet="" ;;
      *) refused="${refused}the wallet cannot be verified on this rig: ${why:-unknown}
"; wallet="" ;;
    esac
  fi

  # the network -- optional
  if [ -n "$url" ]; then
    case "$url" in
      *[!A-Za-z0-9._:/@,=?%+~-]*)
        refused="${refused}the Pool URL holds a character this package does not pass on (a quote, a dollar sign, a space...): leave it empty, or give the network-info.txt address
"; url="" ;;
      http://*|https://*) : ;;
      *) refused="${refused}the Pool URL is not an http(s) address: leave it empty, or give the network-info.txt address
"; url="" ;;
    esac
  fi

  # the extra config -- an allow-list, one KEY=VALUE per line
  while IFS= read -r line || [ -n "$line" ]; do
    # A line ending typed in a browser may carry a carriage return: it ends the line, it is not a value.
    line="${line%[[:cntrl:]]}"
    case "$line" in ""|"#"*) continue ;; esac
    case "$line" in
      *=*) k="${line%%=*}"; v="${line#*=}" ;;
      *) refused="${refused}an Extra config line is not KEY=VALUE (one per line)
"; continue ;;
    esac
    case "$k" in
      ""|[0-9]*|*[!A-Za-z0-9_]*) refused="${refused}an Extra config line does not start with a NAME= (one KEY=VALUE per line)
"; continue ;;
    esac
    case "$k" in
      YES|ROLE|LIGHT|MODEL) : ;;
      *) ignored="${ignored:+$ignored,}$k"; continue ;;
    esac
    case "$seen" in *" $k "*) refused="${refused}$k is given twice in the Extra config
"; continue ;; esac
    seen="$seen$k "
    case "$v" in
      *[!A-Za-z0-9._:/@,=?%+~-]*|"")
        refused="${refused}the value of $k carries a character this package does not pass on, or is empty (one KEY=VALUE per line, no quotes, no spaces)
"; continue ;;
    esac
    case "$k=$v" in
      YES=0|YES=1) yes="$v" ;;
      ROLE=miner|ROLE=judge) role="$v" ;;
      LIGHT=0|LIGHT=1) light="$v" ;;
      MODEL=auto) refused="${refused}MODEL auto is refused: the Go miner needs the served model named
" ;;
      MODEL=*) if [[ $v =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$ ]]; then model="$v"
               else refused="${refused}MODEL takes one model id (letters, digits and . _ : / -), not $v
"; fi ;;
      YES=*) refused="${refused}YES takes 1 (consent) or 0, not $v
" ;;
      ROLE=*) refused="${refused}ROLE takes miner or judge, not $v
" ;;
      LIGHT=*) refused="${refused}LIGHT takes 1 or 0, not $v
" ;;
    esac
  done <<< "${CUSTOM_USER_CONFIG:-}"

  [ -n "$ignored" ] && printf '[dendra] Extra config ignored (not in the allow-list YES, ROLE, LIGHT, MODEL): %s\n' "$ignored"
  # The file is built in memory, written once, and read back before it is reported as written. A write that
  # fails -- a full disk, a read-only directory -- leaves no usable configuration behind: never the previous
  # one, whose YES=1 h-run.sh would apply to a flight sheet that may no longer say so, and never an empty one
  # announced as written.
  body="$(printf '# Written by h-config.sh from the flight sheet. Read by h-run.sh, never sourced.\nWALLET=%s\nCONFIG_URL=%s\nYES=%s\nROLE=%s\nLIGHT=%s\nMODEL=%s\nIGNORED=%s\n' "$wallet" "$url" "$yes" "$role" "$light" "$model" "$ignored"
          printf '%s' "$refused" | while IFS= read -r line; do [ -n "$line" ] && printf 'REFUSED=%s\n' "$line"; done
          printf 'x')"
  body="${body%x}"
  mkdir -p "$(dirname "$conf")" 2>/dev/null
  tmp="$conf.tmp.$$"
  back=""
  if printf '%s' "$body" > "$tmp" 2>/dev/null && mv -f "$tmp" "$conf" 2>/dev/null; then
    back="$(cat "$conf" 2>/dev/null; printf 'x')"
  fi
  if [ "$back" != "${body}x" ]; then
    rm -f "$tmp" 2>/dev/null
    line="the flight sheet could not be written to this file: restart the miner once the cause is fixed"
    # Overwritten in place first (a read-only directory may hold a writable file), removed otherwise.
    printf 'REFUSED=%s\n' "$line" > "$conf" 2>/dev/null
    [ "$(cat "$conf" 2>/dev/null)" = "REFUSED=$line" ] || rm -f "$conf" 2>/dev/null
    if [ -e "$conf" ] && ! grep -q '^REFUSED=' "$conf" 2>/dev/null; then
      printf '[dendra] refused: the configuration could not be written to %s, and the previous one could not be removed: h-run.sh would apply it. Remove it by hand.\n' "$conf"
    else
      printf '[dendra] refused: the configuration could not be written to %s: nothing is started until it can be.\n' "$conf"
    fi
    return 1
  fi
  if [ -n "$refused" ]; then
    printf '%s' "$refused" | while IFS= read -r line; do [ -n "$line" ] && printf '[dendra] refused: %s\n' "$line"; done
  else
    printf '[dendra] configuration written: role %s, light %s, consent %s, model %s, owner address %s\n' "$role" "$light" "$yes" "$model" "$wallet"
    printf '[dendra] this address receives the miner'"'"'s pay once its stake is held; the rig'"'"'s own key registers it: check %s before YES=1.\n' "$wallet"
  fi
  _dendra_hive_keys "$here"
  return 0
}

# _dendra_hive_keys <package dir> -- where the miner's keys and their backup are, every time the flight sheet
# is applied. The rig's identity is its key: the chain derives the miner id from the key's address
# (chain/x/jobs/types/miner_id.go::DeriveMinerID), so the same key keeps the same address and identity,
# and a lost key loses them. The key and the keyring passphrase sit on the system drive, which a reflash
# rewrites; the archive of backup-keys.sh is what survives, once it is copied off the rig. The tool is the
# package's own copy (lib/, put there by build.sh): after a reflash there is no clone to take it from.
# The configuration home is resolved as backup-keys.sh resolves it: root's from the password database.
_dendra_hive_keys(){
  local cfgh bdir kt last pend
  if [ -n "${XDG_CONFIG_HOME:-}" ]; then cfgh="$XDG_CONFIG_HOME/dendra"
  elif [ "${EUID:-}" = 0 ]; then cfgh="$(getent passwd 0 2>/dev/null | cut -d: -f6)"; case "$cfgh" in /*) cfgh="$cfgh/.config/dendra" ;; *) cfgh="" ;; esac
  elif [ -n "${HOME:-}" ]; then cfgh="$HOME/.config/dendra"
  else cfgh=""; fi
  kt="$1/lib/backup-keys.sh"
  echo "[dendra] keys: the miner identity is its key: same key, same address, same identity. A lost key is a lost identity: its stake, and the season points it would go on earning."
  if [ ! -r "$kt" ]; then
    echo "[dendra] keys: this package does not carry lib/backup-keys.sh: take deploy/testnet-miner/backup-keys.sh from the source of the release this package names (DENDRA_REF in h-manifest.conf) to back the keys up or restore them."
    kt="backup-keys.sh"
  fi
  if [ -z "$cfgh" ]; then
    echo "[dendra] keys: the home of this account cannot be read (HOME, or getent passwd 0 for root): where the backups are is unknown."
    return 0
  fi
  bdir="${DENDRA_BACKUP_DIR:-$cfgh/backups}"
  pend="$cfgh/restore-pending"
  last="$(ls -1t "$bdir"/dendra-keys-*.dkb 2>/dev/null | head -n 1)"
  if [ -n "$last" ]; then
    echo "[dendra] keys: latest encrypted backup on this rig: $last"
  else
    echo "[dendra] keys: no backup in $bdir yet. Once the miner runs, make one: bash $kt backup --network mainnet"
  fi
  echo "[dendra] keys: a reflash rewrites the system drive, $bdir and the keys included: keep a copy of the archive off the rig. After a reflash, restore it before YES=1: bash $kt restore <archive> --network mainnet"
  # The HOME of the account as well, when it is another directory: h-run.sh refuses on either.
  for pend in "$pend" "${HOME:-}/.config/dendra/restore-pending"; do
    case "$pend" in /*) : ;; *) continue ;; esac
    if [ -e "$pend" ]; then
      echo "[dendra] keys: a restore is pending ($pend): nothing is installed until it is finished, or that file is removed."
      break
    fi
  done
}

_dendra_hive_config
_dendra_hc_rc=$?
unset -f _dendra_hive_config _dendra_hive_payable _dendra_hive_keys
return "$_dendra_hc_rc" 2>/dev/null || exit "$_dendra_hc_rc"
