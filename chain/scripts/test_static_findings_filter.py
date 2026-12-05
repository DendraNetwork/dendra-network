import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

FILTER = Path(os.environ.get("DENDRA_STATIC_FINDINGS_FILTER_TOOL", Path(__file__).with_name("static_findings_filter.py")))
if not FILTER.is_file():
    print("the subject of this bench is missing: " + str(FILTER))
    sys.exit(2)
BODY = "func check[T any](value T) {\n    if allowed(value) {\n        unsafe()\n    }\n}"


def run_filter(directory, tool, *, above=False, outside=False, guard=False, whitespace=False, new=False, reason=None, category=None,
               scanner_exit=1, malformed=False, line_text=None):
    source = directory / "fixture.go"
    code = BODY.replace("allowed(value)", "true") if guard else BODY
    if whitespace:
        code = code.replace("unsafe()", "unsafe()  ")
    prefix = "// different(value)\n" if outside else ("// inserted above the function\n" if above else "")
    source.write_text("package fixture\n" + prefix + code + "\n", encoding="utf-8", newline="\n")
    entry = dict(rule="G115" if tool == "gosec" else "SA1019", file="fixture.go", symbol="check", rank=1,
                 code_sha256=hashlib.sha256(BODY.encode()).hexdigest(),
                 reason=reason if reason is not None else "fixture.go::check receives `value T` and checks it with its allowed-value predicate.")
    if category is not None:
        entry["category"] = category
    accepted = directory / "accepted.jsonl"
    accepted.write_text(json.dumps(entry)+"\n", encoding="utf-8", newline="\n")
    line = 5 if above or outside else 4
    if tool == "gosec":
        raw = dict(Issues=[dict(file=str(source), line=line_text or str(line), column="9", rule_id=entry["rule"])], Stats=dict(files=1), **{"Golang errors": {}})
        if new:
            raw["Issues"].append(dict(raw["Issues"][0], rule_id="G104"))
        text = json.dumps(raw)
    else:
        raw = dict(code=entry["rule"], location=dict(file=str(source), line=line, column=9))
        text = json.dumps(raw)
        if new:
            text += "\n" + json.dumps(dict(raw, code="SA1000"))
    stream = directory / "scan.json"
    stream.write_text("{" if malformed else text, encoding="utf-8", newline="\n")
    return subprocess.run([sys.executable, str(FILTER), "--tool", tool, "--root", str(directory), "--accepted", str(accepted),
                           "--input", str(stream), "--scanner-exit", str(scanner_exit)], capture_output=True, text=True)


UNSTABLE_BODY = ("func appendLog(path, line string) {\n    f, err := open(path)\n    if err != nil {\n        return\n    }\n"
                 "    write(f, line)\n}\n\nfunc otherLog(path, line string) {\n    write(open(path), line)\n}")
# 1-based lines of the calls inside UNSTABLE_BODY once the package clause and the comment line are prepended.
UNSTABLE_LINES = {"appendLog": (4, 8), "runner.appendLog": (4, 8), "runStdin": (4, 8), "otherLog": (12, 12)}


