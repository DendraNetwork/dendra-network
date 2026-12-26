#!/usr/bin/env bash
# h-config.sh -- HiveOS runs it before h-run.sh. It turns the flight sheet's fields into the configuration
# file h-run.sh reads (CUSTOM_CONFIG_FILENAME, from h-manifest.conf), and decides nothing else:
#   CUSTOM_TEMPLATE     "Wallet and worker template": set it to %WAL% alone. The wallet is the owner address
#                       (dendra1...) of the mainnet miner: h-run.sh passes it to install.sh as --owner.
#   CUSTOM_URL          "Pool URL": optional, https only. The network-info.txt of the network to join; empty, the public
#                       network's, as deploy/install.sh names it.
#   CUSTOM_USER_CONFIG  "Extra config arguments": KEY=VALUE, one per line, from this allow-list only:
#                         YES=1             consent. Without it nothing is installed or started: h-run.sh
#                                           prints the installer's plan (install.sh --check) and waits.
#                         ROLE=judge|miner  set the judge seat explicitly. By default system memory decides.
#                         LIGHT=1           read the chain from the network's public RPC instead of running a
#                                           node on this rig (install.sh --no-node).
#                         OWNER_SIGNS=1     the flight sheet wallet owns the miner and signs offline.
#                                           The default is machine registration (OWNER_SIGNS=0).
#                         MODEL=<id>        accepted from older flight sheets. The card policy selects the model.
#                         GPUS=all          install one miner slot per NVIDIA card.
#                         SEARCH=0|1        turn the web search of the rig off or on. A wrong value here never stops
#                                           the cards: the search alone does not start.
#                         SEARCH_MACHINES=N the number of your machines behind this internet connection.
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
  local here conf tmp wallet url line k v why rc shown body back search="" machines="" search_refused="" refused="" ignored="" seen=" " yes=0 external="" wan="" role=auto light=0 owner_signs=0 model="" gpus="" policy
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
      https://*) : ;;
      # A declaration fetched over plain http would let anyone on the path name the node and the relay.
      *) refused="${refused}the Pool URL is not an https address: leave it empty, or give the network-info.txt address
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
    # The web search is judged apart: a wrong value keeps the search off, and the cards work.
    case "$k" in SEARCH|SEARCH_MACHINES)
      shown="$(printf '%s' "$v" | LC_ALL=C tr -cd ' -~' | cut -c1-40)"
      if [[ $seen == *" $k "* ]]; then search_refused="$k is given twice in the Extra config. Keep one line $k="
      elif [ "$k" = SEARCH ] && [[ $v =~ ^[01]$ ]]; then search="$v"
      elif [ "$k" = SEARCH ]; then search_refused="the Extra config reads SEARCH=\"$shown\". Wanted: SEARCH=1 (on) or SEARCH=0 (off)"
      elif [[ $v =~ ^(0|[1-9][0-9]{0,6})$ ]] && [ "$v" -le 1000000 ]; then machines="$v"
      else search_refused="SEARCH_MACHINES reads \"$shown\". Wanted: a whole number from 1 to 1000000, or 0 when it is not known. Write for example SEARCH_MACHINES=5 in the Extra config"; fi
      seen="$seen$k "; continue ;;
    esac
    case "$k" in
      YES|ROLE|LIGHT|OWNER_SIGNS|MODEL|GPUS|WAN_PORT|EXTERNAL_ADDRESS) : ;;
      *) ignored="${ignored:+$ignored,}$k"; continue ;;
    esac
    case "$seen" in *" $k "*) refused="${refused}$k is given twice in the Extra config
"; continue ;; esac
    seen="$seen$k "
    case "$v" in
      *[!A-Za-z0-9._:/@,=?%+~\[\]-]*|"")
        refused="${refused}the value of $k carries a character this package does not pass on, or is empty (one KEY=VALUE per line, no quotes, no spaces)
