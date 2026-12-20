package chaincli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// realDendrad finds a dendrad binary on this machine: the one on PATH, else the one `go install` leaves.
func realDendrad(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("dendrad"); err == nil {
		return p
	}
	p := filepath.Join(os.Getenv("HOME"), "go", "bin", "dendrad")
	if _, err := os.Stat(p); err != nil {
		t.Skip("no dendrad binary on this machine: the simulation arguments are checked on a fake only")
	}
	return p
}

// The simulation is named by an address: a key name, or nothing, is refused before any command runs.
func TestSettleAnswerRefusesAnythingButAnAddress(t *testing.T) {
	c := &Chain{ID: "dm1signer", ChainID: "dendra", Backend: "test"}
	for _, from := range []string{"", "dm1signer"} {
		approve := func(uint64) error { t.Fatal("approve reached"); return nil }
		claim := func() error { t.Fatal("claim reached"); return nil }
		if attempted, _, err := c.SettleAnswer("w123", from, approve, claim); attempted || !errors.Is(err, ErrMessageRefused) {
			t.Fatalf("from %q: attempted = %t, err = %v, want ErrMessageRefused", from, attempted, err)
		}
	}
}

// A fake dendrad accepts any --from and hid that the SDK refuses a key name under --dry-run
// (client/context.go::GetFromFields: "a valid bech32 address must be provided in simulation mode"), which made every
// settlement fail. This runs the real binary, with no chain behind it: the command line and its --from must parse,
// and the call then fails on the unreachable node.
func TestSettleAnswerSimulationParsesOnARealDendrad(t *testing.T) {
	Use(&Runner{Bin: realDendrad(t)})
	t.Cleanup(func() { Use(nil) })
	t.Setenv(GasPriceEnv, "0.0025udndr")
	home := t.TempDir()
	c := &Chain{ID: "dm1signer", ChainID: "dendra", Backend: "test", KeyDir: filepath.Join(home, "keyring"), Home: home, Node: "tcp://127.0.0.1:1"}
	address, err := bech32.ConvertAndEncode("dendra", []byte("0123456789abcdefghij"))
	if err != nil {
		t.Fatal(err)
	}

	// The control: the same simulation named by key, as the first version did, is refused by the real binary.
	_, stderr, err := Command("", "tx", "jobs", "settle-semantic", "--from", c.ID, "--keyring-backend", "test",
		"--keyring-dir", c.KeyDir, "--chain-id", "dendra", "--yes", "--output", "json", "--home", home, "--node", c.Node,
		"--dry-run", "--gas", "auto", "--", "w123", "0", "0")
	if err == nil || !strings.Contains(stderr, "a valid bech32 address must be provided in simulation mode") {
		t.Fatalf("control: the real dendrad did not refuse a key name under --dry-run (err %v): %q", err, stderr)
	}

	approve := func(uint64) error { return errors.New("not reached: the simulation stops at the unreachable node") }
	claim := func() error { return errors.New("not reached") }
	attempted, _, err := c.SettleAnswer("w123", address, approve, claim)
	if attempted || err == nil || !strings.Contains(err.Error(), "simulation refused") {
		t.Fatalf("attempted = %t, err = %v, want a refused simulation", attempted, err)
	}
	if strings.Contains(err.Error(), "bech32") || strings.Contains(err.Error(), "unknown flag") || strings.Contains(err.Error(), "unknown shorthand") {
		t.Fatalf("the real dendrad did not parse the simulation: %v", err)
	}
}

func TestSettleAnswerChecksReserveUnderSigningLock(t *testing.T) {
	fake(t, "echo 'gas estimate: 120000' >&2")
	t.Setenv(GasPriceEnv, "0.0025udndr")
	c := &Chain{ID: "m1", ChainID: "dendra"}
	declined := errors.New("reserve exhausted")
	approve := func(fee uint64) error {
		if lock := lockFor(c.ID); lock.TryLock() {
			lock.Unlock()
			t.Fatal("another paying message could sign while the reserve is checked")
		}
		return declined
	}
	attempted, _, err := c.SettleAnswer("w123", "dendra1operator", approve, func() error {
		t.Fatal("reserved a refused settlement")
		return nil
	})
	if attempted || !errors.Is(err, declined) {
		t.Fatalf("reserve refusal: attempted %t, err %v", attempted, err)
	}
}
