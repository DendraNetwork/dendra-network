#!/usr/bin/env python3
"""Exercise an immutable Linux image under its Compose credentials, without contacting any service."""
import argparse
import contextlib
import json
import os
import re
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from uuid import uuid4

HERE = Path(__file__).resolve().parent
PROFILES = json.loads((HERE / "image_profiles.json").read_text())
HELPER = "busybox@sha256:3c6ae8008e2c2eedd141725c30b20d9c36b026eb796688f88205845ef17aa213"
BB = "/.image-check/busybox"
CA = "/etc/ssl/certs/ca-certificates.crt"
BIN = "/usr/local/bin/"
SEARXNG = "/usr/local/searxng/"
GRAFANA_STARTUP_SECONDS = 240
SEARXNG_STARTUP_SECONDS = 120
# What the Go miner image ships; the cloud image copies it from there (docker/Dockerfile.cloud).
GO_MINER = ["/app/networks/mainnet.conf", "/app/networks/mainnet.conf.sig", "/app/networks/testnet.conf",
            "/app/RELEASE_SIGNERS", "/app/built-for/CONSENSUS_EPOCH", "/app/built-for/KIT_VERSION",
            "/app", BIN + "dendra-miner", BIN + "dendrad"]
PYTHON_MINER = ["/app", "/entrypoint.sh", BIN + "dendrad", BIN + "dendra-vrf", "/app/miner_selftest.py"]
INPUTS = {
    "chain": ["/go/bin/dendrad", "/go/bin/dendra-vrf", "/entrypoint-chain.sh"],
    "node": [BIN + "dendrad", BIN + "dendra-vrf", BIN + "dendra-miner", "/node-join.sh"],
    "miner": PYTHON_MINER + ["/app/built-for/KIT_VERSION", "/app/built-for/CONSENSUS_EPOCH"],
    "services": PYTHON_MINER,
    "cloud": GO_MINER + ["/opt/dendra/docker/cloud-start.sh", "/opt/dendra/deploy", "/etc/dendra/rented-host", "/bin/ollama"],
    "miner-go": GO_MINER,
    "gateway-go": [BIN + "dendra-gateway", BIN + "dendrad"], "relay-go": [BIN + "dendra-relay"],
    "accounts": [BIN + "dendra-accounts", BIN + "dendra-workload", BIN + "dendrad"],
    "gate": ["/dendra-rpc-gate"],
    "ollama": ["/bin/ollama"], "prometheus": ["/bin/prometheus", "/etc/prometheus/prometheus.yml"],
    "grafana": ["/usr/share/grafana/bin/grafana", "/usr/share/grafana/conf/defaults.ini"],
    "caddy": ["/usr/bin/caddy", "/etc/caddy/Caddyfile"],
    "searxng": [SEARXNG + ".venv/bin/granian", SEARXNG + "searx/webapp.py", SEARXNG + "searx/settings.yml"],
}
# Volumes that the kit hands to the user of the service. The engine's come from its engine-volumes initializer, whose
# own unassisted Docker copy-up and write are checked on the miner image (the volumes command). The search tool's
# gets its owner from the options of the volume.
OWNED_VOLUMES = {
    "ollama": ("/ollama/.ollama", "/engine-models", "/judge-models", "/model-store"),
    "searxng": ("/run/ask",),
}
# Volumes that the image declares and the service never writes. The kit covers them with folders in memory, which keep
# the owner of the image's own folders.
COVERED_VOLUMES = {"searxng": ("/etc/searxng", "/var/cache/searxng")}
# Images that open no TLS connection: their trust store is not an input.
NO_TLS_CLIENT = {
}
# Miner-go services that only read what they are given, by the verb or binary the Compose service runs: the
# command to start with `-h` and the name its usage text carries.
READERS = {
    "upnp": ([BIN + "dendra-miner", "upnp"], "dendra-miner upnp"),
    "p2p-witness": ([BIN + "dendra-miner", "p2p-witness"], "p2p-witness"),
    "observe-node": ([BIN + "dendra-miner", "observe-node"], "dendra-miner observe-node"),
    "inventory": ([BIN + "dendra-miner", "inventory"], "inventory"),
    "dendra-exporter": ([BIN + "dendra-exporter"], "dendra-exporter"),
    "dendra-observer": ([BIN + "dendra-observer"], "dendra-observer"),
    "search-door": ([BIN + "dendra-miner", "search-door"], "search-door"),
    "searcher": ([BIN + "dendra-miner", "searcher"], "dendra-miner searcher"),
}
# Permission checks run inside the image. POSIX root can bypass a missing traversal bit or read
# a root-only file: check those packaging mistakes explicitly, even for roles running as root.
READ = r'''
set -eu
b=$1; shift
fail() { echo "unreadable image path: $1" >&2; exit 31; }
for p do
    d=$p
    while [ "$d" != / ]; do
        if [ -d "$d" ]; then
            [ -x "$d" ] || fail "$d"
            m=$("$b" stat -L -c %a "$d") || fail "$d"
            [ $((0$m & 0111)) -ne 0 ] || fail "$d"
        fi
        d=${d%/*}; d=${d:-/}
    done
    if [ -d "$p" ]; then
        bad=$("$b" find "$p" \( -type d ! -perm -100 ! -perm -010 ! -perm -001 -o -type f -user 0 -perm 0400 \) -print) || fail "$p"
        [ -z "$bad" ] || fail "$bad"
        "$b" tar -cf /dev/null -C "$p" . || fail "$p"
    else
        [ -f "$p" ] && [ -r "$p" ] || fail "$p"
        [ "$("$b" stat -L -c '%u:%a' "$p")" != 0:400 ] || fail "$p"
        "$b" head -c 1 "$p" >/dev/null || fail "$p"
    fi
done
'''