"; continue ;;
    esac
    case "$k=$v" in
      YES=0|YES=1) yes="$v" ;;
      ROLE=miner|ROLE=judge) role="$v" ;;
      LIGHT=0|LIGHT=1) light="$v" ;;
      WAN_PORT=*) if [[ $v =~ ^[1-9][0-9]{0,4}$ ]] && [ "$v" -ge 1024 ] && [ "$v" -le 65535 ]; then wan="$v"; else refused="${refused}invalid WAN port
"; fi ;;
      EXTERNAL_ADDRESS=*) if [[ $v =~ ^([A-Za-z0-9.-]+|\[[A-Fa-f0-9:]+\]):([1-9][0-9]{0,4})$ ]] && [ "${BASH_REMATCH[2]}" -ge 1024 ] && [ "${BASH_REMATCH[2]}" -le 65535 ]; then external="$v"; else refused="${refused}invalid external address
"; fi ;;
      OWNER_SIGNS=0|OWNER_SIGNS=1) owner_signs="$v" ;;
      OWNER_SIGNS=*) refused="${refused}OWNER_SIGNS takes 1 or 0
" ;;
      GPUS=all) gpus="$v" ;;
      GPUS=*) refused="${refused}GPUS takes all or is left unset
" ;;
      MODEL=auto) refused="${refused}Remove MODEL=auto to use the card policy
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

  if [ "$owner_signs" = 1 ] && [ -n "$wallet" ] && ! [[ $wallet =~ ^dendra1[02-9ac-hj-np-z]{38}$ ]]; then
    refused="${refused}a derived payout account cannot sign the registration: use the owner's wallet address
"
  fi

  policy="$here/lib/hardware-policy.sh"
  if [ ! -r "$policy" ]; then policy="$here/../../mainnet-miner/hardware-policy.sh"; fi
  # shellcheck source=deploy/mainnet-miner/hardware-policy.sh
  if ! source "$policy" 2>/dev/null; then
    refused="${refused}the package's hardware policy could not be read
"
  else
    # The runner compares this reading on restart. Only the signed installer selects the served models.
    local rows uuid mb class classes=""
    model=""
    # One card without a reading waits as "unread", and the others work. With no reading at all, nothing can be chosen.
    if rows="$(kit_card_memory "" partial)" && grep -Eq ' [0-9]+$' <<< "$rows"; then
      if [[ $rows == *$'\n'* ]]; then
        while read -r _ uuid mb; do
          if [ "$mb" = '?' ]; then class=unread
          else class="$(kit_model_for_mb "$mb")" || class=unsupported; fi
          classes+="$uuid:$class"$'\n'
        done <<< "$rows"
        model="$(LC_ALL=C sort <<< "${classes%$'\n'}")"
        model="${model//$'\n'/,}"
      else
        read -r _ uuid mb <<< "$rows"
        model="$(kit_model_for_mb "$mb")" || model=""
      fi
    else
      rows=""
    fi
    if [ -z "$rows" ] && [ -r "$here/lib/hive-slots.sh" ] &&
       { [ "$owner_signs" = 1 ] || (source "$here/lib/hive-slots.sh" && [ -n "$(hive_mainnet_dir)" ]); }; then
      model=unread
      printf '[dendra] Card memory is unread. The signed kit will check the card budget.\n'
    elif [ -z "$model" ]; then
      refused="${refused}the NVIDIA cards could not be matched to a model. Check their memory with nvidia-smi.
