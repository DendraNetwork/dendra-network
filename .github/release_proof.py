"""Read the battery verdict, the rehearsal run and the evidence carried by a signed tag."""
import base64
import hashlib
import json
import os
import tempfile
import time
from urllib.error import URLError
from urllib.request import Request, urlopen
import re
import subprocess
import sys
from datetime import datetime, timezone
from html.parser import HTMLParser
from pathlib import Path


def require(condition, message):
    if not condition:
        raise ValueError(message)


def fields(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, f"duplicate field {key}")
        result[key] = value
    return result


def decode(text):
    return json.loads(text, object_pairs_hook=fields)


def timestamp(value):
    require(isinstance(value, str) and re.fullmatch(r"[0-9]{4}(-[0-9]{2}){2}T[0-9]{2}(:[0-9]{2}){2}Z", value),
            "expected a UTC timestamp")
    return datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)


VERDICT_FIELDS = ("commit", "tree", "stages", "ok", "ko", "sk", "missing", "code", "finished_at")


def verify_runner(record):
    key = os.environ.get("DENDRA_BATTERY_PUBLIC_KEY", "").strip()
    require(re.fullmatch(r"ssh-ed25519 [A-Za-z0-9+/=]+(?: [^\r\n]*)?", key),
            "configure the trusted battery runner public key")
    data = "".join(f"{key}={record[key]}\n" for key in VERDICT_FIELDS).encode()
    with tempfile.TemporaryDirectory() as folder:
        allowed = Path(folder) / "allowed"
        sig = Path(folder) / "signature"
        allowed.write_text("battery " + key + "\n")
        sig.write_bytes(base64.b64decode(record["attestation"], validate=True))
        result = subprocess.run(["ssh-keygen", "-Y", "verify", "-I", "battery", "-n", "dendra-battery",
                                 "-f", allowed, "-s", sig], input=data, capture_output=True)
        require(result.returncode == 0, "invalid battery runner signature")


# R312 (owner, 2026-12-05): v1.0.2 is published from a battery whose skipped checks are counted but not required
# to be zero; reds, missing stages and the exit code stay zero. R315 (owner, 2026-12-06) extends this to v1.0.3, the
# installer fix of v1.0.2. From v1.0.4 a skip refuses again.
SKIPS_ALLOWED = ("v1.0.2", "v1.0.3")
# R313 (owner, 2026-12-06): v1.0.2 stands on the signed whole battery of the commit named here when every commit
# after it changes only the files listed below. The benches of the battery that read these files are replayed by hand
# on the sealed commit before the tag. R315 extends this to v1.0.3 with the files of its fix. From v1.0.4 the battery
# runs on the exact commit again.
REUSED_BATTERY = {"v1.0.2": "a9d50db75e91e604218f8c31cc1c6f1e6c1ed68e",
                  "v1.0.3": "a9d50db75e91e604218f8c31cc1c6f1e6c1ed68e"}
REUSE_FILES = (".github/workflows/release.yml", ".github/release_proof.py",
               "dendra/onchain-staging/test_v102_release_matrix.py",
               "dendra/onchain-staging/release_publication_cases.py",
               "chain/cmd/dendra-updater/equivalence_test.go", "chain/cmd/dendra-updater/lock_test.go",
               ".github/check_image.py")
# v1.0.3 adds the installer fix and its bench, the kit version, the release notes and the release script.
REUSE_FILES_BY_TAG = {"v1.0.2": REUSE_FILES,
                      "v1.0.3": REUSE_FILES + ("deploy/mainnet-miner/install.sh",
                                               "dendra/onchain-staging/dendra_mainnet_installer_test.sh",
                                               "docker/KIT_VERSION", "public-assets/CHANGELOG.md",
                                               "publish_release.sh")}
# Private planning documents of the source repository, which the public mirror does not carry, named by the
# SHA-256 of their path so that their names stay private.
REUSE_PRIVATE = frozenset({"0d9189938871284b4dbe14c8ca5d4239f18525d8ab5daa9a40f61e8fbd4ce39d",
                           "5cbb17d4587b3199554cd595de1019f8ce8bdc09a100d3e634887980b767c195",
                           "183eea62519ecbcdd78e53bbfc401b478fb3e01b1acfab33e8dc1057dde7e250"})
REUSE_PRIVATE_BY_TAG = {"v1.0.2": REUSE_PRIVATE,
                        "v1.0.3": REUSE_PRIVATE | {"210668cbe9558bffe4f21249751a22bb5930fb0b17b2e0a6776be306655dc65a",
                                                   "05ad64c366a1e471191b0e8a3ac267f820d5a10a5cd071cb3cdc55b79b8ee9be",
                                                   "7638c83c54c6459eee475df07e5ab1f2c093ac4e6e5bcff47300d5cc58fbbc47",
                                                   "45d6acb02c79c7b138192bc12c1bc7eec5cdecdd2040e04cbecfbc03ab5e8658",
                                                   "b8fe94beefcf7ab8edf180838d3d75faeca8394aab88429027c687490b61c430"}}