def docker(*args, timeout=180, check=True):
    result = subprocess.run(["docker", *map(str, args)], capture_output=True, text=True, timeout=timeout)
    if check and result.returncode:
        raise RuntimeError(f"docker {args[0]} ({result.returncode}): {(result.stderr or result.stdout).strip()}")
    return result


def output(*args):
    return docker(*args).stdout.strip()


def ensure(ref):
    if not re.fullmatch(r"(?:[\w./:-]+@)?sha256:[0-9a-f]{64}", ref):
        raise ValueError(f"an immutable image digest is required: {ref}")
    if docker("image", "inspect", ref, check=False).returncode:
        if "@" not in ref:
            raise ValueError(f"local image ID unavailable: {ref}")
        docker("pull", ref, timeout=1200)
    return json.loads(output("image", "inspect", ref))[0]["Config"]


@contextlib.contextmanager
def container(image, flags, command, detached=True):
    name = "image-check-" + uuid4().hex
    try:
        docker("run", *(["-d"] if detached else []), "--name", name, "--network", "none", *flags, image, *command)
        yield name
    finally:
        docker("rm", "-fv", name, check=False)


def fixtures(path, target, category):
    if category == "secret":
        path.write_text("test-only-fabricated-credential-1234567890")
    elif target == "/data/config/dendra-miner.conf":
        path.write_text("network=mainnet\n")
    elif target == "/etc/dendra/Caddyfile":
        path.write_text(":8080 {\n respond /health ok\n}\n")
    elif target == "/etc/prometheus/dendra.yml":
        path.write_text("global:\n  scrape_interval: 30s\nrule_files: [/etc/prometheus/rules.yml]\n")
    elif target == "/etc/prometheus/rules.yml":
        path.write_text("groups: []\n")
    elif target == "/data/config/vrf_key":
        path.write_bytes(bytes(range(32)))
    else:
        path.mkdir()
        if target == "/run/dendra-secrets":
            password = path / "keyring-passphrase"
            password.write_text("disposable-image-bench")
            password.chmod(0o400)
            path.chmod(0o700)
        if target == "/run/dendra-accounts/keyring":
            (path / "fixture").write_text("disposable keyring input")
        if target == "/etc/grafana/dendra-provisioning":
            (path / "datasources").mkdir()
            (path / "datasources/bench.yml").write_text("apiVersion: 1\ndatasources: []\n")
    return [p.relative_to(path) for p in path.rglob("*") if p.is_file()] if path.is_dir() else []


