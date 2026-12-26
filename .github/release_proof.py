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


def green(record):
    for key in ("commit", "tree"):
        require(re.fullmatch("[0-9a-f]{40}", record[key]), "invalid " + key)
    require(set(record) == {*VERDICT_FIELDS, "attestation"},
            "expected a complete battery verdict")
    for key in ("stages", "ok", "sk", "ko", "missing", "code"):
        require(re.fullmatch("0|[1-9][0-9]*", record[key]), "invalid " + key)
    require(int(record["stages"]) > 0 and int(record["ok"]) > 0 and
            all(record[key] == "0" for key in ("ko", "sk", "missing", "code")), "battery is not green")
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


NO_BATTERY = "no battery verdict on the exact commit, or on an ancestor with the same files: "


class MissingBattery(ValueError):
    pass


class UnusableBattery(ValueError):
    """The recorded run cannot serve as proof. A fresh full run can replace it."""


STEERING_LIST = "dendra/ops/steering-files.txt"
# What `chantier.sh close` writes besides steering files: the sheet and the folder of the chantier (docs/chantiers/<id>.md
# and <id>/, moved under clos/) and the page of closed chantiers. The mirror publishes none of them, and closing a chantier
# after its battery must not void that battery. Nothing else of docs/ is here.
CLOSE_WRITES = ("docs/chantiers/", "docs/CHANTIERS-TERMINES.md")


def steering_entries(repo, commit):
    """The steering list as the commit holds it: one file, or one folder ending in a slash, per line."""
    listed = subprocess.run(["git", "-C", repo, "show", f"{commit}:{STEERING_LIST}"], capture_output=True)
    require(listed.returncode == 0, f"{commit} carries no {STEERING_LIST}")
    entries = [line.rstrip("\r") for line in listed.stdout.decode().splitlines() if line.strip() and not line.startswith("#")]
    require(entries, f"{STEERING_LIST} of {commit} lists nothing")
    return entries


def unpublished_text(path):
    """The only places a steering entry may open: docs/, a Markdown file of the root, the list of known flaky benches.
    An entry such as `dendra/` in the list of the played commit covers nothing more."""
    return path.startswith("docs/") or re.fullmatch(r"[^/]+\.md", path) is not None or path == "dendra/ops/intermittents.tsv"


def named_by_code(repo, commit, paths):
    """Those of these paths that a code line of the commit names: a bench reads them, so a change there is one that
    the battery did not play. Comment lines do not count, and neither does a path that a program builds by parts."""
    if not paths:
        return []
    asked = [part for path in paths for part in ("-e", path)]
    found = subprocess.run(["git", "-C", repo, "grep", "-hIF", *asked, commit, "--", ".", ":(exclude)docs", ":(exclude)*.md"],
                           capture_output=True)
    require(found.returncode in (0, 1), f"cannot read which files the code of {commit} names")
    lines = [line for line in found.stdout.decode(errors="replace").splitlines() if not re.match(r"\s*(#|//|\*)", line)]
    return [path for path in paths if any(path in line for line in lines)]


def lines_reading(repo, commit, path):
    """The code lines that name this sheet of a chantier, or its folder (then the path ends with a slash), as `file:line`,
    for the one who has to move it. A script may keep the folder in a variable without its slash, or give the parts of the
    path one by one, so the parent and the name are looked for together. Comment lines do not count."""
    parent, name = path.rstrip("/").split("/")[-2:]
    found = subprocess.run(["git", "-C", repo, "grep", "-nIF", "-e", parent, "--and", "-e", name, commit, "--", ".", ":(exclude)docs", ":(exclude)*.md"],
                           capture_output=True)
    require(found.returncode in (0, 1), f"cannot read which files the code of {commit} names")
    end = r"(?![\w-]|\.md\b)" if path.endswith("/") else r"(?![\w-])"
    named = re.compile(re.escape(parent) + r"""["']?\s*[,/]\s*["']?""" + re.escape(name) + end)
    rows = [row.removeprefix(f"{commit}:").split(":", 2) for row in found.stdout.decode(errors="replace").splitlines()]
    return [f"{row[0]}:{row[1]}" for row in rows if named.search(row[-1]) and not re.match(r"\s*(#|//|\*)", row[-1])]


def steering(entries, path):
    return any(path.startswith(entry) if entry.endswith("/") else path == entry for entry in entries)