def tested_commit(repo, source, tag, identities):
    # A battery on the exact commit always decides; the reused one stands only where none ran on it.
    reused = REUSED_BATTERY.get(tag)
    if not reused or reused == source or source in identities:
        return source
    ancestor = subprocess.run(["git", "-C", repo, "merge-base", "--is-ancestor", reused, source], capture_output=True)
    require(ancestor.returncode == 0, f"the reused battery commit {reused} is not an ancestor of {source}")
    changed = subprocess.check_output(["git", "-C", repo, "-c", "diff.ignoreSubmodules=none", "diff-tree", "-r", "-z",
                                       "--no-renames", "--name-only", reused, source], text=True).split("\0")
    changed = [path for path in changed if path]
    outside = sorted(path for path in set(changed) if path not in REUSE_FILES_BY_TAG[tag] and
                     hashlib.sha256(path.encode()).hexdigest() not in REUSE_PRIVATE_BY_TAG[tag])
    require(not outside, "commits after the reused battery change " + ", ".join(outside))
    return reused


def green(record, tag=""):
    for key in ("commit", "tree"):
        require(re.fullmatch("[0-9a-f]{40}", record[key]), "invalid " + key)
    require(set(record) == {*VERDICT_FIELDS, "attestation"},
            "expected a complete battery verdict")
    for key in ("stages", "ok", "sk", "ko", "missing", "code"):
        require(re.fullmatch("0|[1-9][0-9]*", record[key]), "invalid " + key)
    require(int(record["stages"]) > 0 and int(record["ok"]) > 0 and
            all(record[key] == "0" for key in ("ko", "missing", "code")) and
            (record["sk"] == "0" or tag in SKIPS_ALLOWED), "battery is not green")
    verify_runner(record)
    return timestamp(record["finished_at"])


def planned_stages(repo, source):
    staging = Path("dendra/onchain-staging")
    with tempfile.NamedTemporaryFile() as plan:
        subprocess.run(["git", "-C", repo, "show", f"{source}:{staging}/dendra_tests_all.sh"],
                       stdout=plan, check=True)
        headings = subprocess.check_output(["bash", Path(repo) / staging / "dendra_battery_stages.sh",
                                            "list", plan.name]).splitlines()
    return len(headings)


def battery(repo, seal_path, base, tag=""):
    require(Path(seal_path).is_file(), "the mirror carries no seal")
    seal = fields(line.split("=", 1) for line in Path(seal_path).read_text().splitlines() if "=" in line)
    source = seal.get("source_commit", "")
    require(re.fullmatch("[0-9a-f]{40}", source) and "warning" not in seal, "seal names no committed source")
    obj = subprocess.run(["git", "-C", repo, "cat-file", "-t", source], capture_output=True, text=True)
    require(obj.returncode == 0 and obj.stdout.strip() == "commit", f"{source} is not a commit of {repo}")
    runs = sorted((Path(base) / "runs").glob("*"), reverse=True)
    require(runs, "no battery verdict under " + base)
    identities = {}
    for run in runs:
        marker = run / "source-commit"
        identities[run] = marker.read_text().strip() if marker.is_file() else ""
    # Only to learn whether a battery ran on the exact commit: the loop below still refuses, newest first, every run
    # it has to pass that it cannot identify, so an old run from before the marker existed stops nothing it never reached.
    tested = tested_commit(repo, source, tag, set(identities.values()))
    tree = subprocess.check_output(["git", "-C", repo, "rev-parse", tested + "^{tree}"], text=True).strip()
    for run in runs:
        path = run / "verdict.txt"
        identity = identities[run]
        require(re.fullmatch("[0-9a-f]{40}", identity), f"cannot identify battery run {run.name}")
        if identity != tested:
            continue
        try:
            require(not (run / "early-red.txt").exists(), "runner recorded an early failure")
            if not path.exists() and (run / "partial-verdict.txt").is_file():
                partial = fields(line.split("=", 1) for line in (run / "partial-verdict.txt").read_text().splitlines())
                require(partial["commit"] == tested and partial["tree"] == tree and partial["ko"] == partial["code"] == partial["missing"] == "0"
                        and re.fullmatch(r"[1-9][0-9]*/[1-9][0-9]*", partial["partial"]), "invalid partial run")
                continue
            require(path.is_file(), "runner did not finish")
            verdict = fields(line.split("=", 1) for line in path.read_text().splitlines())
            require(verdict["commit"] == tested, "run and verdict identify different commits")
            signature = path.with_suffix(".sig")
            require(signature.is_file(), "missing battery runner signature")
            verdict["attestation"] = base64.b64encode(signature.read_bytes()).decode()
            require(green(verdict, tag) <= datetime.now(timezone.utc), "battery completion is in the future")
            require(verdict["tree"] == tree, "wrong source tree")
            require(int(verdict["stages"]) == planned_stages(repo, tested), "stage count differs from the source plan")
        except (ValueError, KeyError) as err:
            raise ValueError(f"the newest battery verdict for {tested} is not green ({err})") from err
        content = seal.get("source_code_commit", "")
        version = Path(seal_path).with_name("VERSION").read_text().splitlines()
        require(re.fullmatch("[0-9a-f]{40}", content) and
                [line for line in version if line.startswith("source_commit=")] == ["source_commit=" + content],
                "source in VERSION differs from the generator's seal")
        require([line for line in version if line.startswith("build_source_commit=")] == ["build_source_commit=" + source],
                "build source in VERSION differs from the generator's seal")
        ancestor = subprocess.run(["git", "-C", repo, "merge-base", "--is-ancestor", content, source],
                                  capture_output=True)
        require(ancestor.returncode == 0, "source in VERSION is outside the tested source history")
        return verdict
    raise ValueError(f"no battery verdict on the exact commit {tested}")


