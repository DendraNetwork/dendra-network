package keeper_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s14 (R234, "accept and write it"): a judge pay unit is counted at the reveal
// (judge_pay.go::noteJudgeSeat), per judge and not per audit, and is due whatever becomes of the audit. The units a
// jury revealed while its judge model was in force stay due after the model is revoked, whether the audit then
// closes as never audited or is judged again by the judge in force (R233): votes of good faith under a model in
// service. At most one unit per seat, so at most the jury's size per jury; at the mainnet genesis that size is the
// table's jobs.params.audit_committee_draw_size, 15, the number R234 writes. A rejudge pays its new jury by the
// same ordinary rule. The bench starts from the reviewer's TestRS1_UnitsLeftByRevealsBeforeTheRevocation (finding
// C3 of the review of follow-up s1), which was not in the tree.

// s14DrawSize reads the jury size of the mainnet genesis, jobs.params.audit_committee_draw_size of
// dendra/onchain-staging/mainnet-genesis-table.json (DENDRA_MAINNET_TABLE when it is set). The public tree has no
// dendra/onchain-staging, and there alone the bench skips; a table without the entry, or a value that is not a
// whole number, is red.
func s14DrawSize(t *testing.T) int {
	t.Helper()
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		staging := filepath.Join("..", "..", "..", "..", "dendra", "onchain-staging")
		if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
			t.Skipf("%s is not in this tree, which is then the public one: no mainnet table to read", staging)
		}
		path = filepath.Join(staging, "mainnet-genesis-table.json")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the mainnet genesis table")
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	v, ok := tab.Entries["jobs.params.audit_committee_draw_size"]["value"]
	require.True(t, ok, "%s has no value for jobs.params.audit_committee_draw_size", path)
	var s string
	require.NoError(t, json.Unmarshal(v, &s), "the draw size is written as a string of digits")
	n, err := strconv.Atoi(s)
	require.NoError(t, err, "jobs.params.audit_committee_draw_size %q", s)
	return n
}

func s14Units(t *testing.T, f *fixture, ids []string) (total uint64, most uint64) {
	t.Helper()
	for _, id := range ids {
		n := jrUnits(t, f, id)
		total += n
		if n > most {
			most = n
		}
	}
	return total, most
}

func TestG8S14_UnitsRevealedBeforeTheRevocationStayDueUpToTheJurySize(t *testing.T) {
	n := s14DrawSize(t)
	require.Equal(t, 15, n, "R234 writes at most 15 units per jury at the mainnet: the table's jury size moved, so must the decision's text")
	invalid := make([]types.VerdictVote, n)
	for i := range invalid {
		invalid[i] = vInv
	}

	t.Run("closed as never audited", func(t *testing.T) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops := s5Sealed(t, f, "jW", n)
		jrArm(t, f, "jW", true, false)
		rjVote(t, f, srv, "jW", ids, ops, invalid, 2, 13, 0)
		require.Error(t, s5Reveal(f, srv, 14, "jW", ids[0], ops[0], vInv, s5Salt(0)), "a seat reveals once")
		jrRevoke(f, 14)
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		require.Contains(t, s5State(t, f, "jW"), "+resolved+judgerevoked")
		total, most := s14Units(t, f, ids)
		t.Logf("jW: %d units owed after the closure, over %d seats", total, len(ids))
		require.Equal(t, uint64(n), total, "every judgement revealed in time stays due")
		require.Equal(t, uint64(1), most, "one unit per seat: at most the jury's size")
	})

	t.Run("judged again by the judge in force", func(t *testing.T) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops := s5Sealed(t, f, "jA", n)
		jrArm(t, f, "jA", true, false)
		rjJudge(f, rjJudge2, 5)
		sp, spOps := rjSpares(t, f, "jA", n, nil, rjJudge2)
		rjVote(t, f, srv, "jA", ids, ops, invalid, 2, 13, 0)
		jrRevoke(f, 14)
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		require.Equal(t, rjJudge2, rjJob(t, f, "jA").JudgeModelId, "premise: the audit is judged again")
		first, _ := s14Units(t, f, ids)
		require.Equal(t, uint64(n), first, "the first jury's units stay due across the rejudge")
		rjVote(t, f, srv, "jA", sp, spOps, invalid, 17, 27, 100)
		require.NoError(t, f.keeper.EndBlock(s5At(f, 31)))
		require.Contains(t, s5State(t, f, "jA"), "+resolved+clawed+quorum")
		again, most := s14Units(t, f, sp)
		total, _ := s14Units(t, f, ids)
		t.Logf("jA: %d units for the revoked judge's jury, %d for the new jury", total, again)
		require.Equal(t, uint64(n), total, "neither paid again nor taken back")
		require.Equal(t, uint64(n), again, "the new jury is paid by the ordinary rule")
		require.Equal(t, uint64(1), most)
	})
}
