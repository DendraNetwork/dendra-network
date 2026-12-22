package main

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMinerStringsUseMainnetWording(t *testing.T) {
	files := token.NewFileSet()
	check := func(location, value string) {
		lower := strings.ToLower(value)
		if strings.Contains(lower, "season") || strings.Contains(lower, "testnet-miner") {
			t.Errorf("%s: obsolete operator wording", location)
		}
	}
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasPrefix(filepath.ToSlash(path), "internal/minerapp/ui/") {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			check(path, string(raw))
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if ok && literal.Kind == token.STRING {
				value, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				check(files.Position(literal.Pos()).String(), value)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The published HiveOS h-stats.sh reads exit 3 with any text as an unreadable report (`health unread`). Before the
// first hourly report the verb has always stayed silent, which the dashboard shows as `health never`.
func TestHourlyStatusIsSilentBeforeTheFirstReport(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "miner-status.json")
	rc, out := captureMinerCommand(t, statusCLI, []string{"--hourly", "--file", file})
	if rc != exitUnproven || out != "" {
		t.Fatalf("no report yet: exit %d, %q", rc, out)
	}
	// A report that exists and cannot be read is a real fault and says why.
	if err := os.Mkdir(hourlyHealthPath(file), 0o700); err != nil {
		t.Fatal(err)
	}
	rc, out = captureMinerCommand(t, statusCLI, []string{"--hourly", "--file", file})
	if rc != exitUnproven || !strings.Contains(out, "unreadable") || !strings.Contains(out, "dendra-miner status --hourly") {
		t.Fatalf("unreadable report: exit %d, %q", rc, out)
	}
}

// A loop that retries every few seconds prints its error each time, as before, and its advice once per cause.
func TestRetryAdviceIsSaidOncePerCause(t *testing.T) {
	var told adviceMemo
	steps := []struct {
		err  error
		said int
	}{
		{errors.New("relay down"), 1}, {errors.New("relay down"), 0}, {errors.New("relay down"), 0},
		{errors.New("engine down"), 1}, {nil, 0}, {errors.New("engine down"), 1},
	}
	for i, s := range steps {
		out := stderrOf(t, func() { told.tell(s.err, "advice") })
		if got := strings.Count(out, "advice"); got != s.said {
			t.Errorf("step %d (%v): advice said %d times, want %d", i, s.err, got, s.said)
		}
	}
}

func TestStoppedMinerAdvice(t *testing.T) {
	old := effectiveUID
	defer func() { effectiveUID = old }()
	effectiveUID = func() int { return 0 }
	for _, tc := range []struct {
		run           func([]string) int
		args          []string
		code          int
		read, command string
	}{
		{runCLI, nil, exitRefused, "uid 0", "id -u"},
		{statusCLI, []string{"--health", "--file", filepath.Join(t.TempDir(), "missing")}, exitFailed, "unhealthy:", "dendra-miner status --health"},
		{selftestCLI, []string{"--height-wait", "-7"}, exitRefused, "-7", "dendra-miner selftest --help"},
		{probeCLI, []string{"--daily-budget"}, exitRefused, "--out", "dendra-miner probe --help"},
	} {
		var rc int
		out := stderrOf(t, func() { rc = tc.run(tc.args) })
		if rc != tc.code || !strings.Contains(out, tc.read) || !strings.Contains(out, tc.command) {
			t.Errorf("%v: exit %d: %q", tc.args, rc, out)
		}
	}
}
