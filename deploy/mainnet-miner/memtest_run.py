"""Run a due private memory check while holding the installed kit's update lock."""
import argparse
from contextlib import contextmanager
import csv
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
import uuid
from dataclasses import dataclass

from memtest import DEADLINE, MAX_BYTES, unread

HERE = Path(__file__).resolve().parent
IMAGE = "python:3.14.11-slim-trixie@sha256:4f5e968fa5626f4e8cd05b669f930d985d25643c98017d71e4a013f42c5debe0"
GPU = re.compile(r"GPU-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", re.I)
ERRORS = (OSError, ValueError, KeyError, TypeError, AttributeError, IndexError, subprocess.SubprocessError)


@contextmanager
def machine_lock(directory=Path("/run/lock")):
    # Lock the directory itself. Different users and installations need the same inode.
    fd = os.open(directory, os.O_DIRECTORY)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            yield False
        else:
            yield True
    finally:
        os.close(fd)


def command(*args, timeout=20):
    return subprocess.run(args, check=True, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          text=True, timeout=timeout).stdout.strip()


def atomic(path, value, mode=0o600):
    with tempfile.NamedTemporaryFile(dir=path.parent, mode="w", delete=False) as f:
        try:
            json.dump(value, f)
            f.flush()
            os.fchmod(f.fileno(), mode)
            os.fsync(f.fileno())
            os.replace(f.name, path)
        finally:
            Path(f.name).unlink(missing_ok=True)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def read(path, absent):
    try:
        return json.loads(path.read_text())
    except FileNotFoundError:
        return absent


def settings(path):
    env = {}
    for line in path.read_text().splitlines():
        key, sep, value = line.partition("=")
        if sep and not line.startswith("#"):
            if key in env:
                raise ValueError("ambiguous kit settings")
            env[key] = value
    # An existing slot can still record the network of the kit that created it.
    if env.get("DENDRA_NETWORK") not in ("mainnet", "testnet"):
        raise ValueError("unreadable kit network")
    return env


@dataclass(frozen=True)
class Card:
    index: int
    utilization: str
    used_mib: str
    driver_model: str
    display: str


def snapshot(smi="nvidia-smi"):
    # Request only the fields needed here. In particular a full device dump includes serial numbers.
    fields = "uuid,index,utilization.gpu,memory.used,driver_model.current,display_active"
    rows = command(smi, "--query-gpu=" + fields, "--format=csv,noheader,nounits")
    cards = {}
    for row in csv.reader(rows.splitlines(), skipinitialspace=True):
        ident, index, utilization, used, driver_model, display = row
        if not GPU.fullmatch(ident) or ident in cards or not index.isdecimal():
            raise ValueError("unreadable card identity")
        cards[ident] = Card(int(index), utilization, used, driver_model, display)
    if not cards:
        raise ValueError("no card inventory")
    return cards


def idle(smi, card, allowed):
    if card.utilization != "0" or card.display != "Disabled":
        return False
    # Compute-apps alone omits graphics clients. pmon reports both, or an explicit
    # row with no PID. An empty table or an unsupported sample cannot authorize a test.
    try:
        table = command(smi, "pmon", "-i", str(card.index), "-c", "1")
    except ERRORS:
        return False
    seen = False
    for line in table.splitlines():
        if line.startswith("#") or not line.strip():
            continue
        fields = line.split()
        if len(fields) < 4 or fields[0] != str(card.index):
            return False
        if fields[1:3] != ["-", "-"] and not (fields[1] in allowed and fields[2] in ("C", "G", "C+G")):
            return False
        seen = True
    return seen


def stable(smi, ident, allowed, baseline=None):
    previous = None
    for _ in range(4):
        card = snapshot(smi)[ident]
        if not idle(smi, card, allowed) or not card.used_mib.isdecimal():
            return None
        used = int(card.used_mib)
        if previous == used and (baseline is None or abs(used - baseline) <= 16):
            return used
        previous = used
        time.sleep(1)
    return None


def overclock(index, ident):
    offsets = []
    try:
        if command("nvidia-settings", "-t", "-q", f"[gpu:{index}]/GPUUUID") != ident:
            return None
        for name in ("GPUGraphicsClockOffsetAllPerformanceLevels", "GPUMemoryTransferRateOffsetAllPerformanceLevels"):
            value = command("nvidia-settings", "-t", "-q", f"[gpu:{index}]/{name}")
            offsets.append(int(value))
    except ERRORS:
        return None
    return any(offsets)


