#!/usr/bin/env bash
# install.sh -- installs dendra-judge-weights, the signer of the judges' weight lists, on the mainnet host as a systemd
# service beside the node, and a timer that checks every hour, against another node, the last boundary it paid.
#
# Run it as root on the host, after `dendra_host.sh` has set the node up (its genesis and app.toml are read here) and
# after `host.sh install-services` (dendra/ops/keys) has written the service key. Like dendra_host.sh, it shows its
# plan and changes nothing unless --yes is given (exit 3 then), refuses before writing anything when an input is wrong,
# and changes nothing on a second run with the same inputs. `check` reads everything again and has the installed binary
# compute a plan with the key, in the signer's own sandbox: the node answers, the key is the genesis's signer, the
# chain is the genesis's.
#
# What it writes:
#   /usr/local/lib/dendra-judge-weights/dendra-judge-weights      the binary built by build.sh, checked against the
#                                                                 .sha256 written next to it
#   /etc/systemd/system/dendra-judge-weights.service              `run`: watches the node, signs and posts each list
#   /etc/systemd/system/dendra-judge-weights-verify.service       `verify --latest` against --verify-rpc, no key
#   /etc/systemd/system/dendra-judge-weights-verify.timer         hourly
#   /etc/dendra-judge-weights/install.conf                        what `check` reads back: the key's path, the verify
#                                                                 node, the binary's SHA-256
#
# The signer runs as no account of its own (DynamicUser): nothing on the host can read as it, and it can read neither
# the key folder nor the node's. systemd hands it a copy of the key in a folder only it reads (LoadCredential); the key
# itself stays root's, mode 0600, where the ceremony wrote it, and is never written here. It reaches the loopback
# only: the node's RPC on 127.0.0.1:26657 (on one machine, the RPC gate in front of the access node; rpc-gate/allowed.go
# passes every method it calls). The chain id is the genesis's, the gas price the node's own minimum from its
# app.toml, and the key may not lie in the node's folder or in the host tool's (--forbid, checked again by the service).
#
# Usage:
#   install.sh apply  --binary FILE --verify-rpc URL|none [--key FILE] [--yes]
#   install.sh check
#   install.sh remove [--yes]
# --verify-rpc: the RPC of a node this machine does not run (http or https; never the loopback), or `none` for no
#   periodic verify until there is one. --key: default /etc/dendra-service-keys/judge-weights-signer.secp256k1.hex.
# Exit: 0 done (or nothing to change), 1 refused or a check failed, 2 usage, 3 plan shown, nothing changed.
set -euo pipefail

DESTDIR=""
ROOT_UID=0
UNIT_DIR=/etc/systemd/system
LIB_DIR=/usr/local/lib/dendra-judge-weights
BIN="$LIB_DIR/dendra-judge-weights"
CONF_DIR=/etc/dendra-judge-weights
CONF="$CONF_DIR/install.conf"
NODE_HOME=/srv/dendra/node/home
FORBID=(/srv/dendra /etc/dendra-host)
NODE_RPC=http://127.0.0.1:26657
DEFAULT_KEY=/etc/dendra-service-keys/judge-weights-signer.secp256k1.hex
CRED=judge-weights-key
SVC=dendra-judge-weights.service
VSVC=dendra-judge-weights-verify.service
VTMR=dendra-judge-weights-verify.timer
PROBE=dendra-judge-weights-check
STAGE=""
# A path written into a unit: absolute, and no character systemd reads as a specifier (%), a quote or a separator.
PATH_RE='^/[A-Za-z0-9._/-]+$'

# The sandbox of both services, written into each unit between "# sandbox" lines and passed, property by property, to
# the probe of `check`, so the probe runs where the service runs.
SANDBOX=(
  DynamicUser=yes
  NoNewPrivileges=yes
  ProtectSystem=strict
  ProtectHome=yes
  PrivateTmp=yes
  PrivateDevices=yes
  ProtectKernelTunables=yes
  ProtectKernelModules=yes
  ProtectKernelLogs=yes
  ProtectControlGroups=yes
  ProtectClock=yes
  ProtectHostname=yes
  ProtectProc=invisible
  ProcSubset=pid
  RestrictNamespaces=yes
  RestrictRealtime=yes
  RestrictSUIDSGID=yes
  LockPersonality=yes
  MemoryDenyWriteExecute=yes
  "RestrictAddressFamilies=AF_INET AF_INET6"
  SystemCallArchitectures=native
  SystemCallFilter=@system-service
  SystemCallFilter=~@privileged
  SystemCallErrorNumber=EPERM
  CapabilityBoundingSet=
  AmbientCapabilities=
  UMask=0077
  MemoryMax=256M
  TasksMax=64
)
# The signer only: 127.0.0.1, where the node's RPC is (NODE_RPC), nothing else, and no port of its own to listen on.
NET_LOOPBACK=(IPAddressDeny=any IPAddressAllow=127.0.0.1 SocketBindDeny=any)

