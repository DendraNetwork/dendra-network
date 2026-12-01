package chaincli

import (
	"strings"
	"testing"
)

// A juror can sign its seal and its reveal, and only through the closed list: each reaches the CLI with the
// message name, the identity and the pinned chain id, as any other miner message. They are work messages, as
// the chain exempts them (x/jobs/keeper/free_work.go::freeWorkMiner, MsgSealVerdict and MsgRevealVerdict).
func TestSealedMessagesAreSignedThroughTheClosedList(t *testing.T) {
	fake(t, `echo "$@"`)
	c := Chain{ID: "dm1juror", ChainID: "dendra-bench", Backend: "test"}
	for _, m := range []string{"seal-verdict", "reveal-verdict"} {
		if !Messages[m] || !WorkMessages[m] {
			t.Fatalf("%s: in Messages %v, in WorkMessages %v", m, Messages[m], WorkMessages[m])
		}
		out, err := c.Tx(m, []string{"job1", "dm1juror", "audit", "1", "x"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out, "tx jobs "+m+" ") || !strings.Contains(out, "--from dm1juror") ||
			!strings.Contains(out, "--chain-id dendra-bench") || !strings.HasSuffix(strings.TrimSpace(out), "-- job1 dm1juror audit 1 x") {
			t.Fatalf("%s reached the CLI as %q", m, out)
		}
	}
	if _, err := c.Tx("seal-verdicts", nil, nil); err == nil {
		t.Fatal("a name outside the closed list was signed")
	}
}
