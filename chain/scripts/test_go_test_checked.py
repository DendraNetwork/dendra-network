import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

RUNNER = Path(os.environ.get("DENDRA_GO_TEST_CHECKED_TOOL", Path(__file__).with_name("go_test_checked.py")))
if not RUNNER.is_file():
    print("the subject of this bench is missing: " + str(RUNNER))
    sys.exit(2)
SOURCE = '''package fixture
import ("testing"; "time")
func TestPass(t *testing.T) {}
func TestSkip(t *testing.T) { t.Skip("forced skip") }
func TestWrong(t *testing.T) { t.Log("setup"); t.Error("got 3, want 4") }
func TestHang(t *testing.T) { time.Sleep(time.Hour) }
func FuzzPass(f *testing.F) { f.Add(uint64(1)); f.Fuzz(func(t *testing.T, n uint64) {}) }
'''


class CheckedGoTest(unittest.TestCase):
    def run_go(self, *flags):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "go.mod").write_text("module fixture\ngo 1.26.0\n", encoding="utf-8", newline="\n")
            (root / "fixture_test.go").write_text(SOURCE, encoding="utf-8", newline="\n")
            return subprocess.run([sys.executable, str(RUNNER), "--output", str(root / "events.jsonl"), "--", "go", "test", "-json", "-count=1", *flags],
                                  cwd=root, capture_output=True, text=True, env=dict(os.environ, GOTOOLCHAIN="go1.26.12"))

    def test_passed_test_is_measured(self):
        result = self.run_go("-run", "^TestPass$")
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        self.assertIn("run=1 passed=1 failed=0 skipped=0", result.stdout)

    def test_skip_is_red(self):
        result = self.run_go("-run", "^TestSkip$")
        self.assertEqual(result.returncode, 1, result.stdout+result.stderr)
        self.assertIn("skipped=1 process_exit=0 exit=1", result.stdout)

    def test_mixed_pass_and_skip_is_red(self):
        result = self.run_go("-run", "^Test(Pass|Skip)$")
        self.assertEqual(result.returncode, 1, result.stdout+result.stderr)
        self.assertIn("passed=1 failed=0 skipped=1", result.stdout)

    def test_a_red_step_says_why(self):
        # The events file goes with the working tree of the battery: the reason has to be in what is printed.
        for flags, reason in (["-run", "^TestWrong$"], "got 3, want 4"), (["-run", "^TestHang$", "-timeout=1s"], "test timed out after 1s"):
            result = self.run_go("-v", *flags)
            self.assertEqual(result.returncode, 1, result.stdout+result.stderr)
            self.assertIn(reason, result.stdout)

    def test_empty_selection_is_red(self):
        result = self.run_go("-run", "^Missing$")
        self.assertEqual(result.returncode, 1, result.stdout+result.stderr)
        self.assertIn("run=0", result.stdout)

    def run_go_packages(self, *flags):
        """Two packages, a and b, each with one test, run in one step as chain-checks' invariants step does."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "go.mod").write_text("module fixture\ngo 1.26.0\n", encoding="utf-8", newline="\n")
            for name in ("a", "b"):
                (root / name).mkdir()
                (root / name / "fixture_test.go").write_text(
                    "package %s\nimport \"testing\"\nfunc Test%s(t *testing.T) {}\n" % (name, name.upper()),
                    encoding="utf-8", newline="\n")
            return subprocess.run([sys.executable, str(RUNNER), "--output", str(root / "events.jsonl"), "--", "go", "test", "-json", "-count=1", *flags, "./a", "./b"],
                                  cwd=root, capture_output=True, text=True, env=dict(os.environ, GOTOOLCHAIN="go1.26.12"))

    def test_each_package_running_a_test_is_measured(self):
        result = self.run_go_packages("-run", "^Test(A|B)$")
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        self.assertIn("run=2 passed=2 failed=0 skipped=0 process_exit=0 exit=0", result.stdout)

    def test_a_package_that_runs_no_test_is_red(self):
        # revue-gel A3: a renamed test leaves its package with "no tests to run" while the other package passes.
        result = self.run_go_packages("-run", "^TestA$")
        self.assertEqual(result.returncode, 1, result.stdout+result.stderr)
        self.assertIn("no test ran: fixture/b", result.stdout)
        self.assertIn("run=1 passed=1 failed=0 skipped=0 process_exit=0 exit=1", result.stdout)

    def test_native_fuzz_is_measured(self):
        result = self.run_go("-run", "^$", "-fuzz", "^FuzzPass$", "-fuzztime=1x", "-parallel=1")
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        self.assertIn("run=1 passed=1", result.stdout)


if __name__ == "__main__":
    unittest.main()
