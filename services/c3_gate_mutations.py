#!/usr/bin/env python3
"""Sabotages of the single-judge-model C3 gate (task F16) that test_c3_gate.py must catch.

Each sabotage is applied to a copy of services in a task-local directory, never to the shipped file, and
test_c3_gate.py runs on that copy (DENDRA_MODEA). A sabotage is caught when the copy's test exits non-zero.
Usage: python3 services/c3_gate_mutations.py --output <task-local directory>
Summary line: C3_GATE_MUTATION_SUMMARY cases=<n> caught=<n> missed=<n>
"""
import argparse
import shutil
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent

MUTATIONS = [
    ("blank-judge-model-counted", 'if "" in models:', 'if False:'),
    ("two-judge-models-accepted", "if len(distinct) != 1:", "if len(distinct) > 2:"),
    ("no-resolved-audit-passes", 'return None, "n/a (0 resolved job)"', 'return "any", "n/a (0 resolved job)"'),
    ("unjudged-model-ignored", '"PASS" if not unjudged else "FAIL"', '"PASS"'),
    ("job-without-model-skipped", 'if not jobs or "" in served:', "if not jobs:"),
    ("two-models-attested", "if len(items) != 1:", "if len(items) > 2:"),
    ("attestation-not-matched", "if items[0] != measured:", "if False:"),
    ("judge-model-not-measured", '"PASS" if judge_model else "FAIL", judge_shown', '"PASS", judge_shown'),
]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--output", required=True)
    a = ap.parse_args()
    out = Path(a.output).resolve()
    out.mkdir(parents=True, exist_ok=True)
    source = (HERE / "c3_gate.py").read_text(encoding="utf-8")
    caught = 0
    for name, old, new in MUTATIONS:
        if source.count(old) != 1:
            print(f"{name}: source not unique or missing")
            continue
        copy = out / name
        shutil.copytree(HERE, copy, ignore=shutil.ignore_patterns("__pycache__", "tests", "*.db"))
        (copy / "c3_gate.py").write_text(source.replace(old, new, 1), encoding="utf-8", newline="\n")
        run = subprocess.run([sys.executable, str(copy / "test_c3_gate.py")], cwd=copy, capture_output=True,
                             text=True, timeout=300, env={"PATH": "/usr/bin:/bin", "DENDRA_MODEA": str(copy)})
        (out / (name + ".log")).write_text(run.stdout + run.stderr, encoding="utf-8", newline="\n")
        hit = run.returncode != 0 and "FAILED" in run.stdout
        caught += hit
        print(f"{name}: {'caught' if hit else 'missed'}", flush=True)
    print(f"C3_GATE_MUTATION_SUMMARY cases={len(MUTATIONS)} caught={caught} missed={len(MUTATIONS) - caught}")
    return 0 if caught == len(MUTATIONS) else 1


if __name__ == "__main__":
    sys.exit(main())