@contextlib.contextmanager
def mounted(image, kind, profile, helper, work, file_override=None):
    flags = ["-v", f"{helper}:{BB}:ro", "--entrypoint", BB]
    if file_override:
        flags += ["-v", file_override]
    if kind == "gate":
        flags += ["-v", f"{work}/status:/.image-check/status:ro"]
    if profile["user"]:
        flags += ["--user", profile["user"]]
    if profile["ro"]:
        flags += ["--read-only"]
    for name, value in profile.get("env", {}).items():
        flags += ["-e", name + "=" + value]
    for field, opt in [("tmpfs", "--tmpfs"), ("security", "--security-opt"), ("drop", "--cap-drop")]:
        for value in profile[field]:
            flags += [opt, value]
    with tempfile.TemporaryDirectory(dir=work) as directory, contextlib.ExitStack() as stack:
        # Some fixtures contain private files owned by the service uid. Restore ownership in
        # this disposable directory before TemporaryDirectory removes it on success or failure.
        stack.callback(docker, "run", "--rm", "--network", "none", "-v", f"{directory}:/fixture", HELPER,
                       "sh", "-ec", 'chown -Rh "$1" /fixture; chmod -R u+rwX /fixture',
                       "cleanup", f"{os.getuid()}:{os.getgid()}")
        reads = list(COVERED_VOLUMES.get(kind, ()))
        writes = [path for path in (s.split(":")[0] for s in profile["tmpfs"]) if path not in reads]
        for i, mount in enumerate(profile["mounts"]):
            category, target, mode = mount.split()
            if category == "volume":
                source = output("volume", "create")
                stack.callback(docker, "volume", "rm", source)
                if profile["user"] and target in OWNED_VOLUMES.get(kind, ()):
                    docker("run", "--rm", "--network", "none", "-v", source + ":/store", HELPER, "chown",
                           profile["user"], "/store")
            else:
                source = Path(directory) / str(i)
                children = fixtures(source, target, category)
                reads += [target + "/" + str(child) for child in children]
                if profile["user"]:
                    docker("run", "--rm", "--network", "none", "-v", f"{directory}:/fixture", HELPER, "sh", "-ec",
                           'chown -R "$1" "$2"; if [ "$3" = secret ]; then chmod 0400 "$2"; fi',
                           "fixture", profile["user"], f"/fixture/{i}", category)
            flags += ["-v", f"{source}:{target}:{mode}"]
            (writes if mode == "rw" else reads).append(target)
        with container(image, flags, ["sleep", "600"]) as cid:
            def execute(*args):
                return output("exec", cid, *args)

            if profile["user"]:
                uid = execute(BB, "id", "-u")
                gid = execute(BB, "id", "-g")
                if f"{uid}:{gid}" != profile["user"]:
                    raise ValueError(f"unexpected container credentials {uid}:{gid}")
            for target in reads:
                execute(BB, "sh", "-ec", 'if [ -d "$1" ]; then [ -r "$1" ] && [ -x "$1" ]; '
                        'else [ -f "$1" ] && "$2" head -c 1 "$1" >/dev/null; fi', "read", target, BB)
            for target in writes:
                execute(BB, "sh", "-ec", 'f=$("$1" mktemp "$2/.image-check.XXXXXX"); echo ok >"$f"; "$1" rm "$f"',
                        "write", BB, target)
            yield cid, set(reads + writes)


