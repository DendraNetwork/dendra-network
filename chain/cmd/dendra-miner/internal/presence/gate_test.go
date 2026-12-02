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

// The two guards of miner.py::main::_presence_turn: registration_allows_proof (absent stops in silence,
// unread lets the proof go) and _enc_state == ENC_MISMATCH (noted); an unread registry keeps the last reading.
func TestGateFollowsTheRegistry(t *testing.T) {
	local := "cd" + "00"
	steps := []struct {
		reg  identity.Registration
		ok   bool
		why  string
		name string
	}{
		{identity.Registration{State: identity.RegistryUnread}, true, "", "unread at first"},
		{identity.Registration{State: identity.RegistryPresent, EncPubkey: " CD00 "}, true, "", "the anchored key"},
		{identity.Registration{State: identity.RegistryPresent}, true, "", "no key anchored"},
		{identity.Registration{State: identity.RegistryPresent, EncPubkey: "ab00"}, false, KeyDiffers, "another key"},
		{identity.Registration{State: identity.RegistryUnread}, false, KeyDiffers, "unread keeps the mismatch"},
		{identity.Registration{State: identity.RegistryAbsent}, false, "", "absent"},
		{identity.Registration{State: identity.RegistryUnread}, false, "", "unread keeps absent"},
		{identity.Registration{State: identity.RegistryPresent, EncPubkey: "cd00"}, true, "", "registered again"},
	}
	var reg identity.Registration
	g := &Gate{ID: "dm1x", Local: local, Read: func() identity.Registration { return reg }}
	for _, s := range steps {
		reg = s.reg
		ok, why := g.Allowed()
		if ok != s.ok || why != s.why {
			t.Fatalf("%s: (%v, %q), want (%v, %q)", s.name, ok, why, s.ok, s.why)
		}
	}
}

// json.dumps with ensure_ascii escapes `DEL` (U+007F), as every character outside space to tilde.
func TestPyQuoteEscapesDEL(t *testing.T) {
	bs := string(rune(92))
	if got, want := pyQuote("a"+string(rune(0x7f))+"b~ "), `"a`+bs+`u007fb~ "`; got != want {
		t.Fatalf("pyQuote %q, want %q", got, want)
	}
}
