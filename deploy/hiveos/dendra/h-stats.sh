#!/usr/bin/env bash
# h-stats.sh -- the HiveOS agent sources it every few seconds and reads two variables from it:
#   khs    the hashrate in kH/s. Always 0: an inference miner computes no hashes, and a number of requests
#          or tokens shown as "H/s" would be a hashrate this miner does not have. HiveOS therefore shows 0,
#          and its hashrate watchdog must be off for this rig, or it restarts the miner in a loop
#          (deploy/hiveos/README.md).
#   stats  a JSON object: hs [0], hs_units, algo, ver (this package's version, each slot's kit version from
#          its fresh heartbeat, and the primary miner's last hourly check and its age),
#          uptime (since the miner's container started), and ar = [commits anchored, commits refused], read
#          from the miner's own heartbeat (modea/heartbeat.py, the file STATUS_FILE_DEFAULT inside the miner's
#          container): create-commit transactions since the miner's process started, anchored when their
#          commitment was then read on the chain, refused when the chain answered them with a non-zero code
#          (miner_daemon._COMMITS says what neither counts).
# The health goes in `ver` because the HiveOS dashboard shows `ver` and does not show unknown fields.
# The primary miner is the one of the Compose project h-run.sh starts (dendra-miner-mainnet).
# The Go miner exposes miner-health.last.json through status --hourly. The dashboard shows `health ok`,
# `health fail` or `health ??` (not everything measured), then the age of that run, and `stale` once it is older
# than two of the periods the document names. A document that names no period has its age shown and its
# freshness not judged: `stale?`, as the application says "age not judged", never shown as fresh. No document
# is `health never`; a file that is not a valid document (no time, no exit code, no counts) is `health unread`.
# Neither is ever `ok`.
# The judge's memory mode follows the health in `ver`, read from the same heartbeat (key judge_memory, written by the
# daemon's memory watch): `judge resident`, `judge on-demand`, `judge on-demand held` when the guard's gate is closed
# (the model is let in again when room returns), `judge ?` when the block is there and cannot be read, and `judge stale`
# when its time is older than the bound the miner's own self-test applies (modea/heartbeat.py::max_age_s: two of the
# longest single step of the daemon's loop, 2 * max(600, OLLAMA_TIMEOUT), the timeout read from the miner container's
# environment): a daemon that stopped does not keep a mode on the dashboard. A heartbeat that cannot be read, or carries
# no such key (the judge is not requested, or the daemon is older than the memory watch), adds nothing: no word is
# better than a word nobody read.
# Zero is a reading, an absence is not. `ar` is written only when the heartbeat carries both counters as whole
# numbers: a miner that anchored nothing shows [0, 0]; a heartbeat that cannot be read, or that does not carry
# the counters, omits `ar`, so unknown is never shown as zero. `uptime` follows the same rule.
# Sourced by the agent: it never exits, never sets an option, and every other name it uses is local.

_dendra_hive_stats(){
  local app_url here ver cid raw="" hb started py hourly cenv gview p2p
  local root projects="" project running card slot deadline remaining degraded=""
  local -a card_status=()
  here="$(cd "$(dirname "${BASH_SOURCE[0]}")" 2>/dev/null && pwd)"
  ver="$(awk 'index($0, "CUSTOM_VERSION=") == 1 { print substr($0, 16); exit }' "$here/h-manifest.conf" 2>/dev/null)"
  case "$ver" in ""|*[!0-9.]*) ver="?" ;; esac
  cid=""; hb=""; started=""; py=""; cenv=""; hourly=""
  if command -v docker >/dev/null 2>&1; then
    # Keep counters, health, and uptime tied to the primary project.
    cid="$(timeout 5 docker ps -q --filter label=com.docker.compose.project=dendra-miner-mainnet --filter label=com.docker.compose.service=miner 2>/dev/null | head -1)"
  fi
  if [ -n "$cid" ]; then
    # The Go miner (G73) has no cat: it answers its state document through its own verb (dendra-miner status --json,
    # schema 1). gview turns it into the flat form of the Python heartbeat that is read below, and prints nothing for
    # anything that is not such a document; the Python heartbeat is read where it prints nothing. The same text sits
    # in judge.sh, miner_health.sh and kit_update.sh: dendra_host_readers_go_test.sh compares the copies.
    gview='# go-status-view