say(){ printf '%s\n' "$*"; }
# A refusal may quote an input (a path, a URL, a genesis value): its control characters are shown as ? in root's terminal.
refuse(){ local m="$*"; printf 'refused: %s\n' "${m//[$'\001'-$'\037'$'\177']/?}" >&2; exit 1; }
usage(){ sed -n '/^# Usage:/,/^# Exit:/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2; exit 2; }
sd(){ systemctl "$@"; }

need_root(){ [ "$(id -u)" = "$ROOT_UID" ] || refuse "run as root: the units, the binary and the key's checks are root's"; }

# --- inputs: every one is read and checked before anything is written ----------------------------------------------
# node_inputs: CHAIN_ID and SIGNER from the genesis, GAS from app.toml (the node's own minimum gas price, udndr).
node_inputs(){
  local g="$DESTDIR$NODE_HOME/config/genesis.json" a="$DESTDIR$NODE_HOME/config/app.toml" r
  [ -f "$g" ] || refuse "no genesis at $NODE_HOME/config/genesis.json: the node step of dendra_host.sh comes first"
  r="$(python3 -I - "$g" <<'PY'
import json, re, sys
def once(pairs):
    d = {}
    for k, v in pairs:
        if k in d:
            raise ValueError("the key %s is given twice" % k)
        d[k] = v
    return d
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        g = json.load(f, object_pairs_hook=once)
    cid = g["chain_id"]
    sig = g["app_state"]["jobs"]["params"]["judge_weights_signer"]
    if not isinstance(cid, str) or not isinstance(sig, str):
        raise ValueError("chain_id or judge_weights_signer is not a string")
    # Checked here as well as below: a value with a space would otherwise be split by `read` into the next field.
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,47}", cid) or not re.fullmatch(r"dendra1[02-9ac-hj-np-z]{38,58}", sig):
        raise ValueError("chain_id %r or judge_weights_signer %r is not a plain value" % (cid[:60], sig[:80]))
except (OSError, ValueError, KeyError, TypeError) as e:
    print("?", "?", str(e).replace("\n", " ")[:200])
    sys.exit(0)
print(cid or "?", sig or "?")
PY
)" || refuse "the genesis could not be read (python3)"
  read -r CHAIN_ID SIGNER _ <<<"$r"
  [[ "$CHAIN_ID" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,47}$ ]] || refuse "the genesis's chain_id is unreadable or not a plain chain id: $r"
  [[ "$SIGNER" =~ ^dendra1[02-9ac-hj-np-z]{38,58}$ ]] || refuse "the genesis names no judges' weight signer (app_state.jobs.params.judge_weights_signer): $r"
  [ -f "$a" ] || refuse "no app.toml at $NODE_HOME/config/app.toml"
  r="$(python3 -I - "$a" <<'PY'
import sys, tomllib
try:
    with open(sys.argv[1], "rb") as f:
        v = tomllib.load(f).get("minimum-gas-prices")
except (OSError, tomllib.TOMLDecodeError) as e:
    print("?", str(e).replace("\n", " ")[:200]); sys.exit(0)
print(v if isinstance(v, str) and v else "?")
PY
)" || refuse "app.toml could not be read (python3)"
  [[ "$r" =~ ^([0-9]+(\.[0-9]+)?)udndr$ ]] || refuse "the node's minimum-gas-prices is '$r': a single gas price in udndr is wanted, the one dendra_host.sh checks"
  GAS="${BASH_REMATCH[1]}"
  awk -v g="$GAS" 'BEGIN { exit !(g + 0 > 0) }' || refuse "the node's minimum gas price is zero: the signer would pay nothing and be refused by other nodes"
}