def run_unstable(directory, reported, accepted, *, edited=False, file="cmd/dendra-updater/move.go", tool="gosec",
                 method=False, sink="appendLog"):
    """Runs the gosec filter on a tree holding the updater's appendLog site, which the filter names as unstable.

    reported: (rule, symbol, which) findings of this run, which = 0 or 1 picks the first or second call line;
    accepted: (rule, symbol, rank) acceptance rows, hashed on the unedited body."""
    source = directory / file
    source.parent.mkdir(parents=True, exist_ok=True)
    body = UNSTABLE_BODY.replace("func appendLog(", "func (r *runner) appendLog(") if method else UNSTABLE_BODY
    body = body.replace("func appendLog(", "func " + sink + "(")
    code = body.replace("write(f, line)", "write(f, line+\"\\n\")") if edited else body
    source.write_text("package main\n// fixture\n" + code + "\n", encoding="utf-8", newline="\n")
    import importlib.util
    spec = importlib.util.spec_from_file_location("go_source", FILTER.with_name("go_source.py"))
    go_source = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(go_source)
    original = directory / "original.go"
    original.write_text("package main\n// fixture\n" + body + "\n", encoding="utf-8", newline="\n")
    rows = []
    for rule, symbol, rank in accepted:
        line = UNSTABLE_LINES[symbol][0]
        digest = go_source.source_site(directory, str(original), line, 5, rule)["code_sha256"]
        rows.append(json.dumps(dict(rule=rule, file=file, symbol=symbol, rank=rank, code_sha256=digest,
                                    reason=f"{file}::{symbol}: `write(` writes one status line to the updater's own log.")))
    original.unlink()
    (directory / "accepted.jsonl").write_text("".join(row + "\n" for row in rows), encoding="utf-8", newline="\n")
    issues = [dict(file=str(source), line=str(UNSTABLE_LINES[symbol][which]), column="5", rule_id=rule)
              for rule, symbol, which in reported]
    if tool == "gosec":
        scan = json.dumps(dict(Issues=issues, Stats=dict(files=1), **{"Golang errors": {}}))
    else:
        scan = "\n".join(json.dumps(dict(code=issue["rule_id"], location=dict(file=issue["file"], line=int(issue["line"]), column=5)))
                         for issue in issues)
    (directory / "scan.json").write_text(scan, encoding="utf-8", newline="\n")
    return subprocess.run([sys.executable, str(FILTER), "--tool", tool, "--root", str(directory),
                           "--accepted", str(directory / "accepted.jsonl"), "--input", str(directory / "scan.json"),
                           "--scanner-exit", "1" if issues else "0"], capture_output=True, text=True)


class UnstableTaintSitesTest(unittest.TestCase):
    """gosec v2.23.0 reports G702, G703 and G705 on a few named sites in some runs only (no sanitizer, caller order of
    its call graph). The filter names them: a row on such a site is never stale for being unreported, and nothing else
    loosens."""

    ACCEPTED = [("G104", "appendLog", 1), ("G703", "appendLog", 1), ("G703", "appendLog", 2), ("G705", "appendLog", 1)]
    REPORTED = [("G104", "appendLog", 0), ("G703", "appendLog", 0), ("G703", "appendLog", 1), ("G705", "appendLog", 1)]

    def check(self, expected, phrase, reported, accepted=None, **options):
        with tempfile.TemporaryDirectory() as directory:
            result = run_unstable(Path(directory), reported, self.ACCEPTED if accepted is None else accepted, **options)
            self.assertEqual(result.returncode, expected, result.stdout + result.stderr)
            self.assertIn(phrase, result.stdout)

    def test_listed_site_reported_passes(self):
        self.check(0, "accepted=4 unaccepted=0 stale=0", self.REPORTED)

    def test_listed_site_unreported_the_next_run_passes(self):
        self.check(0, "accepted=1 unaccepted=0 stale=0 unstable_unreported=3", self.REPORTED[:1])

    def test_listed_site_partly_reported_passes(self):
        self.check(0, "accepted=2 unaccepted=0 stale=0 unstable_unreported=2", self.REPORTED[:2])

    def test_listed_site_reported_more_than_accepted_fails(self):
        self.check(1, "unaccepted=1", self.REPORTED + [("G703", "appendLog", 1)])

    def test_other_rule_on_listed_site_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G104", "appendLog", 1)])

    def test_rule_outside_the_three_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G704", "appendLog", 1)])

    def test_listed_rule_on_other_function_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G703", "otherLog", 1)])

    def test_listed_rule_in_other_file_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G703", "appendLog", 1)], file="cmd/dendra-updater/pass.go")

    def test_listed_rule_in_same_file_name_elsewhere_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G703", "appendLog", 1)], file="cmd/dendra-relay/move.go")

    def test_listed_rule_on_method_of_same_name_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G703", "runner.appendLog", 1)], method=True)

    def test_listed_site_up_to_its_highest_rank_passes(self):
        self.check(0, "stale=0 unstable_unreported=4", [],
                   accepted=[("G703", "appendLog", 1), ("G703", "appendLog", 2), ("G703", "appendLog", 3), ("G705", "appendLog", 1)])

    def test_listed_site_above_its_highest_rank_stays_stale(self):
        self.check(1, "stale=1 unstable_unreported=3", [],
                   accepted=[("G703", "appendLog", 1), ("G703", "appendLog", 2), ("G703", "appendLog", 3), ("G703", "appendLog", 4)])

    def test_listed_gateway_site_above_its_highest_rank_stays_stale(self):
        self.check(1, "stale=1 unstable_unreported=1", [], accepted=[("G702", "runStdin", 1), ("G702", "runStdin", 2)],
                   file="cmd/dendra-gateway/signing.go", sink="runStdin")

    def test_listed_site_above_its_highest_rank_other_rule_stays_stale(self):
        self.check(1, "stale=1 unstable_unreported=1", [], accepted=[("G705", "appendLog", 1), ("G705", "appendLog", 2)])

    def test_listed_site_under_staticcheck_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G703", "appendLog", 1)], tool="staticcheck")

    def test_listed_site_with_changed_code_stays_stale(self):
        self.check(1, "stale=1", [], accepted=[("G703", "appendLog", 1)], edited=True)