import calendar, datetime, json, re, sys
try:
    d = json.load(sys.stdin)
    if not isinstance(d, dict) or type(d.get("schema")) is not int or d["schema"] != 1:
        raise ValueError
    at = d.get("written_at")
    m = re.fullmatch(r"([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:[.][0-9]+)?(?:(Z)|([+-])([0-9]{2}):([0-9]{2}))", at if isinstance(at, str) else "")
    if not m:
        raise ValueError
    w = calendar.timegm(datetime.datetime(*[int(m.group(i)) for i in range(1, 7)]).timetuple())
    if m.group(8):
        w -= (1 if m.group(8) == "+" else -1) * (int(m.group(9)) * 3600 + int(m.group(10)) * 60)
except Exception:
    sys.exit(3)
b = d.get("blocks")
b = b if isinstance(b, dict) else {}
def blk(n):
    v = b.get(n)
    return v if isinstance(v, dict) else {}
flat = {"written_at": w}
if isinstance(blk("identity").get("id"), str):
    flat["miner_id"] = blk("identity")["id"]
st = blk("kit").get("status")
for k in ("kit_version", "kit_latest", "kit_behind", "kit_min", "kit_deadline", "kit_read_at", "kit_why"):
    if isinstance(st, dict) and k in st:
        flat[k] = st[k]
for n, keys in (("judge", ("judge_memory", "judge_declaration")), ("jobs", ("commits_anchored", "commits_refused", "journal_error"))):
    for k in keys:
        if k in blk(n):
            flat[k] = blk(n)[k]
print(json.dumps(flat))'
    raw="$(timeout 5 docker exec "$cid" /usr/local/bin/dendra-miner status --json 2>/dev/null)" || raw=""
    command -v python3 >/dev/null 2>&1 \
      && hb="$(timeout 5 python3 -I -c "$gview" 2>/dev/null <<< "$raw")"
    [ -n "$hb" ] || hb="$(timeout 5 docker exec "$cid" cat /tmp/dendra-miner-status.json 2>/dev/null)"
    hourly="$(timeout 5 docker exec "$cid" /usr/local/bin/dendra-miner status --hourly 2>&1)" || {
      # Exit 3 with a diagnostic means the miner could not read its report. Older images have no hourly verb.
      if [ "$?" = 3 ] && [ -n "$hourly" ]; then hourly=unread; else hourly=""; fi
    }
    p2p="$(python3 -Ic 'import json,sys,time