def http(cid, url, expected, command, env=(), *, startup_seconds=30):
    args = ["docker", "exec", *[a for v in env for a in ("-e", v)], cid, *command]
    matches = expected if callable(expected) else lambda body: expected in body
    with tempfile.TemporaryFile() as logs, subprocess.Popen(args, stdout=logs, stderr=subprocess.STDOUT) as process:
        until = time.monotonic() + startup_seconds
        try:
            while time.monotonic() < until and process.poll() is None:
                try:
                    result = docker("exec", cid, BB, "wget", "-T", "2", "-qO-", "http://127.0.0.1:" + url,
                                    timeout=5, check=False)
                except subprocess.TimeoutExpired:
                    continue
                if result.returncode == 0 and matches(result.stdout) and process.poll() is None:
                    return
                time.sleep(0.3)
            status = process.poll()
            reason = (f"process exited ({status})" if status is not None else
                      f"process still running after {startup_seconds}s")
            size = os.fstat(logs.fileno()).st_size
            tail = os.pread(logs.fileno(), min(size, 4096), max(0, size - 4096)).decode(errors="replace").strip()
            raise RuntimeError(f"no expected response from {url} after starting {command[0]}: {reason}\n{tail}")
        finally:
            if process.poll() is None:
                process.kill()


def grafana_ready(body):
    try:
        health = json.loads(body)
    except ValueError:
        return False
    return isinstance(health, dict) and health.get("database") == "ok"


def node_compose(root):
    compose = root / "deploy/node-kit/docker-compose.yml"
    with compose.open("rb") as stream:
        if not stream.read(1):
            raise ValueError(f"{compose} is empty")
    return compose


def check_node_startup(cid, entry, mounts):
    if "volume /root/.dendra ro" in mounts:
        compose = node_compose(HERE.parent)
        model = json.loads(output("compose", "--env-file", "/dev/null", "-f", compose,
                                  "config", "--format", "json", "preflight"))
        shell, options, script = model["services"]["preflight"]["entrypoint"]
        result = docker("exec", "-e", "DENDRA_ADOPT_EXISTING_HOME=0", "-e", "DENDRA_PROJECT_NAME=image-check",
                        cid, shell, options, script.replace("$$", "$"), check=False)
        if result.returncode != 0 or "-> new node, continuing." not in result.stdout:
            raise RuntimeError(f"node preflight did not accept a fresh volume ({result.returncode}): "
                               f"{(result.stderr or result.stdout).strip()}")
    elif "volume /root/.dendra rw" in mounts:
        if entry != ["/node-join.sh"]:
            raise ValueError("the testnet node image has no join entrypoint")
        result = docker("exec", "-e", "CHAIN_ID=", cid, *entry, check=False)
        if result.returncode != 1 or "[node] FATAL: CHAIN_ID is not set in the kit .env" not in result.stdout:
            raise RuntimeError(f"node join did not reach its missing CHAIN_ID check ({result.returncode}): "
                               f"{(result.stderr or result.stdout).strip()}")


def check_engine_volumes(cid, engine_image):
    """Boot the pinned engine on each volume that the unprivileged miner just initialized."""
    ensure(engine_image)
    volumes = {m["Destination"]: m["Name"] for m in json.loads(output("inspect", cid))[0]["Mounts"]
               if m["Type"] == "volume"}
    for destination in ("/data/models/engine", "/data/models/judge"):
        flags = ["--user", "65532:65532", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
                 "-e", "HOME=/ollama", "-v", volumes[destination] + ":/ollama/.ollama"]
        with container(engine_image, flags, ["serve"]) as engine:
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                reply = docker("exec", engine, "/bin/ollama", "list", check=False)
                if reply.returncode == 0 and "NAME" in reply.stdout:
                    break
                time.sleep(0.3)
            else:
                raise RuntimeError(f"Ollama could not use the volume initialized at {destination}")


