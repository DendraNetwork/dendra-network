"""Refuse scanner failures, new findings, changed source and stale acceptances."""
import argparse
from collections import Counter
from go_source import source_site, reference_exists, function_text
import hashlib
import json
from pathlib import Path
import re
import sys


FIELDS = ("rule", "file", "symbol", "code_sha256", "rank")

# Sites where gosec v2.23.0 is not deterministic: its taint rules G701 to G705 have no sanitizer, and whether
# they reach these sites depends on the order in which its call graph lists callers, so a site is reported in some
# runs and not in others on the same tree. An acceptance row on one of these (rule, file, symbol) triples still
# accepts each report and still needs the current code hash of its function; it is only not stale when a run does not
# report it, and only up to max_rank, the highest rank gosec was seen to report there: a surplus row stays stale.
# Any other rule, file or symbol keeps the full requirement. Remove an entry once a gosec version reports it on every
# run. The acceptances on these sinks hold for their present callers only, which
# cmd/dendra-gateway/taint_sink_callers_test.go::TestTaintSinkCallersRunStdin and
# cmd/dendra-updater/taint_sink_callers_test.go::TestTaintSinkCallersAppendLog pin.
UNSTABLE_GOSEC_SITES = {
    ("G702", "cmd/dendra-gateway/signing.go", "runStdin"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G702 here: the taint rule has no sanitizer and reaches the "
        "exec.CommandContext call only in some caller orders.")),
    ("G703", "cmd/dendra-updater/move.go", "appendLog"): dict(max_rank=3, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the taint rule has no sanitizer and reaches the "
        "os.Stat, os.ReadFile and os.OpenFile calls only in some caller orders.")),
    ("G705", "cmd/dendra-updater/move.go", "appendLog"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G705 here: the taint rule has no sanitizer and reaches the "
        "fmt.Fprintln call only in some caller orders.")),
    ("G704", "cmd/dendra-gateway/relay.go", "relayClient.putStatus"): dict(max_rank=2, reason=(
        "gosec v2.23.0 is not deterministic on G704 here: its second report on the request built from "
        "relayClient.url comes in some runs only (two runs of the trunk checks on one tree, 2026-11-22).")),
    ("G704", "cmd/dendra-gateway/relay.go", "relayClient.get"): dict(max_rank=2, reason=(
        "Same pattern as relayClient.putStatus: gosec v2.23.0 reports the second G704 on the request built from "
        "relayClient.url in some runs only (one run in two of a branch's try, 2026-11-22).")),
    ("G701", "cmd/dendra-telemetry/store.go", "store.enroll"): dict(max_rank=6, reason=(
        "gosec v2.23.0 is not deterministic on G701 here: the SQL taint rule has no sanitizer and reported the six "
        "statements of store.enroll in one run on the v1.0.2 integration tree and in neither of two later runs on "
        "the same tree (2026-12-03).")),
    ("G701", "cmd/dendra-telemetry/store.go", "store.durableWrites"): dict(max_rank=2, reason=(
        "gosec v2.23.0 is not deterministic on G701 here: the SQL taint rule has no sanitizer and reported the two "
        "statements of store.durableWrites in the try of the v1.0.2 integration tree and in neither of them in a "
        "rerun of the try checks on the same tree, its function unchanged (2026-12-04).")),
    ("G703", "cmd/dendra-gateway/workload_budget.go", "quiescent"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the path joins a job id the callers check against "
        "workloadID, and the taint rule reported the os.ReadFile call in two of three runs on the v1.0.2 "
        "integration tree (2026-12-03).")),
    ("G703", "cmd/dendra-gateway/declaration.go", "chainClient.trackDeclaration"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the taint rule reported the os.MkdirAll call of the "
        "unserved declarations folder in the whole battery of the v1.0.2 wave on 2dcac14 and not in the next one on "
        "30f3f5a, which changed only public-assets/CHANGELOG.md (2026-12-05).")),
    ("G703", "cmd/dendra-miner/internal/searcher/receipts.go", "receipts.add"): dict(max_rank=2, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the path joins the searcher's own folder and today's date, "
        "and the taint rule reported the os.Lstat and os.OpenFile calls in two runs on two merged trees and in "
        "neither of two later runs on the same trees, their function unchanged (2026-12-23).")),
    ("G701", "cmd/dendra-telemetry/judge_stages.go", "judgeProblems"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G701 here: the SQL taint rule has no sanitizer and reported "
        "this statement in one of five runs on the tree of the wave of 2026-12-27; its text is a constant and "
        "every value is a bound parameter.")),
    ("G701", "cmd/dendra-telemetry/kit_updates.go", "readVisits"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G701 here: the SQL taint rule has no sanitizer and reported "
        "this statement in one of five runs on the tree of the wave of 2026-12-27; its text is a constant and "
        "every value is a bound parameter.")),
    ("G701", "cmd/dendra-telemetry/kit_updates.go", "store.visitSnapshot"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G701 here: the SQL taint rule has no sanitizer and reported "
        "this statement in one of five runs on the tree of the wave of 2026-12-27; its text is a constant and "
        "every value is a bound parameter.")),
    ("G703", "cmd/dendra-miner/internal/minerapp/pause.go", "installation.pause"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the path joins the app's own folders and fixed "
        "names, and the taint rule reported it in some of five runs on the tree of the wave of 2026-12-27 "
        "only.")),
    ("G703", "cmd/dendra-miner/internal/minerapp/alerts.go", "installation.updateVerdict"): dict(max_rank=2, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the path joins the app's own folders and fixed "
        "names, and the taint rule reported it in some of five runs on the tree of the wave of 2026-12-27 "
        "only.")),
    ("G702", "cmd/dendra-miner/internal/chaincli/runner.go", "Runner.once"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G702 here: the taint rule has no sanitizer and reported the "
        "exec.CommandContext call in one of two runs ten minutes apart on 2026-12-29, its function unchanged.")),
    ("G703", "cmd/dendra-updater/mainnet_judge.go", "installedMiner.restoreJudge"): dict(max_rank=1, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the path joins the kit's own folder and a fixed name, and "
        "the taint rule reported the os.Remove call in one of four runs of 2026-12-29, its function unchanged.")),
    ("G703", "cmd/dendra-gateway/settle_queue.go", "settleQueue.putAway"): dict(max_rank=3, reason=(
        "gosec v2.23.0 is not deterministic on G703 here: the path joins the gateway's own folder and a checked job "
        "number, and the taint rule reported the os.Remove, os.MkdirAll and os.Rename calls in three of six runs on "
        "one tree (2026-12-23).")),
}