d=json.load(sys.stdin)["blocks"]["p2p"]
state=d.get("inbound_status", "not measured")
if time.time()-d.get("checked_at",0)>180 or d.get("checked_at",0)>time.time()+15: state="not measured"
if state=="verified reachable" and d.get("proof_expires",0)<=time.time(): state="proof expired"
print(d.get("process","unknown") + ", " + state)' 2>/dev/null <<< "$raw")"
    started="$(timeout 5 docker inspect -f '{{.State.StartedAt}}' "$cid" 2>/dev/null)"
    cenv="$(timeout 5 docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$cid" 2>/dev/null)"
  fi
  if [ -r "$here/lib/hive-slots.sh" ]; then
    . "$here/lib/hive-slots.sh"
    if ! root="$(hive_mainnet_dir)" || ! projects="$(hive_slot_projects "$root")"; then
      degraded=" degraded"
    fi
  fi
  if [[ $projects == *$'\n'* ]]; then
    running="$(hive_running_miners 2>/dev/null)" || running=""
    [ -n "$cid" ] || degraded=" degraded"
    # Share a time limit across secondary readings on rigs with many slots.
    deadline=$((SECONDS + 5))
    while IFS= read -r project; do
      slot="${project#dendra-miner-mainnet-}"
      [ "$slot" != "$project" ] || continue
      card="$(awk -v project="$project" '$2 == project { print $1; exit }' <<< "$running")"
      remaining=$((deadline - SECONDS))
      if [ -z "$card" ]; then
        degraded=" degraded"
        card_status+=("")
      elif [ "$remaining" -gt 0 ]; then
        card_status+=("$(timeout "$remaining" docker exec "$card" /usr/local/bin/dendra-miner status --json 2>/dev/null || true)")
      else
        card_status+=("")
      fi
    done <<< "$projects"
  fi
  app_url="$("$HOME/.local/bin/dendra" --url 2>/dev/null)" || app_url="?"
  [[ $app_url =~ ^https://(\[[a-fA-F0-9:]+\]|[0-9.]+):47860$ ]] || app_url="?"
  if command -v python3 >/dev/null 2>&1; then
    py="$(python3 -I -c '
import datetime, json, re, sys, time
ver, raw, hb, started, cenv, hourly, p2p, app_url, degraded, *card_status = sys.argv[1:]

def health(now, raw):
    """The last hourly check, as one word and an age: never -- no run recorded --, unread -- a file that is
    not the document --, or ok / fail / ?? with the age of the run, `stale` past two of its periods, and `stale?`
    when the document names no period (its freshness cannot be judged)."""
    if not raw:
        return "health never"
    try:
        doc = json.loads(raw)
    except ValueError:
        return "health unread"
    if not isinstance(doc, dict):
        return "health unread"
    ep, rc, s = doc.get("generated_epoch"), doc.get("rc"), doc.get("summary")
    if (type(ep) is not int or type(rc) is not int or rc not in (0, 1, 2) or not isinstance(s, dict)
            or not all(type(s.get(k)) is int for k in ("ok", "ko", "unmeasured", "checks"))):
        return "health unread"
    age = max(0, int(now) - ep)
    m = age // 60
    a = ("%dm" % m) if m < 120 else (("%dh" % (m // 60)) if m < 2880 else ("%dd" % (m // 1440)))
    period = doc.get("schedule_period_s")
    if type(period) is not int or period <= 0:
        fresh = " stale?"
    else:
        fresh = " stale" if age > 2 * period else ""
    alert = doc.get("ALERT", False)
    if type(alert) is not bool:
        return "health unread"
    return "health %s %s%s%s" % ({0: "ok", 1: "fail", 2: "??"}[rc], a, fresh, " ALERT" if alert else "")

def stale_bound(env_text):
    """How old the judge_memory block of the daemon may be, in seconds: modea/heartbeat.py::max_age_s, which is
    2 * max(DENDRAD_CALL_BOUND_S, OLLAMA_TIMEOUT) with DENDRAD_CALL_BOUND_S at 600 and OLLAMA_TIMEOUT at 600 when the
    container sets none. `env_text` is the environment of the container, one NAME=value per line; None when it was not
    read (an empty answer) or holds a timeout that is no whole number."""
    if not env_text.strip():
        return None
    timeout = 600
    for line in env_text.splitlines():
        if line.startswith("OLLAMA_TIMEOUT="):
            value = line[len("OLLAMA_TIMEOUT="):]
            if not value.isdigit():
                return None
            timeout = int(value)
    return 2 * max(600, timeout)

def judge_word(text, now, bound):
    """The judge memory mode from the heartbeat of the daemon (key judge_memory, written by its memory watch), as a
    word for `ver`: " judge resident" or " judge on-demand", with " held" when the gate of the guard is closed (the
    model is not let in until room returns); " judge ?" when the block is there and its mode or its time cannot be
    read, or the bound it is judged by could not be read (`bound` is None); " judge stale" when the block is older
    than `bound` seconds at `now`; nothing when the heartbeat cannot be read or carries no such key (the judge is not
    requested, or the daemon is older than the memory watch: nothing is claimed either way)."""
    try:
        doc = json.loads(text)
    except ValueError:
        return ""
    if not isinstance(doc, dict) or "judge_memory" not in doc:
        return ""
    jm = doc["judge_memory"]
    at = jm.get("at") if isinstance(jm, dict) else None
    if (not isinstance(jm, dict) or jm.get("mode") not in ("resident", "on-demand")
            or isinstance(at, bool) or not isinstance(at, int) or at <= 0):
        return " judge ?"
    if bound is None:
        return " judge ?"
    if max(0, int(now) - at) > bound:
        return " judge stale"
    return " judge " + jm["mode"] + (" held" if jm.get("gate") == "closed" else "")

def heartbeat_kit(text, now, legacy_bound=None):
    try:
        doc = json.loads(text)
        if not isinstance(doc, dict):
            return "?"
        written = doc.get("written_at")
        if type(doc.get("schema")) is int and doc["schema"] == 1 and isinstance(written, str):
            stamp = re.fullmatch(r"([0-9T:-]{19})(?:[.][0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})", written)
            if not stamp:
                return "?"
            clock, zone = stamp.groups()
            zone = "+0000" if zone == "Z" else zone.replace(":", "")
            written = datetime.datetime.strptime(clock + zone, "%Y-%m-%dT%H:%M:%S%z")
            age = now - written.timestamp()
            version = doc["blocks"]["kit"]["version"]
            bound = 90  # status.go::MaxAge
        elif legacy_bound is not None and type(written) is int and written > 0:
            age = now - written
            version = doc.get("kit_version")
            bound = legacy_bound
        else:
            return "?"
    except (ValueError, KeyError, TypeError, OverflowError):
        return "?"
    return str(version) if type(version) is int and version > 0 and abs(age) <= bound else "?"

out = {"app_url": app_url, "hs": [0], "hs_units": "khs", "algo": "dendra"}
now = time.time()
bound = stale_bound(cenv)
kit = "kit" + (heartbeat_kit(raw, now) if raw else heartbeat_kit(hb, now, bound))
if card_status:
    kit = ", ".join(["g0 " + kit] + ["g%d kit%s" % (i, heartbeat_kit(text, now))
                                     for i, text in enumerate(card_status, 1)])
out["ver"] = (ver + " " + kit + degraded + " " + health(now, hourly) + judge_word(hb, now, bound)
              + (" app " + app_url if app_url != "?" else ""))

if p2p:
    out["p2p"] = p2p

def counters(text):
    """[anchored, refused] when the heartbeat carries both as whole numbers, else None (not read)."""
    try:
        doc = json.loads(text)
    except ValueError:
        return None
    if not isinstance(doc, dict):
        return None
    a, r = doc.get("commits_anchored"), doc.get("commits_refused")
    if any(isinstance(x, bool) or not isinstance(x, int) or x < 0 for x in (a, r)):
        return None
    return [a, r]

ar = counters(hb)
if ar is not None:
    out["ar"] = ar
try:
    t = datetime.datetime.strptime(started[:19], "%Y-%m-%dT%H:%M:%S").replace(tzinfo=datetime.timezone.utc)
    up = int((datetime.datetime.now(datetime.timezone.utc) - t).total_seconds())
    if t.year > 1 and up >= 0:
        out["uptime"] = up
except ValueError:
    pass
print(json.dumps(out, separators=(",", ":")))
' "$ver" "$raw" "$hb" "$started" "$cenv" "$hourly" "${p2p:-}" "$app_url" "$degraded" "${card_status[@]}" 2>/dev/null)"
  fi
  # Without python3 nothing is parsed, so nothing read is reported: the fixed fields only, no `ar`, and the
  # health said unread.
  local app_suffix=""
  [ "$app_url" = "?" ] || app_suffix=" app $app_url"
  [ -n "$py" ] || py="$(printf '{"hs":[0],"hs_units":"khs","algo":"dendra","ver":"%s kit?%s health unread%s"}' "$ver" "$degraded" "$app_suffix")"
  printf '%s' "$py"
}

stats="$(_dendra_hive_stats)"
khs=0
unset -f _dendra_hive_stats
