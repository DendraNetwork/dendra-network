"""Run a Go test step and reject skipped or empty runs."""
import argparse
import json
from pathlib import Path
import subprocess
import sys


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    command = args.command[1:] if args.command[:1] == ["--"] else args.command
    if not command:
        parser.error("a test command is required")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with args.output.open("wb") as stream, Path(str(args.output)+".stderr").open("wb") as errors:
        result = subprocess.run(command, stdout=stream, stderr=errors)
    try:
        events = [json.loads(line) for line in args.output.read_text(encoding="utf-8").splitlines()]
        runs = {(row.get("Package"), row["Test"]) for row in events if row.get("Test") and row.get("Action") == "run"}
        passed = sum(row.get("Action") == "pass" and bool(row.get("Test")) for row in events)
        failed = sum(row.get("Action") == "fail" and bool(row.get("Test")) for row in events)
        skips = [row for row in events if row.get("Action") == "skip"]
        for row in skips:
            print(f"skipped: {row.get('Package', '?')}::{row.get('Test', '<package>')}")
        # A step may name several packages; each must run a test of its own. A package whose selection matches
        # nothing ends with a package-level pass and "no tests to run", which the totals above cannot see when
        # another package of the step did run.
        finished = {row.get("Package") for row in events if not row.get("Test") and row.get("Action") in ("pass", "fail")}
        idle = sorted(str(package) for package in finished - {package for package, _ in runs})
        for package in idle:
            print(f"no test ran: {package}")
        if result.returncode:
            said = [line for row in events for line in row.get("Output", "").splitlines() if line.strip()]
            said += Path(str(args.output)+".stderr").read_text(encoding="utf-8", errors="replace").splitlines()
            first = next((n for n, line in enumerate(said) if line.startswith("panic: ") or "--- FAIL" in line), len(said)-8)
            print("\n".join(said[max(0, first-12):first+20]))
        code = result.returncode or int(bool(skips) or bool(idle) or not runs or passed+failed == 0)
        print(f"GO_TEST_SUMMARY run={len(runs)} passed={passed} failed={failed} skipped={len(skips)} process_exit={result.returncode} exit={code}")
        return code
    except (OSError, ValueError, TypeError) as error:
        print(f"GO_TEST_UNMEASURED process_exit={result.returncode} reason={error}")
        return 2


if __name__ == "__main__":
    sys.exit(main())