def validate(receipt, tag, mirror, latest):
    require(receipt["release"] == tag and receipt["mirror"] == mirror and re.fullmatch("[0-9a-f]{40}", mirror),
            "receipt identifies another tag or mirror")
    finish = green(receipt["battery"], tag)
    run = receipt["rehearsal"]
    require(run["headSha"] == mirror, "rehearsal ran on another commit")
    require(run["status"] == "completed" and run["conclusion"] == "success", "rehearsal finished without success")
    require(type(run["databaseId"]) is int and run["databaseId"] > 0, "missing rehearsal databaseId")
    require(finish <= timestamp(run["startedAt"]) <= timestamp(run["updatedAt"]) <= latest,
            "expected battery completion, rehearsal start, rehearsal completion, then tag")
    return receipt


def make(tag, mirror, verdict, runs):
    run = next((r for r in runs if r["headSha"] == mirror), None)
    require(run and run["status"] == "completed", "not measured: release.yml has no completed run on this commit")
    return validate(dict(release=tag, mirror=mirror, battery=decode(verdict), rehearsal=run),
                    tag, mirror, datetime.now(timezone.utc))


class SignerPage(HTMLParser):
    void = set("area base br col embed hr img input link meta param source track wbr".split())

    def __init__(self):
        super().__init__()
        self.stack = []
        self.entries = []
        self.text = []

    def handle_starttag(self, tag, attrs):
        if tag in self.void:
            return
        attrs = dict(attrs)
        hidden = (tag in {"template", "script", "style", "noscript", "head"} or "hidden" in attrs or
                  attrs.get("aria-hidden") == "true" or
                  re.search(r"(?:display:\s*none|visibility:\s*hidden|opacity:\s*0(?:\D|$))", attrs.get("style", ""), re.I))
        self.stack.append((tag, hidden, tag == "code" and "data-release-signer" in attrs))
        if self.stack[-1][2]:
            self.entries.append("")

    def handle_data(self, text):
        if not any(hidden for _, hidden, _ in self.stack):
            self.text.append(text)
            if any(marked for _, _, marked in self.stack):
                self.entries[-1] += text

    def handle_endtag(self, tag):
        for index in reversed(range(len(self.stack))):
            if self.stack[index][0] == tag:
                del self.stack[index:]
                break


def check_entries(keys, marked, text):
    entries = []
    for line in Path(keys).read_text().splitlines():
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        principal, *words = line.split()
        index = next(i for i, word in enumerate(words) if re.match(r"(sk-|ssh-|ecdsa-)", word))
        blob = base64.b64decode(words[index + 1], validate=True)
        fingerprint = base64.b64encode(hashlib.sha256(blob).digest()).decode().rstrip("=")
        entries.append(f"{principal} SHA256:{fingerprint}")
    require(entries and sorted(marked) == sorted(entries), "verification page differs from docker/RELEASE_SIGNERS")
    fingerprints = set(re.findall(r"SHA256:[^\s<]+", text))
    require(fingerprints == {entry.split()[1] for entry in entries}, "unexpected displayed signing fingerprint")


def page(keys, html):
    view = SignerPage()
    view.feed(html)
    view.close()
    check_entries(keys, [entry.strip() for entry in view.entries], " ".join(view.text))