# key_input <path>: KEYR, the key's real path, once every test passed.
key_input(){
  local k="$1" rp m u d
  [[ "$k" =~ $PATH_RE ]] || refuse "the key path '$k' is not absolute or holds a character systemd would read (only letters, digits, . _ - /)"
  rp="$(realpath -e -- "$DESTDIR$k" 2>/dev/null)" || refuse "no key at $k: host.sh install-services writes it"
  [ -z "$DESTDIR" ] || { case "$rp" in "$DESTDIR"/*) rp="${rp#"$DESTDIR"}" ;; *) refuse "the key $k leads out of the root" ;; esac; }
  [[ "$rp" =~ $PATH_RE ]] || refuse "the key $k leads to '$rp', a path systemd would read otherwise"
  local f fr
  for f in "${FORBID[@]}"; do
    # Each forbidden folder as written and as it resolves: /srv/dendra may itself be a link.
    fr="$(realpath -m -- "$DESTDIR$f")"; [ -z "$DESTDIR" ] || fr="${fr#"$DESTDIR"}"
    for d in "$f" "$fr"; do
      case "$rp/" in "$d"/*) refuse "the key $k lies in $f (as $rp): a key is never kept in the node's folder or the host tool's" ;; esac # SAB:key-forbid
      case "$k/" in "$d"/*) refuse "the key $k lies in $f: a key is never kept in the node's folder or the host tool's" ;; esac
    done
  done
  [ -f "$DESTDIR$rp" ] || refuse "the key $k is not a regular file"
  m="$(stat -c %a "$DESTDIR$rp")"; u="$(stat -c %u "$DESTDIR$rp")"
  [ "$u" = "$ROOT_UID" ] || refuse "the key $k belongs to uid $u, not root"
  [ $((8#$m & 8#077)) = 0 ] || refuse "the key $k has mode $m: no right for its group or the others (chmod 600)" # SAB:key-mode
  d="$(dirname "$DESTDIR$rp")"; m="$(stat -c %a "$d")"; u="$(stat -c %u "$d")"
  [ "$u" = "$ROOT_UID" ] && [ $((8#$m & 8#077)) = 0 ] || refuse "the key's folder $(dirname "$rp") is open (owner $u, mode $m): root's, mode 700"
  # Every folder above it root's and writable by root only: else another account could swap the key's folder.
  d="$(dirname "$rp")"
  while [ "$d" != / ]; do
    d="$(dirname "$d")"
    m="$(stat -c %a "$DESTDIR$d")"; u="$(stat -c %u "$DESTDIR$d")"
    [ "$u" = "$ROOT_UID" ] && [ $((8#$m & 8#022)) = 0 ] || refuse "the folder $d above the key is not root's alone (owner $u, mode $m)" # SAB:key-parents
  done
  [ "$(wc -l < "$DESTDIR$rp")" -le 1 ] && [ "$(wc -c < "$DESTDIR$rp")" -le 65 ] && grep -qxE '[0-9a-f]{64}' "$DESTDIR$rp" \
    || refuse "the key $k is not one line of 64 lowercase hexadecimal digits"
  KEYR="$rp"
}

# verify_input <url|none>: VERIFY_RPC.
verify_input(){
  local v="$1" host
  [ -n "$v" ] || refuse "--verify-rpc is needed: the RPC of a node this machine does not run, or none"
  if [ "$v" = none ]; then VERIFY_RPC=none; return; fi
  [[ "$v" =~ ^https?://(([A-Za-z0-9-]+\.)*[A-Za-z0-9-]+)(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$ ]] \
    || refuse "--verify-rpc '$v' is not an http(s) address with a host name or an IPv4 address (no quote, space or %)"
  host="${BASH_REMATCH[1],,}"
  case "$host" in localhost|*.localhost|0|0.*|127.*|localhost.localdomain) refuse "--verify-rpc '$v' is this machine: the verify reads another node" ;; esac # SAB:verify-loopback
  # A name with no dot is a local one (ip6-localhost, the machine's own name, 2130706433 read as an address); this
  # machine's names, and a name that resolves here to the loopback, are this machine too.
  [[ "$host" == *.* ]] || refuse "--verify-rpc '$v': '$host' has no dot, a local name or a number, not another node's address"
  local self
  for self in "$(hostname 2>/dev/null)" "$(hostname -f 2>/dev/null)"; do
    [ -n "$self" ] && [ "$host" = "${self,,}" ] && refuse "--verify-rpc '$v' is this machine's own name: the verify reads another node"
  done
  if command -v getent >/dev/null 2>&1 && getent ahosts "$host" 2>/dev/null | awk '{ print $1 }' | grep -E '^(127\.|0\.|::1$|::ffff:127\.)' >/dev/null; then
    refuse "--verify-rpc '$v': $host resolves here to the loopback, this machine"
  fi
  VERIFY_RPC="$v"
}

# binary_input <file> <stage>: BIN_SRC and BIN_SHA. The binary handed over is copied once into the stage, and every
# test and the install read that copy: a file rewritten in place after its check is not the one installed.
binary_input(){
  local b="$1" c="$2/dendra-judge-weights.handed" want
  [ -f "$b" ] || refuse "no binary at $b: build.sh makes it on the PC"
  [ -f "$b.sha256" ] || refuse "no $b.sha256: build.sh writes it next to the binary, and it is copied with it"
  want="$(awk 'NR == 1 { print $1 }' "$b.sha256")"
  [[ "$want" =~ ^[0-9a-f]{64}$ ]] || refuse "$b.sha256 holds no SHA-256"
  cp -- "$b" "$c" || refuse "the binary $b could not be copied"
  [ "$(head -c 4 "$c" | od -An -c | tr -d ' \n')" = '177ELF' ] || refuse "$b is not an ELF binary"
  BIN_SHA="$(sha256sum < "$c" | cut -d' ' -f1)" # SAB:binary-copy
  [ "$BIN_SHA" = "$want" ] || refuse "$b does not have the SHA-256 written next to it ($BIN_SHA, not $want): copy both again"
  BIN_SRC="$c"
}

# --- units ----------------------------------------------------------------------------------------------------------
sandbox_block(){ say "# sandbox"; printf '%s\n' "$@"; say "# end sandbox"; }

# render_signer <binary path>
render_signer(){
  local f fb=""
  for f in "${FORBID[@]}"; do fb="$fb --forbid $f"; done
  cat <<UNIT
# Written by deploy/dendra-judge-weights/install.sh; \`install.sh check\` compares it with what it renders.
[Unit]
Description=Dendra judges' weight lists: signs and posts each one (dendra-judge-weights run)
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=exec
ExecStart=$1 run --key %d/$CRED --chain-id $CHAIN_ID --rpc $NODE_RPC --gas-price $GAS$fb
LoadCredential=$CRED:$KEYR
Restart=always
RestartSec=30
UNIT
  sandbox_block "${SANDBOX[@]}" "${NET_LOOPBACK[@]}"
  cat <<UNIT

[Install]
WantedBy=multi-user.target
UNIT
}

# render_verify <binary path>
render_verify(){
  cat <<UNIT
# Written by deploy/dendra-judge-weights/install.sh; started by $VTMR.
[Unit]
Description=Dendra judges' weight lists: checks the last boundary against another node (dendra-judge-weights verify)
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=$1 verify --latest --rpc $VERIFY_RPC
TimeoutStartSec=10min
UNIT
  sandbox_block "${SANDBOX[@]}"
}

render_timer(){
  cat <<UNIT
# Written by deploy/dendra-judge-weights/install.sh.
[Unit]
Description=Dendra judges' weight lists: the hourly check against another node

[Timer]
OnCalendar=hourly
RandomizedDelaySec=10min
Persistent=yes
Unit=$VSVC

[Install]
WantedBy=timers.target
UNIT
}

render_conf(){ printf 'key=%s\nverify_rpc=%s\nbinary_sha256=%s\n' "$KEYR" "$VERIFY_RPC" "$BIN_SHA"; }

# stage <dir>: the units as they will be installed in <dir>/units, and in <dir>/check the same units naming the staged
# binary, which systemd-analyze verify reads (it wants the command of ExecStart to exist).
stage(){
  local t="$1"
  mkdir -p "$t/units" "$t/check"
  cp "$BIN_SRC" "$t/check/dendra-judge-weights" && chmod 755 "$t/check/dendra-judge-weights"
  render_signer "$BIN" > "$t/units/$SVC"
  render_signer "$t/check/dendra-judge-weights" > "$t/check/$SVC"
  if [ "$VERIFY_RPC" != none ]; then
    render_verify "$BIN" > "$t/units/$VSVC"; render_timer > "$t/units/$VTMR"
    render_verify "$t/check/dendra-judge-weights" > "$t/check/$VSVC"; render_timer > "$t/check/$VTMR"
  fi
  render_conf > "$t/install.conf"
}
# analyze <dir>: systemd-analyze verify on the staged units. It exits 0 on a setting it cannot parse and only says so,
# so any line it writes about one of these units refuses too; lines about the host's other units are not ours to judge.
analyze(){
  local t="$1" out rc=0 ours u files=()
  for u in "$SVC" "$VSVC" "$VTMR"; do [ -f "$t/check/$u" ] && files+=("./$u"); done
  out="$(cd "$t/check" && systemd-analyze verify "${files[@]}" 2>&1)" || rc=$?
  ours="$(printf '%s\n' "$out" | grep -E '(^|/)dendra-judge-weights[a-z-]*\.(service|timer)([:[:space:]]|$)' || true)"
  [ "$rc" = 0 ] && [ -z "$ours" ] || refuse "systemd-analyze verify refuses the rendered units (exit $rc): $(printf '%s' "${ours:-$out}" | tr '\n' ' ' | cut -c1-300)"
}

# put <staged file> <target> <mode>: written through a temporary file in the target's folder, then renamed.
put(){ local d; d="$(dirname "$2")"; mkdir -p "$d"; cp "$1" "$2.new.$$" && chmod "$3" "$2.new.$$" && mv -f "$2.new.$$" "$2"; }
same(){ [ -f "$2" ] && cmp -s "$1" "$2"; }

# --- verbs ----------------------------------------------------------------------------------------------------------
cmd_apply(){
  local bin="" vrpc="" key="$DEFAULT_KEY" yes=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --binary) [ $# -ge 2 ] || usage; bin="$2"; shift 2 ;;
      --verify-rpc) [ $# -ge 2 ] || usage; vrpc="$2"; shift 2 ;;
      --key) [ $# -ge 2 ] || usage; key="$2"; shift 2 ;;
      --yes) yes=1; shift ;;
      *) usage ;;
    esac
  done
  need_root
  [ -n "$bin" ] || refuse "--binary is needed: the file build.sh made, with its .sha256 next to it"
  verify_input "$vrpc"
  node_inputs
  key_input "$key"
  STAGE="$(mktemp -d "${TMPDIR:-/tmp}/dendra-judge-weights.XXXXXX")"
  trap 'rm -rf "$STAGE"' EXIT
  local t="$STAGE"
  binary_input "$bin" "$t"
  stage "$t"
  analyze "$t"

  local bin_ch=0 svc_ch=0 v_ch=0 drop=0 conf_ch=0
  same "$BIN_SRC" "$DESTDIR$BIN" || bin_ch=1
  same "$t/units/$SVC" "$DESTDIR$UNIT_DIR/$SVC" || svc_ch=1
  if [ "$VERIFY_RPC" != none ]; then
    { same "$t/units/$VSVC" "$DESTDIR$UNIT_DIR/$VSVC" && same "$t/units/$VTMR" "$DESTDIR$UNIT_DIR/$VTMR"; } || v_ch=1
  elif [ -e "$DESTDIR$UNIT_DIR/$VSVC" ] || [ -e "$DESTDIR$UNIT_DIR/$VTMR" ]; then drop=1; fi
  same "$t/install.conf" "$DESTDIR$CONF" || conf_ch=1

  say "chain id     $CHAIN_ID (genesis), signer $SIGNER"
  say "gas price    $GAS udndr per gas unit (the node's minimum-gas-prices)"
  say "key          $KEYR, handed to the service as the credential $CRED"
  say "forbidden    ${FORBID[*]}"
  say "binary       $BIN $([ $bin_ch = 1 ] && echo "write (sha256 ${BIN_SHA:0:16}...)" || echo same)"
  say "unit         $UNIT_DIR/$SVC $([ $svc_ch = 1 ] && echo write || echo same)"
  if [ "$VERIFY_RPC" = none ]; then
    say "verify       none: no periodic verify$([ $drop = 1 ] && echo ", the installed $VSVC and $VTMR stopped and removed")"
  else
    say "unit         $UNIT_DIR/$VSVC and $VTMR, verify --latest against $VERIFY_RPC hourly $([ $v_ch = 1 ] && echo write || echo same)"
  fi
  if [ $yes = 0 ]; then say "plan only: nothing changed; run again with --yes"; exit 3; fi

  local changed=0
  [ $bin_ch = 1 ] && { put "$BIN_SRC" "$DESTDIR$BIN" 755; chmod 755 "$DESTDIR$LIB_DIR"; changed=1; }
  [ $svc_ch = 1 ] && { put "$t/units/$SVC" "$DESTDIR$UNIT_DIR/$SVC" 644; changed=1; }
  [ $v_ch = 1 ] && { put "$t/units/$VSVC" "$DESTDIR$UNIT_DIR/$VSVC" 644; put "$t/units/$VTMR" "$DESTDIR$UNIT_DIR/$VTMR" 644; changed=1; }
  if [ $drop = 1 ]; then
    sd disable --now "$VTMR" || true
    rm -f "$DESTDIR$UNIT_DIR/$VTMR" "$DESTDIR$UNIT_DIR/$VSVC"; changed=1
  fi
  [ $conf_ch = 1 ] && { put "$t/install.conf" "$DESTDIR$CONF" 644; changed=1; }
  if [ $svc_ch = 1 ] || [ $v_ch = 1 ] || [ $drop = 1 ]; then sd daemon-reload; fi
  local acted=0
  if ! sd is-enabled --quiet "$SVC"; then sd enable --now "$SVC"; acted=1
  elif ! sd is-active --quiet "$SVC"; then sd start "$SVC"; acted=1
  elif [ $bin_ch = 1 ] || [ $svc_ch = 1 ]; then sd restart "$SVC"; acted=1; fi
  if [ "$VERIFY_RPC" != none ]; then
    if ! sd is-enabled --quiet "$VTMR"; then sd enable --now "$VTMR"; acted=1
    elif ! sd is-active --quiet "$VTMR"; then sd start "$VTMR"; acted=1
    elif [ $v_ch = 1 ]; then sd restart "$VTMR"; acted=1; fi
  fi
  if [ $changed = 0 ] && [ $acted = 0 ]; then say "nothing to change"; else say "installed; read it back with: install.sh check"; fi
}

conf_get(){ awk -F= -v k="$1" '$1 == k { sub(/^[^=]*=/, ""); print; n++ } END { exit n != 1 }' "$DESTDIR$CONF"; }
FAILS=0
r_ok(){ printf 'ok|%s|%s\n' "$1" "$2"; }
r_fail(){ printf 'FAIL|%s|%s\n' "$1" "$2"; FAILS=$((FAILS+1)); }

# probe <out var> <extra -p...> -- <args>: the installed binary run once by systemd-run in the services' sandbox.
probe(){
  local -n _out="$1"; shift
  local props=() p
  for p in "${SANDBOX[@]}"; do props+=(-p "$p"); done # SAB:probe-sandbox
  while [ "$1" != "--" ]; do props+=(-p "$1"); shift; done; shift
  _out="$(systemd-run --unit="$PROBE" --quiet --wait --pipe --collect --service-type=exec "${props[@]}" -- "$BIN" "$@" 2>&1 < /dev/null)"
}

cmd_check(){
  [ $# = 0 ] || usage
  need_root
  [ -f "$DESTDIR$CONF" ] || { r_fail install "no $CONF: not installed (install.sh apply)"; say "check: fail=$FAILS"; exit 1; }
  local key vrpc sha
  key="$(conf_get key)" && vrpc="$(conf_get verify_rpc)" && sha="$(conf_get binary_sha256)" \
    || { r_fail install "$CONF is not the one apply writes"; say "check: fail=$FAILS"; exit 1; }
  verify_input "$vrpc"; node_inputs; key_input "$key"
  [ "$KEYR" = "$key" ] || r_fail key "$key now leads to $KEYR: apply again"
  BIN_SHA="$sha"; BIN_SRC="$DESTDIR$BIN"
  [ -f "$BIN_SRC" ] && [ "$(sha256sum < "$BIN_SRC" | cut -d' ' -f1)" = "$sha" ] && r_ok binary "$BIN, sha256 ${sha:0:16}..." \
    || r_fail binary "$BIN is not the binary installed (sha256 ${sha:0:16}...)"
  STAGE="$(mktemp -d "${TMPDIR:-/tmp}/dendra-judge-weights.XXXXXX")"
  trap 'rm -rf "$STAGE"' EXIT
  local t="$STAGE"
  mkdir -p "$t/units"
  render_signer "$BIN" > "$t/units/$SVC"
  local u units=("$SVC")
  if [ "$VERIFY_RPC" != none ]; then render_verify "$BIN" > "$t/units/$VSVC"; render_timer > "$t/units/$VTMR"; units+=("$VSVC" "$VTMR"); fi
  for u in "${units[@]}"; do
    same "$t/units/$u" "$DESTDIR$UNIT_DIR/$u" && r_ok unit "$u as rendered" \
      || r_fail unit "$u differs from what apply renders now (edited, or the genesis, app.toml or key changed since): apply again"
  done
  for u in "$SVC" $([ "$VERIFY_RPC" != none ] && echo "$VTMR"); do
    sd is-enabled --quiet "$u" && sd is-active --quiet "$u" && r_ok systemd "$u enabled and active" || r_fail systemd "$u is not enabled and active"
  done
  local out rc fb="" f
  for f in "${FORBID[@]}"; do fb="$fb --forbid $f"; done
  # shellcheck disable=SC2086
  probe out "${NET_LOOPBACK[@]}" "LoadCredential=$CRED:$KEYR" -- plan --key "/run/credentials/$PROBE.service/$CRED" \
    --chain-id "$CHAIN_ID" --rpc "$NODE_RPC" --gas-price "$GAS" $fb && rc=0 || rc=$?
  local verdict
  verdict="$(printf '%s' "$out" | python3 -I -c '
import json, sys
lines = [l for l in sys.stdin.read().splitlines() if l.startswith("{")]
try:
    p = json.loads(lines[-1])
except (IndexError, ValueError):
    print("FAIL no plan read"); sys.exit(0)
if not isinstance(p, dict):
    print("FAIL no plan read"); sys.exit(0)
if p.get("refusal"):
    print("FAIL refusal: %s" % str(p["refusal"])[:200]); sys.exit(0)
h = p.get("height")
if not isinstance(h, int) or isinstance(h, bool) or h <= 0:
    print("FAIL the node gives no height"); sys.exit(0)
print("ok height %d, action %s, boundary %s" % (h, p.get("action"), p.get("boundary")))
')"
  if [ "$rc" = 0 ] && [ "${verdict%% *}" = ok ]; then r_ok probe "the signer's plan with the key, in its sandbox: ${verdict#ok }"
  else r_fail probe "the signer's plan with the key, in its sandbox (exit $rc): ${verdict#FAIL } $(printf '%s' "$out" | grep -v '^{' | tail -2 | tr '\n' ' ' | cut -c1-200)"; fi
  if [ "$VERIFY_RPC" != none ]; then
    probe out -- verify --latest --rpc "$VERIFY_RPC" && rc=0 || rc=$?
    case "$rc" in
      0) r_ok verify "against $VERIFY_RPC: $(printf '%s' "$out" | tail -1 | cut -c1-160)" ;;
      1) r_fail verify "against $VERIFY_RPC, findings: $(printf '%s' "$out" | tail -3 | tr '\n' ' ' | cut -c1-240)" ;;
      *) r_fail verify "against $VERIFY_RPC, unread (exit $rc): $(printf '%s' "$out" | tail -2 | tr '\n' ' ' | cut -c1-200)" ;;
    esac
  else r_ok verify "none: no periodic verify installed"; fi
  say "check: fail=$FAILS"
  [ "$FAILS" = 0 ] || exit 1
}

cmd_remove(){
  local yes=0
  case "${1-}" in --yes) yes=1 ;; "") ;; *) usage ;; esac
  need_root
  local u present=()
  for u in "$VTMR" "$VSVC" "$SVC"; do [ -e "$DESTDIR$UNIT_DIR/$u" ] && present+=("$u"); done
  say "stop, disable and remove: ${present[*]:-no unit}; $BIN; $CONF. The key is never touched."
  [ $yes = 1 ] || { say "plan only: nothing changed; run again with --yes"; exit 3; }
  for u in "${present[@]}"; do sd disable --now "$u" || true; rm -f "$DESTDIR$UNIT_DIR/$u"; done
  rm -f "$DESTDIR$BIN" "$DESTDIR$CONF"
  rmdir "$DESTDIR$LIB_DIR" "$DESTDIR$CONF_DIR" 2>/dev/null || true
  [ ${#present[@]} = 0 ] || sd daemon-reload
  say "removed"
}

main(){
  [ $# -ge 1 ] || usage
  local c="$1"; shift
  case "$c" in
    apply) cmd_apply "$@" ;;
    check) cmd_check "$@" ;;
    remove) cmd_remove "$@" ;;
    *) usage ;;
  esac
}

main "$@"