def fingerprint(ident):
    return hashlib.sha256(b"dendra-gpu-fingerprint\0" + ident.encode()).hexdigest()


def due(state, fp):
    if state.get("crashed"):
        return False
    record = state["results"].get(fp)
    if record is None:
        return True
    if record.get("state") == "failed":
        now = int(time.time())
        return ("first_failure_at" not in record and "tested_at" in record
                and record["tested_at"] // 86400 == now // 86400
                and now >= state["retry_after"][fp])
    if "first_failure_at" in record:
        return False
    if record.get("reason") in ("busy", "budget", "interrupted"):
        if record["reason"] == "interrupted":
            return state.get("interruptions", {}).get(fp, 0) < 2
        return state["attempts"].get(fp, 0) < 24 and time.time() >= state.get("retry_after", {}).get(fp, 0)
    return False


def record(state, fp, result, delay=600, started=False):
    now = int(time.time())
    old = state["results"].get(fp)
    result["tested_at"] = now
    if old and old.get("state") == "failed" and "tested_at" in old:
        if not started and result.get("reason") in ("busy", "budget"):
            # The worker never ran. Preserve the mismatch until an idle visit.
            return
        result["first_failure_at"] = old["tested_at"]
    elif result["state"] == "failed":
        state.setdefault("retry_after", {})[fp] = now + min(delay, max(1, (86400 - now % 86400) // 2))
    state["results"][fp] = result
    state["attempts"][fp] = state["attempts"].get(fp, 0) + 1
    reason = result.get("reason")
    if reason in ("busy", "budget"):
        state.setdefault("retry_after", {})[fp] = int(time.time()) + 3500
    if reason == "interrupted":
        counts = state.setdefault("interruptions", {})
        counts[fp] = counts.get(fp, 0) + 1
    if result["state"] != "passed":
        print(f"Card memory check: {result['state']} ({result.get('reason', 'readback mismatch')}).",
              flush=True)


def retry_time(state):
    now = time.time()
    return max((state["retry_after"][fp] for fp, r in state["results"].items()
                if r.get("state") == "failed" and "first_failure_at" not in r and "tested_at" in r
                and now < state["retry_after"][fp] <= now + 600), default=None)


def validate(result):
    if not isinstance(result, dict):
        return unread("interrupted")
    measured = type(result.get("bytes_tested")) is int and 0 < result["bytes_tested"] <= MAX_BYTES
    fields = ("read_mb_s", "write_mb_s")
    speeds = all(type(result.get(k)) is int and 0 <= result[k] <= 1000000 for k in fields)
    if measured and ((result.get("state") in ("passed", "failed") and speeds)
                     or (result.get("state") == "failed" and not any(k in result for k in fields))):
        return {key: result[key] for key in ("state", "bytes_tested", "read_mb_s", "write_mb_s") if key in result}
    if result.get("state") == "not_read" and result.get("reason") in ("no_cuda", "alloc_refused", "wrong_card", "budget"):
        return unread(result["reason"])
    return unread("interrupted")


class Kit:
    def __init__(self, directory):
        self.dir = directory
        self.env = settings(directory / ".env")
        self.network = self.env["DENDRA_NETWORK"]
        self.project = "dendra-miner-" + self.network
        self.working_dir = HERE
        self.pinned = self.env.get("DENDRA_GPU_UUID")
        if self.pinned is not None and not GPU.fullmatch(self.pinned):
            raise ValueError("Invalid card identifier. Check the installed GPU UUID against the driver.")
        self.window = directory / "memtest.window"
        self.report = directory / "dendra-miner.conf.hardware" / "report" / "result.json"
        self.smi = "nvidia-smi"
        if Path("/usr/lib/wsl/lib/nvidia-smi").is_file():
            self.smi = "/usr/lib/wsl/lib/nvidia-smi"

    def container(self, service, all_states=False):
        result = command("docker", "ps", "-aq" if all_states else "-q", "--no-trunc",
                         "--filter", "label=com.docker.compose.project=" + self.project,
                         "--filter", "label=com.docker.compose.project.working_dir=" + str(self.working_dir),
                         "--filter", "label=com.docker.compose.service=" + service)
        if not re.fullmatch(r"[a-f0-9]{64}", result):
            raise ValueError("installed service unavailable")
        return result

    def save(self, version, state):
        atomic(self.dir / f".memory-kit-{version}.json", state)
        # Only fingerprints seen in this inventory belong to the current signed report.
        pending = unread("crashed_before") if state.get("crashed") else {"state": "not_read"}
        results = {fp: state["results"].get(fp, pending) for fp in self.active}
        self.publish({"kit_version": version, "at": int(time.time()), "results": results})
        alerts = {fp: r for fp, r in results.items() if r["state"] != "passed"}
        alert = self.dir / "memtest.ALERT"
        if alerts:
            atomic(alert, {"kit_version": version, "results": alerts})
        else:
            alert.unlink(missing_ok=True)

    def publish(self, report):
        atomic(self.report, report, 0o644)

    def state(self, version):
        return read(self.dir / f".memory-kit-{version}.json", {"results": {}, "attempts": {}})

    def recover(self, window):
        if window.get("serving"):
            self.remove_worker(window["worker"])
            return
        # Only the two containers that were running when the window opened can be restarted.
        ids = window["containers"]
        for service, cid in ids.items():
            if self.container(service, all_states=True) != cid:
                raise ValueError("the containers changed during the memory check")
        # A detached worker has its own alarm even if the host monitor was interrupted.
        # Retry worker cleanup independently of the attempt to bring the miner back.
        try:
            self.remove_worker(window["worker"])
        finally:
            self.restart(ids, window["policies"])

    @staticmethod
    def restart(ids, policies):
        # Starting existing containers preserves their GPU configuration and avoids running model-init.
        command("docker", "start", ids["ollama"], ids["miner"], timeout=60)
        for service, cid in ids.items():
            command("docker", "update", "--restart=" + policies[service], cid)

    @staticmethod
    def remove_worker(name):
        # Listing distinguishes an already removed worker from an unavailable Docker daemon.
        cid = command("docker", "ps", "-aq", "--no-trunc", "--filter", "name=^/" + name + "$",
                      "--filter", "label=dendra.memory-check=1")
        if cid:
            if not re.fullmatch(r"[a-f0-9]{64}", cid):
                raise ValueError("ambiguous memory worker")
            command("docker", "rm", "-f", cid, timeout=30)

    def check(self, ident, window, allowed):
        miner = window["containers"]["miner"]
        if not window["serving"]:
            command("docker", "update", "--restart=always", *window["containers"].values())
            command("docker", "stop", "-t", "15", miner)
            command("docker", "stop", "-t", "15", window["containers"]["ollama"])
            allowed = set()
        base = stable(self.smi, ident, allowed)
        if base is None or (window["serving"] and not self.quiet(miner)):
            return unread("busy")
        window["started"] = True
        try:
            atomic(self.window, window)
        except OSError:
            return unread("interrupted")
        try:
            name = window["worker"]
            command("docker", "run", "-d", "--init", "--pull=never", "--name", name,
                    "--label", "dendra.memory-check=1", "--network", "none", "--gpus", "device=" + ident,
                    "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", "65532:65532",
                    "-v", str(HERE / "memtest.py") + ":/worker.py:ro", IMAGE, "python3", "-IB", "/worker.py", ident,
                    *(["--serving"] if window["serving"] else []))
            end = time.monotonic() + DEADLINE + 10
            while True:
                try:
                    code = command("docker", "wait", name, timeout=2 if window["serving"] else DEADLINE + 10)
                    break
                except subprocess.TimeoutExpired:
                    if not window["serving"] or time.monotonic() >= end:
                        raise
                    if not self.quiet(miner):
                        window["preempted"] = True
                        return unread("busy")
            if code == "0":
                result = validate(json.loads(command("docker", "logs", name)))
            else:
                result = unread("timeout" if code == "142" else "interrupted")
        except subprocess.TimeoutExpired:
            result = unread("timeout")
        except ERRORS:
            result = unread("no_toolkit")
        self.remove_worker(window["worker"])
        if window["serving"]:
            # A job may already be using the card again. Only a card that no longer answers is a loss.
            lost = ident not in snapshot(self.smi)
        else:
            lost = stable(self.smi, ident, allowed, base) is None
        return unread("driver_lost") if lost else result

    def restore_window(self):
        boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
        self.active = []
        previous = read(self.window, None)
        if previous:
            self.recover(previous)
            if previous.get("started"):
                old = self.state(previous["version"])
                crashed = previous["boot"] != boot
                record(old, previous["fp"], unread("crashed_before" if crashed else "interrupted"))
                old["crashed"] = crashed
                self.active = [previous["fp"]]
                self.save(previous["version"], old)
            self.window.unlink()

    def run(self, started_at=None):
        self.restore_window()
        boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
        version = int((HERE.parents[1] / "docker/KIT_VERSION").read_text().splitlines()[0])
        if version <= 0:
            raise ValueError("unreadable kit version")
        state = self.state(version)
        # A leftover cron entry after uninstall never starts a service.
        ids = {"miner": self.container("miner")}
        gpu_enabled = self.env.get("DENDRA_GPU") == "on" and not self.env.get("DENDRA_SERVE_ENDPOINT")
        if gpu_enabled:
            ids["ollama"] = self.container("ollama")
        try:
            cards = snapshot(self.smi)
        except ERRORS:
            self.publish({"kit_version": version, "at": int(time.time()), "results": {}, "unread": "no_toolkit"})
            raise
        if self.pinned:
            cards = {ident: card for ident, card in cards.items() if ident == self.pinned}
        self.active = [fingerprint(ident) for ident in cards]
        self.save(version, state)
        if started_at is None:
            started_at = time.monotonic()
        for ident, card in cards.items():
            fp = fingerprint(ident)
            if not due(state, fp):
                continue
            if not gpu_enabled:
                result = unread("gpu_off")
            elif time.monotonic() - started_at > DEADLINE:
                result = unread("budget")
            else:
                result = self.one(ident, fp, version, boot, ids)
            model = card.driver_model
            result["index"] = card.index
            if model in ("WDDM", "TCC"):
                result["wddm"] = model == "WDDM"
            offset = overclock(card.index, ident)
            if offset is not None:
                result["overclock"] = offset
            record(state, fp, result, started=read(self.window, {}).get("started") is True)
            if result.get("reason") == "driver_lost":
                state["crashed"] = True
            self.save(version, state)
            self.window.unlink(missing_ok=True)

    def blocks(self, cid):
        doc = json.loads(command("docker", "exec", cid, "/usr/local/bin/dendra-miner", "status", "--json"))
        return doc.get("blocks", {}) if doc.get("schema") == 1 else {}

    def presence(self, cid):
        return self.blocks(cid).get("presence", {})

    def quiet(self, cid):
        # An unreadable miner may be working. That says nothing about the driver.
        try:
            return self.queue_empty(self.blocks(cid))
        except ERRORS:
            return False

    @staticmethod
    def queue_empty(blocks):
        jobs = blocks.get("jobs", {})
        poll = jobs.get("relay_poll", {})
        return (jobs.get("journal_error") is None and "error" not in poll
                and type(poll.get("requests")) is int and poll["requests"] == 0
                and type(poll.get("at")) is int and 0 <= time.time() - poll["at"] <= 30)

    def recently_proven(self, cid):
        presence = self.presence(cid)
        return (presence.get("result") == "proven" and type(presence.get("at")) is int
                and type(presence.get("height")) is int and presence["height"] > 0
                and 0 <= time.time() - presence["at"] <= 300)

    def await_first_presence(self):
        if self.env.get("DENDRA_GPU") != "on" or self.window.exists():
            return
        cid = self.container("miner")
        for _ in range(30):
            try:
                if self.recently_proven(cid):
                    return
            except ERRORS:
                pass
            time.sleep(10)

    def placement(self, cid, tries=3):
        # ollama ps queries /api/ps. A model not loaded yet gives no placement to correct.
        # ollama stop lets a running job finish, then the next one loads the whole model on the card.
        model = self.env.get("DENDRA_MODEL_ID", "")
        for _ in range(tries):
            lines = command("docker", "exec", cid, "ollama", "ps").splitlines()[1:]
            for line in lines:
                fields = line.split()
                if fields and fields[0] in (model, model + ":latest"):
                    if "CPU/GPU" in line:
                        command("docker", "exec", cid, "ollama", "stop", fields[0])
                    return
            time.sleep(2)

    def one(self, ident, fp, version, boot, ids):
        try:
            pids = command("docker", "top", ids["ollama"], "-eo", "pid").split()
            if not pids or pids[0] != "PID" or not all(p.isdigit() for p in pids[1:]):
                return unread("busy")
            if stable(self.smi, ident, set(pids[1:])) is None:
                return unread("busy")
            try:
                command("docker", "image", "inspect", "-f", "{{.Id}}", IMAGE)
            except subprocess.CalledProcessError:
                command("docker", "pull", IMAGE, timeout=120)
            if not self.recently_proven(ids["miner"]):
                return unread("busy")
            policies = {s: command("docker", "inspect", "-f", "{{.HostConfig.RestartPolicy.Name}}", cid)
                        for s, cid in ids.items()}
            if any(p not in ("always", "unless-stopped") for p in policies.values()):
                return unread("interrupted")
            blocks = self.blocks(ids["miner"])
            registration = blocks.get("registration", {}).get("state")
            if not self.queue_empty(blocks) or registration not in ("registered", "deferred"):
                return unread("busy")
        except ERRORS:
            return unread("no_toolkit")
        window = {"boot": boot, "pid": os.getpid(), "version": version, "fp": fp, "containers": ids,
                  "policies": policies, "worker": "dendra-memory-" + uuid.uuid4().hex,
                  "serving": registration == "registered"}
        atomic(self.window, window)
        try:
            return self.check(ident, window, set(pids[1:]))
        except subprocess.TimeoutExpired:
            return unread("timeout")
        except ERRORS:
            return unread("driver_lost")
        finally:
            self.recover(window)
            try:
                # A job that arrived during the check may have loaded its model beside the worker.
                self.placement(ids["ollama"], 30 if window.get("preempted") else 3)
            except ERRORS:
                print("Engine placement unread after the memory check.", file=sys.stderr)


class Slot(Kit):
    def __init__(self, directory, project, pinned):
        super().__init__(directory)
        self.project = project
        self.pinned = pinned
        # Docker retains the original compose directory on existing slots.
        self.working_dir = HERE.parent / "testnet-miner"
        self.env["DENDRA_GPU"] = "on" if self.env.get("DENDRA_HW_CARDS") == "gpu" else "off"

    def blocks(self, cid):
        return json.loads(command("docker", "exec", cid, "cat", "/tmp/dendra-miner-status.json"))

    def publish(self, report):
        # The reader holds only this slot's private volume. Its Python image has no Go CLI.
        store = """import os, sys, tempfile
directory = '/data/hw/memory'
os.makedirs(directory, mode=0o700, exist_ok=True)
with tempfile.NamedTemporaryFile(dir=directory, delete=False) as report:
    report.write(sys.stdin.buffer.read())
    report.flush()
    os.fsync(report.fileno())
os.replace(report.name, directory + '/result.json')
"""
        subprocess.run(["docker", "exec", "-i", self.container("hw-reader"), "python3", "-Ic", store],
                       input=json.dumps(report).encode(), check=True, timeout=20)


def legacy_slots(kit):
    # kit_update.sh holds the same directory lock as the node upgrade watcher.
    slots = []
    for line in command("bash", str(kit / "slots.sh"), "list").splitlines():
        _, project, status, pinned, _, directory = line.split("|")
        if status == "active":
            slots.append(Slot(Path(directory), project, pinned))
    return run_slots(slots)


def installed_slots(root):
    if "DENDRA_SLOT_CARDS" not in root.env:
        return [root]
    cards = root.env["DENDRA_SLOT_CARDS"].split(",")
    if len(cards) > 64 or len(set(cards)) != len(cards):
        raise ValueError(f"Read {len(cards)} slots. Check the settings for up to 64 distinct cards.")
    slots = []
    for index, ident in enumerate(cards):
        directory = root.dir if index == 0 else root.dir / "gpu" / str(index)
        if not (directory / ".env").is_file() or (directory / ".card-slot-paused").exists():
            continue
        kit = Kit(directory)
        suffix = f"-g{index}" if index else ""
        if kit.pinned != ident or kit.env.get("DENDRA_SLOT_SUFFIX") != suffix or kit.network != root.network:
            raise ValueError(f"Slot {index} does not match the installed card list. Check the slot settings.")
        kit.project += suffix
        slots.append(kit)
    return slots


def run_slots(slots, recover_only=False):
    # A previous window may belong to the last slot. Recover it before touching any other card.
    for slot in slots:
        try:
            slot.restore_window()
        except ERRORS:
            atomic(slot.dir / "memtest.ALERT", {"state": "not_read", "recovery_pending": slot.window.exists()})
            raise
    version = int((HERE.parents[1] / "docker/KIT_VERSION").read_text().splitlines()[0])
    if recover_only or any(slot.state(version).get("crashed") for slot in slots):
        return
    start = time.monotonic()
    retry = None
    for slot in slots:
        try:
            slot.run(start)
        except ERRORS:
            pending = slot.window.exists()
            atomic(slot.dir / "memtest.ALERT", {"state": "not_read", "recovery_pending": pending})
            if pending:
                raise
            continue
        state = slot.state(version)
        if state.get("crashed"):
            return
        at = retry_time(state)
        if at and (retry is None or at > retry):
            retry = at
    return retry


def pod(directory):
    # A rented pod has no Docker daemon. Its entry point runs this child before it starts Ollama.
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    version = int((HERE.parents[1] / "docker/KIT_VERSION").read_text().splitlines()[0])
    if version <= 0:
        raise ValueError("unreadable kit version")
    path = directory / f".memory-kit-{version}.json"
    state = read(path, {"results": {}, "attempts": {}})
    marker = directory / "memtest.window"
    boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
    previous = read(marker, None)
    if previous and previous["version"] == version:
        state["crashed"] = previous["boot"] != boot
        record(state, previous["fp"], unread("crashed_before" if state["crashed"] else "interrupted"))
        atomic(path, state)
    marker.unlink(missing_ok=True)
    try:
        cards = snapshot()
    except ERRORS:
        atomic(directory / "result.json", {"at": int(time.time()), "kit_version": version,
                                         "results": {}, "unread": "no_toolkit"})
        atomic(directory / "memtest.ALERT", unread("no_toolkit"))
        raise
    started = time.monotonic()
    for ident in cards:
        fp = fingerprint(ident)
        if not due(state, fp):
            continue
        if time.monotonic() - started >= 2 * DEADLINE:
            result = unread("budget")
        elif (baseline := stable("nvidia-smi", ident, set())) is None:
            result = unread("busy")
        else:
            atomic(marker, {"boot": boot, "version": version, "fp": fp, "pid": os.getpid()})
            try:
                output = subprocess.run([sys.executable, "-IB", str(HERE / "memtest.py"), ident],
                                        env={**os.environ, "CUDA_VISIBLE_DEVICES": ident}, check=True,
                                        capture_output=True, timeout=DEADLINE + 10)
                result = validate(json.loads(output.stdout))
            except subprocess.TimeoutExpired:
                result = unread("timeout")
            except subprocess.CalledProcessError as error:
                result = unread("timeout" if error.returncode == -14 else "interrupted")
            except ERRORS:
                result = unread("no_cuda")
            try:
                restored = stable("nvidia-smi", ident, set(), baseline)
            except ERRORS:
                restored = None
            if restored is None:
                result = unread("driver_lost")
                state["crashed"] = True
        card = cards[ident]
        result["index"] = card.index
        if card.driver_model in ("TCC", "WDDM"):
            result["wddm"] = card.driver_model == "WDDM"
        offset = overclock(card.index, ident)
        if offset is not None:
            result["overclock"] = offset
        record(state, fp, result, delay=60, started=marker.exists())
        atomic(path, state)
        marker.unlink(missing_ok=True)
    results = {fingerprint(i): state["results"].get(fingerprint(i), unread("crashed_before")) for i in cards}
    atomic(directory / "result.json", {"at": int(time.time()), "kit_version": version, "results": results})
    alerts = {fp: r for fp, r in results.items() if r["state"] != "passed"}
    if alerts:
        atomic(directory / "memtest.ALERT", alerts)
    else:
        (directory / "memtest.ALERT").unlink(missing_ok=True)
    if not state.get("crashed"):
        return retry_time(state)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--install", action="store_true")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--due", type=Path)
    mode.add_argument("--locked-slots", type=Path)
    mode.add_argument("--pod", type=Path)
    args = parser.parse_args()
    if args.install and args.due:
        kit = Kit(args.due)
        # Wait outside the update lock. A new identity may still be registering.
        time.sleep(2)
        try:
            kit.await_first_presence()
        except ERRORS:
            pass  # The locked pass records any unread service or inventory.
    for attempt in range(2):
        with machine_lock() as held:
            if not held:
                return
            retry = run(args)
        if not retry or attempt:
            return
        # Release both locks while waiting. The next visit checks the card, date and activity again.
        time.sleep(max(0, retry - time.time()))


def run(args):
    if args.locked_slots:
        return legacy_slots(args.locked_slots)
    if args.pod:
        return pod(args.pod)
    with (args.due / ".kit-update.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        kit = Kit(args.due)
        return run_slots(installed_slots(kit), (args.due / ".kit-update.pending").exists())


if __name__ == "__main__":
    try:
        main()
    except ERRORS:
        print("Memory check unread. Check the driver, Docker and memtest.window in the kit directory.", file=sys.stderr)
        sys.exit(3)