class StaticFindingsFilterTest(unittest.TestCase):
    def run_cases(self, expected, phrase, **options):
        for tool in ("gosec", "staticcheck"):
            with self.subTest(tool=tool), tempfile.TemporaryDirectory() as directory:
                result = run_filter(Path(directory), tool, **options)
                self.assertEqual(result.returncode, expected, result.stdout+result.stderr)
                self.assertIn(phrase, result.stdout)

    def test_accepted_generic_function_passes(self):
        self.run_cases(0, "accepted=1 unaccepted=0 stale=0")

    def test_inserted_line_above_function_keeps_acceptance(self):
        self.run_cases(0, "accepted=1 unaccepted=0 stale=0", above=True)

    def test_changed_guard_invalidates_whole_function(self):
        self.run_cases(1, "unaccepted=1 stale=1", guard=True)

    def test_changed_whitespace_inside_function_invalidates_entry(self):
        self.run_cases(1, "unaccepted=1 stale=1", whitespace=True)

    def test_new_finding_fails(self):
        self.run_cases(1, "accepted=1 unaccepted=1 stale=0", new=True)

    def gosec_case(self, line_text):
        with tempfile.TemporaryDirectory() as directory:
            return run_filter(Path(directory), "gosec", line_text=line_text)

    def test_gosec_statement_range_is_read_at_its_first_line(self):
        # gosec gives a statement spanning several lines (a multi-line SQL string) as "first-last".
        result = self.gosec_case("4-6")
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        self.assertIn("accepted=1 unaccepted=0 stale=0", result.stdout)

    def test_gosec_malformed_line_is_unmeasured(self):
        for text in ("4-x", "6-4", "-4", "4-", ""):
            with self.subTest(line=text):
                result = self.gosec_case(text or " ")
                self.assertEqual(result.returncode, 2, result.stdout+result.stderr)
                self.assertIn("invalid finding line", result.stdout)

    def test_meaningless_reason_is_refused(self):
        self.run_cases(2, "needs a valid source reference", reason="x"*40)

    def test_category_on_wrong_path_is_refused(self):
        self.run_cases(2, "path-matched category", category="generated-protobuf")

    def test_test_category_on_production_path_is_refused(self):
        self.run_cases(2, "path-matched category", category="test-code")

    def test_unknown_reference_is_refused(self):
        self.run_cases(2, "needs a valid source reference", reason="fixture.go::missing does not exist and cannot justify the finding.")

    def test_self_citation_without_fragment_is_refused(self):
        self.run_cases(2, "self-citation needs an exact fragment", reason="fixture.go::check guards the operation.")

    def test_self_citation_with_absent_fragment_is_refused(self):
        self.run_cases(2, "self-citation needs an exact fragment", reason="fixture.go::check checks `different(value)` before the operation.")

    def test_self_citation_with_present_fragment_is_accepted(self):
        self.run_cases(0, "self_cited=1", reason="fixture.go::check checks `allowed(value)` before the operation.")

    def test_fragment_outside_function_is_refused(self):
        self.run_cases(2, "self-citation needs an exact fragment", outside=True,
                       reason="fixture.go::check checks `different(value)` before the operation.")

    def test_scanner_failure_is_unmeasured(self):
        self.run_cases(2, "UNMEASURED", scanner_exit=124)

    def test_truncated_input_is_unmeasured(self):
        self.run_cases(2, "UNMEASURED", malformed=True)


if __name__ == "__main__":
    unittest.main()