"
    fi
  fi
  [ -n "$ignored" ] && printf '[dendra] Extra config ignored (not in the allow-list YES, ROLE, LIGHT, OWNER_SIGNS, MODEL, GPUS, WAN_PORT, EXTERNAL_ADDRESS, SEARCH_MACHINES, SEARCH=0|1): %s\n' "$ignored"
  [ -n "$search_refused" ] && printf '[dendra] The web search will not start: %s. The miner is not concerned.\n' "$search_refused"
  # The file is built in memory, written once, and read back before it is reported as written. A write that
  # fails -- a full disk, a read-only directory -- leaves no usable configuration behind: never the previous
  # one, whose YES=1 h-run.sh would apply to a flight sheet that may no longer say so, and never an empty one
  # announced as written.
  body="$(printf '# Written by h-config.sh from the flight sheet. Read by h-run.sh, never sourced.\nWALLET=%s\nCONFIG_URL=%s\nYES=%s\nROLE=%s\nLIGHT=%s\nOWNER_SIGNS=%s\nMODEL=%s\nGPUS=%s\nWAN_PORT=%s\nEXTERNAL_ADDRESS=%s\nIGNORED=%s\nSEARCH=%s\nSEARCH_MACHINES=%s\nSEARCH_REFUSED=%s\n' "$wallet" "$url" "$yes" "$role" "$light" "$owner_signs" "$model" "$gpus" "$wan" "$external" "$ignored" "$search" "$machines" "$search_refused"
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
    if [ "$owner_signs" = 1 ]; then
      printf '[dendra] the wallet %s signs offline, holds the stake and receives the pay. Check the address before YES=1.\n' "$wallet"
    else
      printf '[dendra] this address receives the miner'"'"'s pay once its stake is held; the rig'"'"'s own key registers it: check %s before YES=1.\n' "$wallet"
    fi
  fi
  _dendra_hive_keys "$here" "$owner_signs" "$gpus"
  return 0
}

# _dendra_hive_keys <package dir> <owner signs> <gpu mode> -- show the backup paths when the flight sheet is applied.
# A reflash erases the rig's key and passphrase. The package carries the restore tool and a copy of the
# archive kept off the rig can restore both. Resolve the configuration home as backup-keys.sh does.
_dendra_hive_keys()(
  local cfgh kt pend
  if [ -n "${XDG_CONFIG_HOME:-}" ]; then cfgh="$XDG_CONFIG_HOME/dendra"
  elif [ "${EUID:-}" = 0 ]; then cfgh="$(getent passwd 0 2>/dev/null | cut -d: -f6)"; case "$cfgh" in /*) cfgh="$cfgh/.config/dendra" ;; *) cfgh="" ;; esac
  elif [ -n "${HOME:-}" ]; then cfgh="$HOME/.config/dendra"
  else cfgh=""; fi
  kt="$1/lib/backup-keys.sh"
  if [ "$2" = 1 ]; then
    echo "[dendra] keys: the wallet owns the miner. Back up the rig's operator key so it can keep operating the same miner after a reflash."
  else
    echo "[dendra] keys: the rig registers with its own key. Back it up to keep control of the miner and its stake after a reflash."
  fi
  if [ ! -r "$kt" ]; then
    echo "[dendra] keys: this package does not carry lib/backup-keys.sh: take deploy/shared/backup-keys.sh from the source of the release this package names (DENDRA_REF in h-manifest.conf) to back the keys up or restore them."
    kt="backup-keys.sh"
  fi
  if [ -z "$cfgh" ]; then
    echo "[dendra] keys: the home of this account cannot be read (HOME, or getent passwd 0 for root): where the backups are is unknown."
    return 0
  fi
  pend="$cfgh/restore-pending"
  if . "$1/lib/hive-slots.sh"; then
    hive_backup_hint "$kt" "${DENDRA_BACKUP_DIR:-$cfgh/backups}" "$3"
  fi
  # The HOME of the account as well, when it is another directory: h-run.sh refuses on either.
  for pend in "$pend" "${HOME:-}/.config/dendra/restore-pending"; do
    case "$pend" in /*) : ;; *) continue ;; esac
    if [ -e "$pend" ]; then
      echo "[dendra] keys: a restore is pending ($pend): nothing is installed until it is finished, or that file is removed."
      break
    fi
  done
)

_dendra_hive_config
_dendra_hc_rc=$?
unset -f _dendra_hive_config _dendra_hive_payable _dendra_hive_keys kit_card_model kit_card_vram kit_model_for_vram kit_ram_mb kit_judge_seat kit_judge_cpus
return "$_dendra_hc_rc" 2>/dev/null || exit "$_dendra_hc_rc"