def tested_delta(repo, tested, source):
    """The paths in which a commit that a battery played differs from the source: none when both hold the same
    files. Refused unless the played commit is the source or one of its ancestors, and every path that differs is a
    steering file of the played commit or a file that closing a chantier writes (CLOSE_WRITES). The mirror publishes
    none of them (build_public_repo.sh), so the files that a release carries are the files that the battery played."""
    require(re.fullmatch("[0-9a-f]{40}", tested) and re.fullmatch("[0-9a-f]{40}", source), "expected two commits")
    if tested == source:
        return []
    kind = subprocess.run(["git", "-C", repo, "cat-file", "-t", tested], capture_output=True, text=True)
    require(kind.returncode == 0 and kind.stdout.strip() == "commit", f"{tested} is not a commit of {repo}")
    ancestor = subprocess.run(["git", "-C", repo, "merge-base", "--is-ancestor", tested, source], capture_output=True)
    require(ancestor.returncode == 0, f"{tested} is not an ancestor of {source}")
    entries = steering_entries(repo, tested) + list(CLOSE_WRITES)
    diff = subprocess.run(["git", "-C", repo, "diff", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", tested, source],
                          capture_output=True)
    require(diff.returncode == 0, f"cannot compare {tested} with {source}")
    changed = sorted(path for path in diff.stdout.decode().split("\0") if path)
    outside = [path for path in changed if not (steering(entries, path) and unpublished_text(path))]
    require(not outside, f"{source} differs from the tested {tested} by files that are neither steering files nor written when a chantier closes: {', '.join(outside[:5])}")
    read = named_by_code(repo, tested, [path for path in changed if path.startswith("docs/chantiers/")])
    require(not read, f"the code of {tested} reads files that changed after its battery: {', '.join(read[:5])}")
    return changed


def covers(repo, tested, source):
    """Whether a battery that played the commit `tested` serves the release of `source`."""
    if tested is None:
        return False
    try:
        tested_delta(repo, tested, source)
    except ValueError:
        return False
    return True


def source_note(repo, verdict, version):
    """What a receipt records when the battery played another commit than the one the mirror was built from."""
    lines = [line for line in Path(version).read_text().splitlines() if line.startswith("build_source_commit=")]
    require(len(lines) == 1 and re.fullmatch("[0-9a-f]{40}", lines[0].split("=", 1)[1]), "VERSION names no single build source")
    source = lines[0].split("=", 1)[1]
    require(re.fullmatch("[0-9a-f]{40}", verdict["commit"]), "invalid commit")
    if verdict["commit"] == source:
        return None
    return dict(commit=source, changed=tested_delta(repo, verdict["commit"], source))


def check_source(note, tested):
    require(isinstance(note, dict) and set(note) == {"commit", "changed"}, "invalid source note")
    require(re.fullmatch("[0-9a-f]{40}", str(note["commit"])) and note["commit"] != tested,
            "the source note names the tested commit or no commit")
    changed = note["changed"]
    require(isinstance(changed, list) and all(isinstance(path, str) and path and "\0" not in path and not path.startswith("/")
                                              and ".." not in path.split("/") for path in changed)
            and changed == sorted(set(changed)), "invalid list of steering files in the source note")
    outside = [path for path in changed if not unpublished_text(path)]
    require(not outside, "the source note names files that are not steering files: " + ", ".join(outside[:5]))


def skipped_benches(run, count):
    log = run / "merged.log"
    marker = "   \u26a0 SAUT\u00c9"
    names = [line[len(marker):].strip() for line in log.read_text(errors="replace").splitlines()
             if line.startswith(marker)] if log.is_file() else []
    for name in names:
        print("SKIPPED " + name)
    require(len(names) >= count and all(names), "the battery log does not name every skipped bench")


def run_source(run):
    marker = run / "source-commit"
    try:
        identity = marker.read_text().strip()
    except FileNotFoundError:
        require(not marker.is_symlink(), f"cannot read battery run {run.name}")
        return None
    require(re.fullmatch("[0-9a-f]{40}", identity), f"cannot identify battery run {run.name}")
    return identity


def source_battery(repo, source, base, *, preflight=False):
    require(re.fullmatch("[0-9a-f]{40}", source), "expected a committed source")
    obj = subprocess.run(["git", "-C", repo, "cat-file", "-t", source], capture_output=True, text=True)
    require(obj.returncode == 0 and obj.stdout.strip() == "commit", f"{source} is not a commit of {repo}")
    try:
        runs = sorted((Path(base) / "runs").iterdir(), reverse=True)
    except FileNotFoundError:
        runs = []
    if not runs:
        raise MissingBattery("no battery verdict under " + base)
    # A battery serves the source when it played the source itself, or an ancestor with the same files (a wave plays
    # its own head, then the trunk takes it by a merge commit and steering files move on): tested_delta.
    # Only to learn whether such a battery ran: the loop below still refuses, newest first, every run it has to pass
    # that it cannot identify, so an old run from before the marker existed stops nothing it never reached.
    if preflight and not any(covers(repo, run_source(run), source) for run in runs):
        raise MissingBattery(NO_BATTERY + source)
    for run in runs:
        path = run / "verdict.txt"
        identity = run_source(run)
        if identity is None:
            raise UnusableBattery(f"cannot identify battery run {run.name} without its source-commit marker")
        if not covers(repo, identity, source):
            continue
        tree = subprocess.check_output(["git", "-C", repo, "rev-parse", identity + "^{tree}"], text=True).strip()
        try:
            require(not (run / "early-red.txt").exists(), "runner recorded an early failure")
            if not path.exists() and (run / "partial-verdict.txt").is_file():
                partial = fields(line.split("=", 1) for line in (run / "partial-verdict.txt").read_text().splitlines())
                require(partial["commit"] == identity and partial["tree"] == tree and partial["ko"] == partial["code"] == partial["missing"] == "0"
                        and re.fullmatch(r"[1-9][0-9]*/[1-9][0-9]*", partial["partial"]), "invalid partial run")
                continue
            require(path.is_file(), "runner did not finish")
            verdict = fields(line.split("=", 1) for line in path.read_text().splitlines())
            require(verdict["commit"] == identity, "run and verdict identify different commits")
            if preflight and re.fullmatch(r"[1-9][0-9]*", verdict.get("sk", "")):
                skipped_benches(run, int(verdict["sk"]))
            signature = path.with_suffix(".sig")
            require(signature.is_file(), "missing battery runner signature")
            verdict["attestation"] = base64.b64encode(signature.read_bytes()).decode()
            require(green(verdict) <= datetime.now(timezone.utc), "battery completion is in the future")
            require(verdict["tree"] == tree, "wrong source tree")
            require(int(verdict["stages"]) == planned_stages(repo, identity), "stage count differs from the plan of the tested commit")
        except (ValueError, KeyError) as err:
            raise UnusableBattery(f"the newest battery verdict for {source} is not green ({err})") from err
        return verdict
    raise MissingBattery(NO_BATTERY + source)


def battery(repo, seal_path, base, *, preflight=False):
    require(Path(seal_path).is_file(), "the mirror carries no seal")
    seal = fields(line.split("=", 1) for line in Path(seal_path).read_text().splitlines() if "=" in line)
    source = seal.get("source_commit", "")
    require(re.fullmatch("[0-9a-f]{40}", source) and "warning" not in seal, "seal names no committed source")
    verdict = source_battery(repo, source, base, preflight=preflight)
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


def validate(receipt, tag, mirror, latest):
    require(receipt["release"] == tag and receipt["mirror"] == mirror and re.fullmatch("[0-9a-f]{40}", mirror),
            "receipt identifies another tag or mirror")
    finish = green(receipt["battery"])
    run = receipt["rehearsal"]
    require(run["headSha"] == mirror, "rehearsal ran on another commit")
    require(run["status"] == "completed" and run["conclusion"] == "success", "rehearsal finished without success")
    require(type(run["databaseId"]) is int and run["databaseId"] > 0, "missing rehearsal databaseId")
    require(finish <= timestamp(run["startedAt"]) <= timestamp(run["updatedAt"]) <= latest,
            "expected battery completion, rehearsal start, rehearsal completion, then tag")
    if "source" in receipt:
        check_source(receipt["source"], receipt["battery"]["commit"])
    return receipt


def make(tag, mirror, verdict, runs, source=None):
    run = next((r for r in runs if r["headSha"] == mirror), None)
    require(run and run["status"] == "completed", "not measured: release.yml has no completed run on this commit")
    receipt = dict(release=tag, mirror=mirror, battery=decode(verdict), rehearsal=run)
    if source is not None:
        receipt["source"] = source
    return validate(receipt, tag, mirror, datetime.now(timezone.utc))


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
    if mode in ("battery", "battery-preflight", "battery-source"):
        try:
            check = source_battery if mode == "battery-source" else battery
            result = check(*args, preflight=mode != "battery")
        except UnusableBattery as error:
            if mode != "battery-source":
                raise
            print(error)
            sys.exit(4)
        except MissingBattery:
            if mode == "battery":
                raise
            print("the battery is still to run")
            sys.exit(3)
    elif mode == "make":
        # make <tag> <mirror> <verdict> [<source note>]: the note is `null` when the battery played the build source.
        require(len(args) in (3, 4), "make takes a tag, a mirror, a verdict and optionally a source note")
        result = make(*args[:3], decode(sys.stdin.read()), decode(args[3]) if len(args) == 4 else None)
    elif mode == "close-paths":
        # The paths that closing a chantier writes and that a release does not need the battery to have played.
        require(not args, "close-paths takes no argument")
        print("\n".join(CLOSE_WRITES))
        return
    elif mode == "named-by-code":
        # chantier.sh close asks it before it moves the files of a chantier: `<path><TAB><file:line>` for each line that reads one.
        repo, commit, *paths = args
        for path in paths:
            for where in lines_reading(repo, commit, path):
                print(f"{path}\t{where}")
        return
    elif mode == "source":
        repo, verdict, version = args
        result = source_note(repo, decode(verdict), version)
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
        note = result.get("source")
        require(sources == ["build_source_commit=" + (attested if note is None else note["commit"])],
                "receipt names another build source")
        if note is not None:
            # The files that the battery did not play are steering files, and a mirror publishes none of them.
            published = [path for path in note["changed"] if os.path.lexists(Path(version).parent / path)]
            require(not published, "the mirror publishes files that the battery did not play: " + ", ".join(published))
    elif mode == "archived":
        base, current = args
        receipt = decode(sys.stdin.read())
        attested = receipt["battery"]
        green(attested)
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
