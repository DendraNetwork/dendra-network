package chaincli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fake(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	Use(nil)
	return dir
}

func TestChildEnvironmentIsClosed(t *testing.T) {
	fake(t, "env")
	t.Setenv("DENDRA_MINER_PASSPHRASE", "secret-passphrase")
	t.Setenv("DENDRA_RELAY_TOKEN", "secret-token")
	t.Setenv("DENDRA_NODE", "tcp://elsewhere:1")
	t.Setenv("DENDRAD_CHAIN_ID", "secret-chain")
	t.Setenv("MINER_WORLD", "/bench/world")
	out, _, err := Command("")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "secret-") || strings.Contains(out, "DENDRA_") || strings.Contains(out, "DENDRAD_") {
		t.Fatalf("child inherited the miner environment:\n%s", out)
	}
	if !strings.Contains(out, "MINER_WORLD=/bench/world") || !strings.Contains(out, "PATH=") {
		t.Fatalf("child lost a listed variable:\n%s", out)
	}
}

func TestCommandBoundsChildGoParallelism(t *testing.T) {
	fake(t, `printf '%s' "${GOMAXPROCS-unset}"`)
	for _, tc := range []struct{ name, parent, want string }{
		{"unset", "", "4"},
		{"empty", "", "4"},
		{"invalid", "many", "4"},
		{"zero", "0", "4"},
		{"negative", "-1", "4"},
		{"oversized", "384", "4"},
		{"lower", "2", "2"},
		{"at bound", "4", "4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOMAXPROCS", tc.parent)
			if tc.name == "unset" {
				if err := os.Unsetenv("GOMAXPROCS"); err != nil {
					t.Fatal(err)
				}
			}
			out, stderr, err := Command("", "query", "jobs", "get-miner")
			if err != nil || out != tc.want {
				t.Fatalf("child GOMAXPROCS = %q, want %q (%v, stderr %q)", out, tc.want, err, stderr)
			}
		})
	}
}

func TestRunnerPinsAbsoluteBinary(t *testing.T) {
	dir := fake(t, "printf first")
	r, err := NewRunner()
	if err != nil || r.Bin != filepath.Join(dir, "dendrad") || !filepath.IsAbs(r.Bin) {
		t.Fatal(r, err)
	}
	fake(t, "printf second")
	if out, _, err := r.Run(""); err != nil || out != "first" {
		t.Fatalf("pinned runner followed PATH: %q %v", out, err)
	}
}

func TestOutputIsBounded(t *testing.T) {
	fake(t, "head -c 9000000 /dev/zero")
	if _, _, err := Command(""); !errors.Is(err, ErrOutputBound) {
		t.Fatal("unbounded child output accepted", err)
	}
}

// The cause of a failed call names the exit code and the last line of stderr, bounded and on one line.
func TestCauseNamesTheLastLineBounded(t *testing.T) {
	fake(t, `echo first >&2; printf 'Error: post failed: %0400d\n\n' 7 >&2; exit 3`)
	_, stderr, err := Command("", "query")
	got := Cause(err, stderr)
	if !strings.HasPrefix(got, "rc=3: Error: post failed: 000") || strings.Contains(got, "first") ||
		len(got) > len("rc=3: ")+causeBound+3 || strings.ContainsAny(got, "\n\r") {
		t.Fatalf("cause %q", got)
	}
	if got := Cause(errors.New("boom"), ""); got != "boom" {
		t.Fatalf("cause without stderr %q", got)
	}
}

func TestPinChainID(t *testing.T) {
	for _, c := range []struct {
		configured, node, want string
		ok                     bool
	}{
		{"dendra-testnet", "dendra-testnet", "dendra-testnet", true},
		{"dendra-testnet", "", "dendra-testnet", true},
		{" dendra-testnet ", "dendra-testnet\n", "dendra-testnet", true},
		{"", "dendra-testnet", "", false},
		{"", "", "", false},
		{"dendra-testnet", "dendra-other", "", false},
		{"dendra/relay-write/v1", "", "", false},
	} {
		got, err := PinChainID(c.configured, c.node)
		if (err == nil) != c.ok || got != c.want {
			t.Fatalf("%+v: %q %v", c, got, err)
		}
	}
}

func TestTxRefusesOutsideTheClosedList(t *testing.T) {
	dir := fake(t, "echo called >> \"$0.log\"; printf '{}'")
	c := &Chain{ID: "m", ChainID: "dendra-testnet", Backend: "test"}
	if _, err := c.Tx("send", nil, nil); !errors.Is(err, ErrMessageRefused) {
		t.Fatal("generic message signed", err)
	}
	c.ChainID = "dendra/relay-write/v1"
	if _, err := c.Tx("create-commit", nil, nil); !errors.Is(err, ErrMessageRefused) {
		t.Fatal("transaction signed under the relay domain", err)
	}
	c.ChainID = ""
	if _, err := c.Tx("create-commit", nil, nil); !errors.Is(err, ErrMessageRefused) {
		t.Fatal("transaction signed without a chain id", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dendrad.log")); !os.IsNotExist(err) {
		t.Fatal("the CLI ran for a refused transaction")
	}
	c.ChainID = "dendra-testnet"
	if _, err := c.Tx("create-commit", []string{"k"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dendrad.log")); err != nil {
		t.Fatal("listed message did not reach the CLI")
	}
}

// The served models are a miner message (G8, x/jobs/keeper/served_models.go::SetServedModels): the closed
// list lets it through, with the miner id and the model ids after the "--" terminator.
func TestTxSignsTheServedModels(t *testing.T) {
	dir := fake(t, `printf '%s\n' "$@" > "$0.args"`)
	c := &Chain{ID: "m", ChainID: "dendra-testnet", Backend: "test"}
	if _, err := c.Tx("set-served-models", []string{"dm1m", "text-a", "embed-1"}, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "dendrad.args"))
	if err != nil {
		t.Fatal("the served models did not reach the CLI:", err)
	}
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	if args[0] != "tx" || args[1] != "jobs" || args[2] != "set-served-models" ||
		strings.Join(args[len(args)-4:], " ") != "-- dm1m text-a embed-1" {
		t.Fatalf("argv %q", args)
	}
}
