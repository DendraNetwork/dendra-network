"""One daily host visit. Only the installed app can read the webhook setting."""
import datetime as dt
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

URL = "https://dendranetwork.com/notice.json"
TIME = "%Y-%m-%dT%H:%M:%SZ"
FIELDS = {"type", "network", "serial", "issued", "expires", "severity", "text"}
LINK = re.compile(r"https://(?:(?:[a-z0-9-]+\.)*dendranetwork\.com|github\.com/DendraNetwork)(?:/[a-zA-Z0-9_./-]*)?")


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), "duplicate field")
    return result


def parse(raw, now):
    require(len(raw) <= 4096, "body exceeds 4096 bytes")
    try:
        body = json.loads(raw.decode("utf8"), object_pairs_hook=unique)
        require(isinstance(body, dict) and set(body) == FIELDS, "unexpected or missing field")
        issued, expires = (dt.datetime.strptime(body[k], TIME) for k in ("issued", "expires"))
    except (TypeError, ValueError, RecursionError):
        raise ValueError("invalid JSON fields or UTC dates") from None
    require(body["issued"] == issued.strftime(TIME) and body["expires"] == expires.strftime(TIME), "expected UTC dates")
    require(body["type"] == "dendra-notice-v1" and body["network"] == "dendra", "wrong type or chain")
    require(type(body["serial"]) is int and 0 < body["serial"] < 2**63, "invalid serial")
    require(issued <= now, f"issued {body['issued']}, later than this machine's clock")
    require(issued < expires <= issued+dt.timedelta(days=30), "valid for over 30 days or for no time")
    require(body["severity"] in ("info", "warning", "critical"), "unknown severity")
    text = body["text"]
    require(isinstance(text, str) and len(text) <= 500 and text == text.strip(), "expected up to 500 characters")
    for word in text.split(" "):
        token = word.rstrip(".,!?")
        if LINK.fullmatch(token):
            require("/.." not in word, "a project link cannot leave its path")
            continue
        if re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+|(?:[01][0-9]|2[0-3]):[0-5][0-9]", token):
            continue
        require(re.fullmatch(r"""[a-zA-Z0-9.,!?'"()%:;-]*""", word) and
                not re.search(r"\.\w|:\S|^-+$", word), "expected plain English or a project link")
    return body


class Absent(Exception):
    """The site answered that no notice is published."""


def download(url):
    # Bound the pipe even on curl versions that ignore max-filesize for chunked replies.
    args = ["timeout", "-k", "1", "4", "curl", "-q", "--silent", "--proto", "=https",
            "--noproxy", "*", "--user-agent", "Dendra", "--max-time", "3", "--max-filesize", "4096",
            "--write-out", "%{http_code}", url]
    with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
        raw = proc.stdout.read(4100)
        proc.stdout.close()
        require(len(raw) < 4100, "download exceeded 4096 bytes")
        code = proc.wait()
    require(code == 0, f"download failed (curl exit {code})")
    if raw.endswith(b"404"):
        raise Absent
    require(raw.endswith(b"200"), "download refused (HTTP " + raw[-3:].decode("ascii", "replace") + ")")
    return raw[:-3]


def verified(repo, pin):
    signers = (repo/"docker/RELEASE_SIGNERS").read_bytes()
    require(pin == hashlib.sha256(signers).hexdigest(), "release signers differ from the installed digest")
    raw, sig = download(URL), download(URL+".sig")
    with tempfile.TemporaryDirectory() as tmp:
        keys, signature = Path(tmp)/"signers", Path(tmp)/"signature"
        keys.write_bytes(signers)
        signature.write_bytes(sig)
        cmd = ["ssh-keygen", "-Y", "verify", "-f", keys, "-I", "releases@dendranetwork.com",
               "-n", "dendra-revocation", "-s", signature]
        require(subprocess.run(cmd, input=raw, capture_output=True, timeout=2).returncode == 0,
                "signature refused for releases@dendranetwork.com")
    return parse(raw, utc_now()), hashlib.sha256(raw).hexdigest()