def unstable_unreported(tool, key, root):
    """True for an acceptance row on a named unstable gosec site, within its rank bound, whose function is unchanged."""
    if tool != "gosec" or key[:3] not in UNSTABLE_GOSEC_SITES:
        return False
    if not 1 <= key[4] <= UNSTABLE_GOSEC_SITES[key[:3]]["max_rank"]:
        return False
    code = function_text(root, key[1], key[2])
    return bool(code) and hashlib.sha256(code.encode()).hexdigest() == key[3]


def identity(item):
    return tuple(item[field] for field in FIELDS)


def reason_citations(row):
    return re.findall(r"([A-Za-z0-9_./-]+\.go)::([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?)", row.get("reason", ""))


def self_cited(row, root):
    citations = reason_citations(row)
    path = (root / row["file"]).resolve()
    return bool(citations) and all(
        (root / file).resolve() == path and (symbol == row["symbol"] or row["symbol"].endswith("."+symbol))
        for file, symbol in citations)


def finding_line(value):
    """gosec gives a statement spanning several lines (a multi-line SQL string) as "first-last"; it starts at first."""
    match = re.fullmatch(r"([0-9]+)(?:-([0-9]+))?", str(value))
    if not match or match[2] is not None and int(match[2]) < int(match[1]):
        raise ValueError(f"invalid finding line {value!r}")
    return int(match[1])


