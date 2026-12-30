package presence

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

type nodeChain struct {
	fakeChain
	calls [][]string
}

func (n *nodeChain) NodeFlags() []string { return []string{"--node", "tcp://node:26657"} }
func (n *nodeChain) Run(args ...string) Answer {
	n.calls = append(n.calls, append([]string{}, args...))
	return Answer{Out: "{}", Ran: true}
}

// Every read of the task carries the node flags before the "--" terminator, the epoch's included.
func TestReaderPutsNodeFlagsBeforeTheTerminator(t *testing.T) {
	c := &nodeChain{}
	read := Reader(c)
	read("query", "upgrade", "applied", "--output", "json", "--", Epoch15Plan)
	read("status")
	e := &Epoch{Run: read}
	e.Tick(time.Unix(1000, 0), true)
	want := [][]string{
		{"query", "upgrade", "applied", "--output", "json", "--node", "tcp://node:26657", "--", Epoch15Plan},
		{"status", "--node", "tcp://node:26657"},
		{"query", "upgrade", "applied", "--output", "json", "--node", "tcp://node:26657", "--", Epoch15Plan},
		{"query", "upgrade", "module-versions", "--output", "json", "--node", "tcp://node:26657", "--", "jobs"},
	}
	if !reflect.DeepEqual(c.calls, want) {
		t.Fatalf("calls %q", c.calls)
	}
}

func TestGateFollowsTheRegistry(t *testing.T) {
	reg := identity.Registration{State: identity.RegistryPresent, Operator: "addr", EncPubkey: " CD00 ", VRFPubkey: "AB"}
	g := Gate{Local: "cd00", Operator: "addr", VRF: "ab", Read: func() identity.Registration { return reg }}
	for _, state := range []string{identity.RegistryUnread, identity.RegistryAbsent, identity.RegistryPresent, identity.RegistryUnread} {
		reg.State = state
		ok, why := g.Allowed()
		if ok != (state == identity.RegistryPresent) || (!ok && why == "") {
			t.Fatal(state, ok, why)
		}
	}
	reg.State = identity.RegistryPresent
	reg.EncPubkey = ""
	if ok, why := g.Allowed(); ok || why != KeyDiffers {
		t.Fatal(ok, why)
	}
}

func TestReceiptBytes(t *testing.T) {
	p := Prover{Dir: t.TempDir()}
	if !p.remember("A\x7f", Pending, pair{"epoch", 9}, pair{"earlier", []string{"a\n", "ö", "b\""}}, pair{"sends", 2}) {
		t.Fatal("receipt write failed")
	}
	const want = `{"challenge": "A\u007f", "state": "pending", "epoch": 9, "earlier": ["a\n", "\u00f6", "b\""], "sends": 2}
`
	got, err := os.ReadFile(filepath.Join(p.Dir, RecordName))
	if err != nil || string(got) != want {
		t.Fatalf("receipt = %q, error %v", got, err)
	}
}

func TestKitFlagRequiresTheRightVerb(t *testing.T) {
	a := Answer{Ran: true, Out: "Usage:\r\n\n  dendrad tx jobs prove-availability [flags]\r", Err: "flags:\u2028  --kit-version uint"}
	base := []string{"tx", "jobs"}
	if Offers(a, base, "prove-availability", "--kit-version") != 1 || Offers(a, base, "prove", "--kit-version") != 0 {
		t.Fatal("kit version flag attributed to the wrong verb")
	}
	if got := TxErr("header\runknown flag: --kit-version\nmore"); got != "unknown flag: --kit-version" {
		t.Errorf("transaction error = %q", got)
	}
}

func TestUpgradeNeedsValidHeightsAndVersions(t *testing.T) {
	for _, tc := range []struct{ plan, modules string }{
		{`{"height":"9223372036854775808"}`, `{}`},
		{`{}`, `{"module_versions":[{"name":"jobs"}]}`},
		{`{}`, `{"module_versions":[{"name":"jobs","version":"0"}]}`},
		{`{}`, `{"module_versions":[{"name":"jobs","version":"1"},{"name":"jobs","version":"2"}]}`},
	} {
		run := func(args ...string) Answer {
			if args[2] == "applied" {
				return Answer{Ran: true, Out: tc.plan}
			}
			return Answer{Ran: true, Out: tc.modules}
		}
		if state, _, _ := ReadEpoch(run); state != EpochUnknown {
			t.Errorf("%v gave %s", tc, state)
		}
	}
}
