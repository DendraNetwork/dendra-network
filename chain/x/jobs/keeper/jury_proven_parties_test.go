package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G125: a jury excludes a primary's parties only by addresses the primary proves it holds.
//
// The operator and the payout address of a miner are labels its creator writes with MsgUpdateMiner, for free and
// at any time, without any signature of the address it names. The jury used to exclude every candidate operated by
// or paid at either label of the primary (audit_committee.go::juryExclusions), so a primary that named the operator
// of honest jurors took them off its own jury, between its commit and its lottery, and back after. The measure
// (red on the tree before): ten jurors under one honest operator and five of the primary's own, each under an
// operator of its own; the primary names the honest operator, and its jury is its five jurors and nobody else,
// above the floor of four, every seat its own. Now the exclusion reads two addresses the primary holds the key of:
// its creator, the address its id derives from, and the operator that signed its commit on the job, which the
// commit handler requires to be its operator at that moment (msg_server_commit.go::CreateCommit).

// tsPrimaryCommit stores the commit of minerID on job id signed by signer, as CreateCommit leaves it.
func tsPrimaryCommit(t *testing.T, f *fixture, id, minerID, signer string) {
	t.Helper()
	key := id + "__" + minerID
	require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{Creator: signer, JobId: key, ResultCommit: "r"}))
}

// tsCount is how many of ids are in got.
func tsCount(got, ids []string) int {
	in := map[string]bool{}
	for _, id := range got {
		in[id] = true
	}
	n := 0
	for _, id := range ids {
		if in[id] {
			n++
		}
	}
	return n
}

// A primary names the operator of ten honest jurors as its operator, or as its payout address: they keep their
// seats, and its five own jurors hold five seats of fifteen.
func TestTSAPrimaryCannotNameHonestJurorsOffItsJury(t *testing.T) {
	f := initFixture(t)
	g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	w := welcomeMiner(t, f, 1, 0)
	y := ssAddr20(t, f, "ts-honest-operator-Y")
	honest := g125JurorsOf(t, f, 100, 10, y)
	own := g125Jurors(t, f, 140, 5)
	id := "label"
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	tsPrimaryCommit(t, f, id, w.MinerId, w.Operator)

	for name, msg := range map[string]*types.MsgUpdateMiner{
		"operator": {Creator: w.Creator, MinerId: w.MinerId, Operator: y, PayoutAddress: w.Creator},
		"payee":    {Creator: w.Creator, MinerId: w.MinerId, Operator: w.Creator, PayoutAddress: y},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := srv.UpdateMiner(f.ctx, msg)
			require.NoError(t, err)
			got, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, id, w.MinerId, g125Gov(t, f))
			require.NoError(t, err)
			t.Logf("jury of %d seats: %d honest, %d of the primary's own", len(got), tsCount(got, honest), tsCount(got, own))
			require.Len(t, got, int(r189AuditCommitteeDrawSize), "every juror keeps its seat")
			require.Equal(t, len(honest), tsCount(got, honest), "the honest operator the primary names stays on its jury")
		})
	}
}

// The operator that signed the primary's commit on the job does operate it: its jurors stay off the jury even when
// the primary names another operator afterwards. Ten jurors of that operator, five others: a jury of five.
func TestTSTheOperatorThatSignedThePrimarysWorkStaysOffItsJury(t *testing.T) {
	f := initFixture(t)
	g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	w := welcomeMiner(t, f, 1, 0)
	y := ssAddr20(t, f, "ts-farm-operator-Y")
	farm := g125JurorsOf(t, f, 100, 10, y)
	others := g125Jurors(t, f, 140, 5)
	id := "signed"
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	tsPrimaryCommit(t, f, id, w.MinerId, y)
	_, err := srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: w.Creator, MinerId: w.MinerId, Operator: w.Creator, PayoutAddress: w.Creator})
	require.NoError(t, err)

	got, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, id, w.MinerId, g125Gov(t, f))
	require.NoError(t, err)
	require.Zero(t, tsCount(got, farm), "the operator that signed the primary's work holds no seat")
	require.ElementsMatch(t, others, got)
}

// A juror operated by, or paid at, the primary's creator works for the primary: it stays off the jury, whatever
// labels the primary carries.
func TestTSAJurorThatWorksForThePrimarysCreatorStaysOffItsJury(t *testing.T) {
	for _, label := range []string{"operator", "payee"} {
		t.Run(label, func(t *testing.T) {
			f := initFixture(t)
			g125Params(t, f)
			welcomeAt(f, 9*welcomeDay)
			srv := keeper.NewMsgServerImpl(f.keeper)
			w := welcomeMiner(t, f, 1, 0)
			jurors := g125Jurors(t, f, 100, 6)
			j, err := f.keeper.Miner.Get(f.ctx, jurors[0])
			require.NoError(t, err)
			if label == "operator" {
				j.Operator = w.Creator
			} else {
				j.PayoutAddress = w.Creator
			}
			require.NoError(t, f.keeper.Miner.Set(f.ctx, jurors[0], j))
			z := ssAddr20(t, f, "ts-elsewhere-Z")
			id := "creator-" + label
			g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
			tsPrimaryCommit(t, f, id, w.MinerId, w.Operator)
			_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: w.Creator, MinerId: w.MinerId, Operator: z, PayoutAddress: z})
			require.NoError(t, err)

			got, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, id, w.MinerId, g125Gov(t, f))
			require.NoError(t, err)
			require.NotContains(t, got, jurors[0], "a juror working for the primary's creator holds no seat")
			require.Len(t, got, len(jurors)-1)
		})
	}
}

// The re-adjudication jury reads the same proven parties (redo_committee.go::anchorRedoCommittee): the operator
// that signed the primary's work stays off, and an operator the primary only names stays on.
func TestTSTheRedoJuryReadsTheSameProvenParties(t *testing.T) {
	for _, signedByY := range []bool{true, false} {
		t.Run(map[bool]string{true: "signed by Y", false: "Y named"}[signedByY], func(t *testing.T) {
			f := initFixture(t)
			g125Params(t, f)
			welcomeAt(f, 9*welcomeDay)
			srv := keeper.NewMsgServerImpl(f.keeper)
			w := welcomeMiner(t, f, 1, 0)
			y := ssAddr20(t, f, "ts-redo-operator-Y")
			farm := g125JurorsOf(t, f, 100, 6, y)
			g125Jurors(t, f, 140, 6)
			id := "redo"
			g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
			label := y
			if signedByY {
				tsPrimaryCommit(t, f, id, w.MinerId, y)
				label = w.Creator
			} else {
				tsPrimaryCommit(t, f, id, w.MinerId, w.Operator)
			}
			_, err := srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: w.Creator, MinerId: w.MinerId, Operator: label, PayoutAddress: label})
			require.NoError(t, err)
			require.NoError(t, f.keeper.BlockHash.Set(f.ctx, welcomeHeight, []byte("ts-redo-block-hash")))
			require.NoError(t, f.keeper.AnchorRedoCommitteeForTest(f.ctx, id, w.MinerId, g125Gov(t, f)))
			raw, err := f.keeper.AuditCommittee.Get(f.ctx, keeper.RedoAnchorKeyForTest(id))
			require.NoError(t, err)
			got := strings.Split(raw, ",")
			if signedByY {
				require.Zero(t, tsCount(got, farm), "the operator that signed the primary's work holds no seat")
			} else {
				require.NotZero(t, tsCount(got, farm), "the operator the primary only names keeps its seats")
			}
		})
	}
}