def save(path, state):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        try:
            f.write(json.dumps(state).encode())
            f.flush()
            os.fsync(f.fileno())
            os.fchmod(f.fileno(), 0o644)
            os.replace(f.name, path)
        except OSError:
            os.unlink(f.name)
            raise


def utc_now():
    return dt.datetime.now(dt.timezone.utc).replace(tzinfo=None)


def valid(body, now):
    return bool(body) and body["text"] != "" and now < dt.datetime.strptime(body["expires"], TIME)


def note(root, reason):
    line = f"{utc_now().strftime(TIME)} [notice] {reason}\n"
    subprocess.run(["bash", Path(__file__).with_name("update-schedule.sh"), "--log", root/"kit-update.log"],
                   input=line.encode(), timeout=10, check=True)


def visit(root):
    settings = (root/".env").read_text().splitlines()

    def setting(key):
        values = [line.split("=", 1)[1].strip(" \t\r\"'") for line in settings if line.startswith(key+"=")]
        return values[0] if len(values) == 1 else None

    if setting("DENDRA_NETWORK") != "mainnet" or root.name != "dendra":
        return
    path = root/"app-public/notice.json"
    now = utc_now()
    try:
        state = json.loads(path.read_text(), object_pairs_hook=unique)
        if state["checked"][:10] == now.strftime("%Y-%m-%d"):
            return
        previous = state["body"]
        if previous is not None:
            require(type(previous["serial"]) is int and previous["serial"] > 0 and
                    re.fullmatch("[0-9a-f]{64}", state["digest"]), "unreadable serial")
            valid(previous, now)
    except FileNotFoundError:
        state, previous = {}, None
    except (ValueError, KeyError, TypeError, AttributeError):
        # Starting again from serial zero would accept an old notice, so the operator decides.
        lock, today = root/"app/notice.lock", now.strftime("%Y-%m-%d")
        if lock.read_text() != today:
            lock.write_text(today)
            note(root, f"{path} is damaged, so no notice is read. Remove that file to read notices again.")
        return
    if setting("DENDRA_NOTICES") == "0":
        state.update(checked=now.strftime(TIME), error="turned off by DENDRA_NOTICES=0", body=previous)
        save(path, state)
        return
    state.update(checked=now.strftime(TIME), error="visit interrupted", body=previous)
    save(path, state)
    try:
        body, digest = verified(Path(__file__).resolve().parents[2], setting("DENDRA_RELEASE_SIGNERS_SHA256"))
        if previous:
            require(body["serial"] >= previous["serial"],
                    f"serial {body['serial']} is below the accepted serial {previous['serial']}")
            if body["serial"] == previous["serial"]:
                require(digest == state["digest"], f"changed body for serial {body['serial']}, expected identical bytes")
        if not previous or body["serial"] > previous["serial"]:
            state.update(sent=False, attempts=0)
        state.update(body=body, digest=digest, error="")
        save(path, state)
        if not valid(body, now) or state["sent"] or state["attempts"] >= 3:
            return
    except Absent:
        # A site with nothing published is the usual case. It is an error only while a notice should still be there.
        state["error"] = "the site no longer has this notice" if valid(previous, now) else ""
        save(path, state)
        return
    except (ValueError, OSError, subprocess.SubprocessError) as err:
        state["error"] = str(err) if isinstance(err, ValueError) else "host command failed"
        save(path, state)
        note(root, state["error"] + ". Check the clock with date -u. The next check is tomorrow.")
        return
    try:
        code = subprocess.run([root/"app/dendra-miner", "app-notice", root], input=json.dumps(body).encode(),
                              capture_output=True, timeout=6).returncode
    except (OSError, subprocess.SubprocessError):
        code = 1
    if code != 3:
        state["attempts"] += 1
        state["sent"] = code == 0
        save(path, state)


if __name__ == "__main__":
    root = Path(sys.argv[1])
    with (root/"app/notice.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        visit(root)
