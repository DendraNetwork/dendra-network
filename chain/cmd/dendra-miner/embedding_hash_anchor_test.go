package main

// G154 on the kit's side: a primary commit carries the hash of its embedding, never the embedding, on a chain that
// reads the answer hash; the hash is decided at anchoring by the reading that decides the answer flag, so the two
// always travel together. Each case fails when that link is cut.

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// shippedCommitAnswerReadBelow is the value the package gives commitAnswerReadBelow, kept before init below replaces it.
var shippedCommitAnswerReadBelow = commitAnswerReadBelow

// The package's benches read no chain version: a commit that goes without the answer flag goes as on a chain read
// below jobs 5, the path their fixtures were written for; the cases below answer each way on purpose.
func init() { commitAnswerReadBelow = func() bool { return true } }

func TestCommitAnswerReadBelowIsThePresenceReading(t *testing.T) {
	if reflect.ValueOf(shippedCommitAnswerReadBelow).Pointer() != reflect.ValueOf(presence.CommitAnswerReadBelow).Pointer() {
		t.Fatal("the anchoring does not ask presence.CommitAnswerReadBelow")
	}
}

// answerFlagsFor replaces commitAnswerFlags for one test: the chain reads the answer hash when reads is true.
func answerFlagsFor(t *testing.T, reads bool) {
	t.Helper()
	saved := commitAnswerFlags
	t.Cleanup(func() { commitAnswerFlags = saved })
	commitAnswerFlags = func(h string) []string {
		if !reads || h == "" {
			return nil
		}
		return []string{"--answer-hash", h}
	}
}

func anchorMiner() *miner {
	return &miner{id: "dm1g154", sk: bytes.Repeat([]byte{0x11}, 32)}
}

// On a chain that reads the answer hash, the result is the embedding hash under the job, the miner, the weights the
// entry names and the miner's prompt salt for the job, and it carries none of the vector's text.
func TestAnchoredResultHashesTheEmbeddingWhenTheAnswerFlagGoes(t *testing.T) {
	answerFlagsFor(t, true)
	m := anchorMiner()
	const jid, vec, weights = "job1763700000000a", "12,-3,7", "w154"
	e := object{"commit": vec, "answer_hash": strings.Repeat("5e", 32), "weights_hash": weights}
	got, _ := m.anchoredNow(jid+"__"+m.id, e)
	want := jobstypes.EmbeddingHash(jid, m.id, weights, reveal.PromptSalt(m.sk, jid), vec)
	if got != want {
		t.Fatalf("anchored %q, want the embedding hash %q", got, want)
	}
	if !jobstypes.IsAnswerHash(got) || strings.Contains(got, ",") {
		t.Fatalf("anchored %q is not a hash", got)
	}
	if err := jobstypes.ValidateCommitResult(jobstypes.CommitKeyPrimary, got); err != nil {
		t.Fatalf("the chain refuses the anchored result: %v", err)
	}
	// Each part binds: another salt, other weights or another job give another hash.
	if other := jobstypes.EmbeddingHash(jid, m.id, "", reveal.PromptSalt(m.sk, jid), vec); other == got {
		t.Fatal("the weights do not bind the hash")
	}
	if other := anchoredOf(m, "job1763700000000b__"+m.id, e); other == got {
		t.Fatal("the job does not bind the hash")
	}
}

// readBelowFor replaces commitAnswerReadBelow for one test: the chain's jobs module was read below version 5 when
// below is true.
func readBelowFor(t *testing.T, below bool) {
	t.Helper()
	saved := commitAnswerReadBelow
	t.Cleanup(func() { commitAnswerReadBelow = saved })
	commitAnswerReadBelow = func() bool { return below }
}

// On a chain read below jobs 5 (no flag goes), the commit sends the embedding as before: such a chain would refuse a
// hash it cannot open.
func TestAnchoredResultSendsTheEmbeddingOnAChainReadBelow(t *testing.T) {
	answerFlagsFor(t, false)
	readBelowFor(t, true)
	m := anchorMiner()
	e := object{"commit": "12,-3,7", "answer_hash": strings.Repeat("5e", 32), "weights_hash": "w154"}
	if got := anchoredOf(m, "job1__"+m.id, e); got != "12,-3,7" {
		t.Fatalf("anchored %q, want the embedding", got)
	}
}