def driver_request(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    request = Request("http://127.0.0.1:9515" + path, data=data, method=method,
                      headers={"Content-Type": "application/json"})
    with urlopen(request, timeout=30) as reply:
        return json.load(reply)["value"]


def browser(keys, request=driver_request):
    options = {"goog:chromeOptions": {"args": ["--headless", "--disable-gpu"]}}
    for attempt in range(25):
        try:
            session = request("POST", "/session", {"capabilities": {"alwaysMatch": options}})["sessionId"]
            break
        except URLError:
            if attempt == 24:
                raise
            time.sleep(0.2)
    root = "/session/" + session
    try:
        request("POST", root + "/url", {"url": "https://dendranetwork.com/verification/"})
        def rendered(selector):
            elements = request("POST", root + "/elements", {"using": "css selector", "value": selector})
            return [request("GET", root + "/element/" + element["element-6066-11e4-a52e-4f735466cecf"] + "/text")
                    for element in elements]
        body, = rendered("body")
        check_entries(keys, rendered("code[data-release-signer]"), body)
    finally:
        request("DELETE", root)


def protected_tag(ruleset, tag):
    require(ruleset["target"] == "tag" and ruleset["enforcement"] == "active" and
            ruleset["bypass_actors"] == [], "expected active tag protection without bypass actors")
    refs = ruleset["conditions"]["ref_name"]
    require(refs["exclude"] == [] and set(refs["include"]) & {"~ALL", "refs/tags/v*", "refs/tags/" + tag},
            "tag ruleset must cover this release")
    require({"update", "deletion"} <= {rule["type"] for rule in ruleset["rules"]},
            "tag ruleset must prevent updates and deletions")


def main():
    mode, *args = sys.argv[1:]
    if mode == "battery":
        result = battery(*args)
    elif mode == "make":
        result = make(*args, decode(sys.stdin.read()))
    elif mode == "verify":
        tag, mirror, tag_time, version = args
        headers, separator, body = sys.stdin.read().partition("\n\n")
        require(separator and f"tag {tag}" in headers.splitlines() and f"object {mirror}" in headers.splitlines()
                and "type commit" in headers.splitlines(), "unexpected signed tag headers")
        border = "-" * 5
        payload, start, armor = body.partition(f"{border}BEGIN SSH SIGNATURE{border}\n")
        require(start and payload.endswith("\n") and re.fullmatch(rf"(?:[A-Za-z0-9+/=]+\n)+{border}END SSH SIGNATURE{border}\n?", armor),
                "expected one final SSH signature")
        lines = re.findall(r"^Release-proof: (.+)$", payload, flags=re.M)
        require(len(lines) == 1, "the signed tag must carry one release receipt")
        tagged = datetime.fromtimestamp(int(tag_time), timezone.utc)
        require(tagged <= datetime.now(timezone.utc), "tagger time is in the future")
        result = validate(decode(lines[0]), tag, mirror, tagged)
        sources = [line for line in Path(version).read_text().splitlines() if line.startswith("build_source_commit=")]
        attested = result["battery"]["commit"]
        require(sources == ["build_source_commit=" + attested] or
                (attested == REUSED_BATTERY.get(tag) and len(sources) == 1 and
                 re.fullmatch("build_source_commit=[0-9a-f]{40}", sources[0])), "receipt names another build source")
    elif mode == "archived":
        base, current = args
        receipt = decode(sys.stdin.read())
        attested = receipt["battery"]
        green(attested, receipt["release"])
        newest = decode(current)
        require(all(attested[key] == newest[key] for key in ("commit", "tree")), "tag carries another source verdict")
        expected = sorted(f"{key}={attested[key]}" for key in VERDICT_FIELDS)
        require(any(sorted(path.read_text().splitlines()) == expected
                    for path in (Path(base) / "runs").glob("*/verdict.txt")),
                "the battery verdict in the signed tag is missing from the archive")
        result = attested
    elif mode == "manifest":
        for path in args:
            require(re.fullmatch(rb"(?:[a-f0-9]{64}  [A-Za-z0-9._-]+\n)+", Path(path).read_bytes()),
                    f"invalid checksum row in {Path(path).name}")
        return
    elif mode == "protected-tag":
        protected_tag(decode(sys.stdin.read()), *args)
        return
    elif mode == "browser":
        browser(*args)
        return
    elif mode == "page":
        page(*args, sys.stdin.read())
        return
    else:
        raise ValueError("unknown release proof command")
    print(json.dumps(result, sort_keys=True, separators=(",", ":")))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, TypeError, IndexError, KeyError, OSError, StopIteration, subprocess.CalledProcessError) as error:
        sys.exit(f"Release proof refused: {error}")