def smoke(kind, config, cid, targets, profile):
    def run(*cmd):
        return output("exec", cid, *cmd)

    entry = config.get("Entrypoint") or []
    if entry:
        if entry[0].startswith("/"):
            run(BB, "test", "-x", entry[0])
        else:
            run(BB, "sh", "-ec", 'command -v "$1"', "entry", entry[0])
    def image_health():
        test = (config.get("Healthcheck") or {}).get("Test", [])
        if len(test) < 2 or test[0] != "CMD":
            raise ValueError(f"{kind} has no executable image health check")
        return test[1:]

    def require_unhealthy(command):
        result = docker("exec", cid, *command, check=False)
        if result.returncode != 1:
            raise ValueError(f"{kind} health without a heartbeat returned {result.returncode}")

    if kind == "node" and profile.get("runs") == "upnp":
        # The node kit's router runs `dendra-miner upnp` from the node image under uid 65532 with a read-only root:
        # that binary must execute there and reach its flag parser.
        usage = docker("exec", cid, BIN + "dendra-miner", "upnp", "-h", check=False).stderr.lower()
        if "usage of dendra-miner upnp" not in usage:
            raise ValueError("the node router verb did not reach its flag parser")
    elif kind in ("chain", "services", "miner", "node"):
        client = ["dendrad", "version"]
        if kind == "node" and "/root/.dendra" in targets:
            client += ["--home", "/tmp/image-check-client"]
        if not run(*client).strip():
            raise ValueError("dendrad returned an empty version")
        if kind == "node":
            check_node_startup(cid, entry, profile["mounts"])
        if kind in ("miner", "services"):
            run("/entrypoint.sh", "cli", "--help")
            health = ["python3", "/app/miner_selftest.py", "--heartbeat"] if kind == "services" else image_health()
            require_unhealthy(health)
            run("python3", "-c", 'import time,json; json.dump({"written_at":int(time.time())},'
                'open("/tmp/dendra-miner-status.json","w"))')
            if not run(*health).startswith("healthy:"):
                raise ValueError("the Python health check did not report a fresh heartbeat")
    elif kind == "cloud":
        if not run(BIN + "dendrad", "version", "--home", "/tmp/image-check-client"):
            raise ValueError("dendrad returned an empty version")
        require_unhealthy(image_health())
        # Without a payout address the entry point refuses before it touches anything: it must get that far.
        result = docker("exec", cid, *entry, check=False)
        if result.returncode != 2 or "DENDRA_CLOUD_STATE=refused" not in result.stdout:
            raise ValueError(f"the cloud entry point did not refuse a missing payout address ({result.returncode}): "
                             f"{(result.stderr or result.stdout).strip()}")
    elif kind == "miner-go":
        if profile.get("command", [])[:1] == ["node-init"]:
            if not run(BIN + "dendrad", "version", "--home", "/tmp/image-check-client"):
                raise ValueError("dendrad returned an empty version")
        if "/data/config/dendra-miner.conf" in targets:
            if "Usage of" not in docker("exec", cid, *entry, "-h").stderr:
                raise ValueError("no response from the miner after loading its signed network")
            health = image_health()
            require_unhealthy(health)
            status = {"schema": 1, "written_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                      "tasks": [{"core": True, "running": True}]}
            run(BB, "sh", "-ec", 'echo "$1" > /data/state/status.json', "fixture", json.dumps(status))
            run(*health)
        elif "/data/models/engine" in targets:
            run(*entry, "volumes", "/data/models/engine", "/data/models/judge")
            check_engine_volumes(cid, profile["engine_image"])
        elif profile.get("runs") == "node-rpc-forward":
            # The node RPC relay has no flag parser and writes nothing but its socket: an unknown mode must reach
            # its own refusal (exit 2) as the service's user, without a hardware probe it never runs.
            result = docker("exec", cid, BIN + "dendra-miner", "node-rpc-forward", "image-check", check=False)
            if result.returncode != 2:
                raise ValueError(f"node-rpc-forward did not refuse an unknown mode ({result.returncode}): "
                                 f"{(result.stderr or result.stdout).strip()}")
        elif profile.get("runs") in READERS:
            # These services read the state or keys they are given and need nothing writable beside them: the
            # binary must execute as the service's user and reach its flag parser.
            argv, name = READERS[profile["runs"]]
            usage = docker("exec", cid, *argv, "-h", check=False).stderr.lower()
            if not any(head + name in usage for head in ("usage of ", "usage: ")):
                raise ValueError(f"{profile['runs']} did not reach its flag parser")
        else:
            run(*entry, "probe", "--hw", "--once", "--out", "/data/hw")
    elif kind == "gateway-go":
        key = next(t for t in targets if t.endswith("api_key"))
        http(cid, "8651/health", '"dendra-gateway"', entry,
             ["DENDRA_FREE_TIER=0", "DENDRA_PUBLIC=1", "DENDRA_REQUIRE_FILTER=1",
              "DENDRA_GW_HOST=" + ("0.0.0.0" if "/data/quota" in targets else "127.0.0.1"), "DENDRA_API_KEY_FILE=" + key,
              "DENDRA_RELAY_TOKEN_FILE=/run/secrets/relay_token"])
    elif kind == "relay-go":
        http(cid, "8645/list", '"req"', entry + ["8645"],
             ["DENDRA_PUBLIC=1", "DENDRA_RELAY_HOST=0.0.0.0", "DENDRA_RELAY_SIGN=enforce",
              "DENDRA_RELAY_REGISTRY=http://127.0.0.1:9", "DENDRA_REQUEST_PRICE_UDNDR=1000",
              "DENDRA_RELAY_TOKEN_FILE=/run/secrets/relay_token"])
    elif kind == "gate":
        # A local response travels through both the gate and the upstream socket.
        docker("exec", "-d", cid, BB, "httpd", "-f", "-p", "26657", "-h", "/.image-check")
        http(cid, "26757/status", "fixture", entry)
    elif kind == "accounts":
        binary = "dendra-workload" if "/run/secrets/workload_api_key" in targets else "dendra-accounts"
        if not run(*(entry if binary == "dendra-accounts" else [BIN + binary]), "--version").startswith(binary + " "):
            raise ValueError("missing version from " + binary)
    elif kind == "ollama":
        if "entrypoint" in profile:
            if run(*profile["entrypoint"], "echo shell-started") != "shell-started":
                raise ValueError("the Ollama service entrypoint did not execute its command")
        if targets & {"/ollama/.ollama", "/root/.ollama"}:
            home = "/ollama" if "/ollama/.ollama" in targets else "/root"
            http(cid, "11434/api/version", '"version"', entry + ["serve"], ["HOME=" + home])
        else:
            if "version" not in run(*entry, "--version"):
                raise ValueError("Ollama returned no version")
    elif kind == "caddy":
        http(cid, "8080/health", "ok", profile["command"])
    elif kind == "prometheus":
        http(cid, "9090/-/healthy", "Healthy", entry + profile["command"])
    elif kind == "grafana":
        http(cid, "3000/api/health", grafana_ready, entry, startup_seconds=GRAFANA_STARTUP_SECONDS)
    elif kind == "searxng":
        # The command of the service, on a port instead of its socket, with the settings of the image.
        http(cid, "8080/healthz", "OK", profile["entrypoint"],
             ["GRANIAN_HOST=127.0.0.1", "SEARXNG_SECRET=image-check"], startup_seconds=SEARXNG_STARTUP_SECONDS)
    else:
        raise ValueError(f"no startup check for {kind}")


def test_node_shell(image, config, helper, work):
    for mode, diagnosis in (("ro", "node preflight did not accept a fresh volume"),
                            ("rw", "node join did not reach its missing CHAIN_ID check")):
        profile = next(p for p in PROFILES["node"] if f"volume /root/.dendra {mode}" in p["mounts"])
        with mounted(image, "node", profile, helper, work) as (cid, targets):
            docker("exec", cid, BB, "chmod", "0644", "/bin/sh")
            try:
                smoke("node", config, cid, targets, profile)
            except RuntimeError as error:
                if diagnosis not in str(error) or "permission denied" not in str(error):
                    raise
                print(f"EXPECTED_RED node 0644 /bin/sh {mode}: {error}", flush=True)
                continue
            raise ValueError(f"node {mode} still passes with a non-executable /bin/sh")


def check_ca_bundle(cid, work):
    with tempfile.NamedTemporaryFile(dir=work) as bundle:
        subprocess.run(["docker", "exec", cid, BB, "cat", CA], stdout=bundle, check=True, timeout=30)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        try:
            context.load_verify_locations(cafile=bundle.name)
        except ssl.SSLError as error:
            raise ValueError(f"unreadable CA bundle: {error}") from error
        if not context.cert_store_stats()["x509_ca"]:
            raise ValueError("the image trust store contains no CA certificates")


def test_packaging(kind, bare, work, verify_profile):
    profiles = PROFILES[kind]
    if kind == "miner-go":
        path = BIN + "dendrad"
        profiles = [next(p for p in profiles if p.get("command", [])[:1] == ["node-init"])]
    elif kind == "ollama":
        path = "/bin/sh"
        profiles = [p for p in profiles if "entrypoint" in p]
        if not profiles:
            raise ValueError("no Ollama service entrypoint to test")
    elif kind == "gate":
        path = CA
    else:
        return

    fixture = Path(work) / "damaged-file"
    docker("cp", "-L", bare + ":" + path, fixture)
    if path == CA:
        header = next(line for line in fixture.read_bytes().splitlines() if line.endswith(b"BEGIN CERTIFICATE-----"))
        fixture.write_bytes(header + b"\n")
        diagnostic = "unreadable CA bundle"
    else:
        diagnostic = "permission denied"
    fixture.chmod(0o644)
    for profile in profiles:
        try:
            verify_profile(profile, f"{fixture}:{path}:ro")
        except (RuntimeError, ValueError) as error:
            if diagnostic not in str(error) or (path != CA and path not in str(error)):
                raise
            print(f"EXPECTED_RED {kind} {path} user={profile['user'] or 'default'} mounts={profile['mounts']}: {error}",
                  flush=True)
        else:
            raise ValueError(f"{kind} passed with a damaged {path}")


def check_profiles(kind, root):
    profiles = PROFILES[kind]
    if not profiles or kind not in INPUTS:
        raise ValueError("the image has no runtime profiles or inputs")
    with tempfile.TemporaryDirectory() as work:
        for i, profile in enumerate(profiles):
            directory = Path(work) / str(i)
            directory.mkdir()
            for field in ("tmpfs", "security", "drop"):
                if not isinstance(profile[field], list):
                    raise ValueError(f"profile {i + 1} has invalid {field}")
            if profile["user"] and not re.fullmatch(r"\d+:\d+", profile["user"]):
                raise ValueError(f"profile {i + 1} has invalid credentials")
            if kind == "node" and "volume /root/.dendra ro" in profile["mounts"]:
                node_compose(root)
            targets = set()
            for index, mount in enumerate(profile["mounts"]):
                category, target, mode = mount.split()
                if category not in ("bind", "secret", "volume") or not target.startswith("/") or mode not in ("ro", "rw"):
                    raise ValueError(f"profile {i + 1} has invalid mount {mount}")
                if target in targets:
                    raise ValueError(f"profile {i + 1} repeats mount {target}")
                targets.add(target)
                if category != "volume":
                    fixtures(directory / str(index), target, category)


def check(kind, image, sabotage):
    config = ensure(image)
    ensure(HELPER)
    with tempfile.TemporaryDirectory() as work:
        helper = Path(work) / "busybox"
        seed = output("create", HELPER)
        try:
            docker("cp", seed + ":/bin/busybox", helper)
        finally:
            docker("rm", "-v", seed)
        helper.chmod(0o755)
        inputs = INPUTS[kind] + ([] if kind in NO_TLS_CLIENT else [CA])

        def verify_profile(profile, file_override=None):
            with mounted(image, kind, profile, helper, work, file_override) as (cid, targets):
                docker("exec", cid, BB, "sh", "-c", READ, "audit", BB, *inputs)
                if kind not in NO_TLS_CLIENT:
                    check_ca_bundle(cid, work)
                smoke(kind, config, cid, targets, profile)

        helper_flags = ["-v", f"{helper}:{BB}:ro", "--entrypoint", BB]
        if kind == "gate":
            reply = Path(work) / "status"
            reply.write_text("fixture\n")
            reply.chmod(0o644)
        with container(image, ["--user", "0:0", *helper_flags], ["sleep", "600"]) as bare:
            if kind in ("miner", "services"):
                # The public tree renames several scripts. Check the names that this image actually dispatches.
                dispatcher = output("exec", bare, BB, "cat", "/entrypoint.sh")
                scripts = set(re.findall(r"\bpython3 +([\w-]+\.py)\b", dispatcher))
                if not scripts:
                    raise ValueError("the Python entrypoint names no service scripts")
                inputs.extend("/app/" + name for name in sorted(scripts))
            if sabotage:
                target = INPUTS[kind][0]
                if kind in ("miner-go", "cloud"):
                    target = "/app/networks/mainnet.conf"
                if kind in ("services", "miner"):
                    target = "/app/miner_selftest.py"
                directory = str(Path(target).parent)
                if directory == "/":
                    directory = str(Path(CA).parent)
                user = PROFILES[kind][0]["user"] or config.get("User") or "0"
                docker("exec", "--user", user, bare, BB, "sh", "-c", READ, "audit", BB, *inputs)
                for path, mode in [(directory, "0444"), (target, "0400")]:
                    old, owner = output("exec", bare, BB, "stat", "-Lc", "%a %u:%g", path).split()
                    docker("exec", bare, BB, "chown", "0:0", path)
                    docker("exec", bare, BB, "chmod", mode, path)
                    # Count only the targeted permission error, never a failed Docker command.
                    result = docker("exec", "--user", user, bare, BB, "sh", "-c", READ, "audit", BB, *inputs, check=False)
                    if result.returncode != 31 or f"unreadable image path: {path}" not in result.stderr:
                        raise ValueError(f"sabotage of {path} was not detected: {result.stderr}")
                    print(f"EXPECTED_RED {kind} {mode} {path}", flush=True)
                    docker("exec", bare, BB, "chown", owner, path)
                    docker("exec", bare, BB, "chmod", old, path)
                if kind == "node":
                    test_node_shell(image, config, helper, work)
                test_packaging(kind, bare, work, verify_profile)
                return
            # Bind mounts may supply operator data, but cannot conceal any image file. Empty directories under the
            # target (the mount points of the kit's named volumes, such as /data/hw or /data/keys) hold nothing.
            binds = {m.split()[1] for p in PROFILES[kind] for m in p["mounts"] if not m.startswith("volume ")}
            for target in sorted(binds):
                docker("exec", bare, BB, "sh", "-ec", '''
                    if [ -d "$1" ]; then files=$("$2" find "$1" ! -type d); [ -z "$files" ] && exit 0
                    elif [ ! -e "$1" ] && [ ! -L "$1" ]; then exit 0; fi
                    echo "a bind mount would hide shipped content at $1" >&2; exit 1''', "bind", target, BB)
        for profile in PROFILES[kind]:
            verify_profile(profile)
            print(f"IMAGE_PROFILE_OK {kind} user={profile['user'] or config.get('User') or '0'} mounts={len(profile['mounts'])}", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("kind", help="image profile or release repository basename")
    parser.add_argument("digest", nargs="?")
    parser.add_argument("--static", action="store_true", help="check the runtime profiles and fixtures without Docker")
    parser.add_argument("--sabotage", action="store_true")
    args = parser.parse_args()
    root = HERE.parent
    if args.kind.startswith("dendra-"):
        role = args.kind.removeprefix("dendra-")
        args.kind = {"gateway": "gateway-go", "relay": "relay-go", "rpc-gate": "gate", "miner-cloud": "cloud"}.get(role, role)
    if args.kind not in PROFILES:
        parser.error("unknown image profile")
    if args.static == bool(args.digest) or (args.static and args.sabotage):
        parser.error("supply one image digest or --static")
    try:
        if args.static:
            check_profiles(args.kind, root)
            print(f"IMAGE_PROFILES {args.kind} ok")
            sys.exit(0)
        check(args.kind, args.digest, args.sabotage)
    except (OSError, ValueError, TypeError, KeyError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(f"IMAGE_RUNTIME {args.kind} ko=1: {error}")
    print(f"IMAGE_RUNTIME {args.kind} ko=0")