// When no answer flag goes and the chain is not read below jobs 5 (its version unread, this dendrad without the flag,
// or an entry of an earlier kit without an answer hash), nothing is anchored: the embedding never goes to a chain
// that may refuse it after its nodes have seen it, and the anchoring is tried again later.
func TestAnchoredResultSendsNothingWhenTheFlagCannotGo(t *testing.T) {
	readBelowFor(t, false)
	m := anchorMiner()
	answerFlagsFor(t, false)
	e := object{"commit": "12,-3,7", "answer_hash": strings.Repeat("5e", 32), "weights_hash": "w154"}
	if got := anchoredOf(m, "job1__"+m.id, e); got != "" {
		t.Fatalf("anchored %q without the answer flag on a chain not read below, want nothing", got)
	}
	answerFlagsFor(t, true)
	if got := anchoredOf(m, "job1__"+m.id, object{"commit": "12,-3,7"}); got != "" {
		t.Fatalf("anchored %q without an answer hash, want nothing", got)
	}
}

// The anchoring sends no transaction when nothing may be anchored, and says it is not anchored.
func TestAnchorSendsNoCommitWhenTheFlagCannotGo(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	answerFlagsFor(t, false)
	readBelowFor(t, false)
	m := &miner{id: "dm1miner", chain: chain{chaincli.Chain{ID: "dm1miner", ChainID: "dendra-bench", Backend: "test"}}}
	e := object{"commit": "12,-3,7", "pcommit": "p1", "answer_hash": strings.Repeat("5e", 32), "weights_hash": "w154"}
	if m.anchor("job1__dm1miner", e, 1) {
		t.Fatal("anchored without the answer flag")
	}
	if calls := f.read("calls.log"); strings.Contains(calls, "create-commit") || strings.Contains(calls, "12,-3,7") {
		t.Fatalf("a commit went out:\n%s", calls)
	}
}

// The answer flag is read once per anchoring: the result and the flags of one commit come from the same reading.
func TestAnchorReadsTheAnswerFlagOnce(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	readBelowFor(t, false)
	saved := commitAnswerFlags
	t.Cleanup(func() { commitAnswerFlags = saved })
	reads := 0
	commitAnswerFlags = func(h string) []string {
		reads++
		if reads > 1 {
			return nil
		}
		return []string{"--answer-hash", h}
	}
	m := &miner{id: "dm1miner", sk: bytes.Repeat([]byte{0x11}, 32), chain: chain{chaincli.Chain{ID: "dm1miner", ChainID: "dendra-bench", Backend: "test"}}}
	h := strings.Repeat("5e", 32)
	e := object{"commit": "12,-3,7", "pcommit": "p1", "answer_hash": h, "weights_hash": "w154"}
	m.anchor("job1__dm1miner", e, 1)
	calls := f.read("calls.log")
	if reads != 1 {
		t.Fatalf("the answer flag was read %d times", reads)
	}
	if !strings.Contains(calls, "--answer-hash "+h) || strings.Contains(calls, "12,-3,7") {
		t.Fatalf("the commit does not carry the hash and its flag together:\n%s", calls)
	}
}

// An entry that already holds a hash is sent as it is, never hashed twice.
func TestAnchoredResultKeepsAHashAsItIs(t *testing.T) {
	answerFlagsFor(t, true)
	m := anchorMiner()
	h := strings.Repeat("ab", 32)
	e := object{"commit": h, "answer_hash": strings.Repeat("5e", 32), "weights_hash": "w154"}
	if got := anchoredOf(m, "job1__"+m.id, e); got != h {
		t.Fatalf("anchored %q, want the hash as journaled", got)
	}
}

// anchoredOf is the result an anchoring would send now for key and e.
func anchoredOf(m *miner, key string, e object) string {
	r, _ := m.anchoredNow(key, e)
	return r
}