def read_findings(tool, text, root):
    findings = []
    if tool == "gosec":
        raw = json.loads(text)
        if raw.get("Golang errors") or not isinstance(raw.get("Issues"), (list, type(None))):
            raise ValueError("gosec did not complete a valid scan")
        if raw.get("Stats", {}).get("files", 0) <= 0:
            raise ValueError("gosec measured no files")
        for row in raw["Issues"] or []:
            findings.append(source_site(root, row["file"], finding_line(row["line"]), int(row["column"]), row["rule_id"]))
    else:
        for text_line in text.splitlines():
            row = json.loads(text_line)
            where = row["location"]
            findings.append(source_site(root, where["file"], int(where["line"]), int(where["column"]), row["code"]))
    ranks = Counter()
    for row in sorted(findings, key=lambda row: (row["file"], row["symbol"], row["rule"], row["line"], row["column"])):
        group = row["rule"], row["file"], row["symbol"]
        ranks[group] += 1
        row["rank"] = ranks[group]
    return findings


def read_accepted(path, root):
    accepted = []
    for number, text in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        if not text.strip() or text.startswith("#"):
            continue
        row = json.loads(text)
        if not all(field in row for field in FIELDS):
            raise ValueError(f"acceptance line {number} lacks a site field")
        category = row.get("category")
        if category == "generated-protobuf":
            valid_reason = row["file"].endswith((".pb.go", ".pb.gw.go"))
        elif category == "test-code":
            valid_reason = row["file"].endswith("_test.go")
        elif category:
            valid_reason = False
        else:
            citations = reason_citations(row)
            valid_reason = bool(citations) and all(reference_exists(root, file, symbol) for file, symbol in citations)
        if not valid_reason:
            raise ValueError(f"acceptance line {number} needs a valid source reference or path-matched category")
        if not category and self_cited(row, root):
            fragments = re.findall(r"`([^`\n]+)`", row.get("reason", ""))
            code = function_text(root, row["file"], row["symbol"])
            if not any(fragment.strip() and fragment in code for fragment in fragments):
                raise ValueError(f"acceptance line {number} self-citation needs an exact fragment from its function")
        if not re.fullmatch(r"[0-9a-f]{64}", row["code_sha256"]):
            raise ValueError(f"acceptance line {number} has an invalid hash")
        if not row["symbol"] or not isinstance(row["rank"], int) or row["rank"] < 1:
            raise ValueError(f"acceptance line {number} has an invalid location")
        filename = Path(row["file"])
        if filename.is_absolute() or ".." in filename.parts:
            raise ValueError(f"acceptance line {number} escapes the source root")
        accepted.append(row)
    keys = [identity(row) for row in accepted]
    if len(set(keys)) != len(keys):
        raise ValueError("duplicate acceptance site")
    return accepted


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tool", choices=("gosec", "staticcheck"), required=True)
    parser.add_argument("--root", type=Path, default=Path.cwd())
    parser.add_argument("--accepted", type=Path, required=True)
    parser.add_argument("--input", type=Path, required=True)
    parser.add_argument("--scanner-exit", type=int, required=True)
    args = parser.parse_args()
    try:
        if args.scanner_exit not in (0, 1):
            raise ValueError(f"scanner failed with exit {args.scanner_exit}")
        accepted = read_accepted(args.accepted, args.root.resolve())
        findings = read_findings(args.tool, args.input.read_text(encoding="utf-8"), args.root.resolve())
        if args.scanner_exit == 1 and not findings:
            raise ValueError("scanner exited 1 without findings")
        reported = Counter(identity(row) for row in findings)
        known = Counter(identity(row) for row in accepted)
        new, stale = reported-known, known-reported
        unstable = Counter({key: count for key, count in stale.items()
                            if unstable_unreported(args.tool, key, args.root.resolve())})
        stale -= unstable
        for label, entries in (("unaccepted", new), ("stale", stale), ("unstable-unreported", unstable)):
            for key in sorted(entries):
                print(f"{label}: {key[0]} {key[1]}::{key[2]} rank={key[4]} code_sha256={key[3]}")
        count_self = sum(not row.get("category") and self_cited(row, args.root.resolve()) for row in accepted)
        print(f"STATIC_FILTER_SUMMARY tool={args.tool} findings={len(findings)} accepted={sum((reported & known).values())} unaccepted={sum(new.values())} stale={sum(stale.values())} unstable_unreported={sum(unstable.values())} self_cited={count_self}")
        return int(bool(new or stale))
    except (OSError, ValueError, KeyError, TypeError) as error:
        print(f"STATIC_FILTER_UNMEASURED tool={args.tool} reason={error}")
        return 2


if __name__ == "__main__":
    sys.exit(main())
