package presence

import (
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

// Every read of the task carries the node flags before the "--" terminator, the epoch's included
// (miner.py::read_plan_applied, read_jobs_version: [..., "--output", "json", *_node()]).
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

// json.dumps with ensure_ascii escapes `DEL` (U+007F), as every character outside space to tilde.
func TestPyQuoteEscapesDEL(t *testing.T) {
	bs := string(rune(92))
	if got, want := pyQuote("a"+string(rune(0x7f))+"b~ "), `"a`+bs+`u007fb~ "`; got != want {
		t.Fatalf("pyQuote %q, want %q", got, want)
	}
}
