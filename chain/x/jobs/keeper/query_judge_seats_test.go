package keeper_test

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A judge learns where it sits, and until when it may seal and reveal, from JudgeSeats: before it, the kit
// walked the whole job list every few seconds and read the clock from the block results of the anchoring
// block, which the public RPC refuses. These cases drive the handler on anchors written as the chain writes
// them, and on the anchors it must leave out: a human dispute mark that names the miner, a job resolved or
// gone under a stale anchor, an id that only starts like the miner's. They compare the raw store around the
// call, cross the bound of one call, and refuse a malformed request and an unreadable clock.

const jsMiner = "mJ"

func jsOpenJob(t *testing.T, f *fixture, id string) {
	t.Helper()
	require.NoError(t, gvSetJob(f, f.ctx, id, types.Job{JobId: id, State: "open+paid+optimistic+disputed"}))
}

func TestJudgeSeatsListsTheOpenSeatsWithTheirClockAndWritesNothing(t *testing.T) {
	f := initFixture(t)
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(777)
	qs := keeper.NewQueryServerImpl(f.keeper)
	k := f.keeper
	set := func(key, members string) { require.NoError(t, k.AuditCommittee.Set(f.ctx, key, members)) }

	// jA: a sealed audit jury in its second round; the miner sealed and has not revealed.
	jsOpenJob(t, f, "jA")
	set("jA", "mX,"+jsMiner)
	require.NoError(t, k.CommitteeSince.Set(f.ctx, "jA", 100))
	require.NoError(t, k.VerdictRounds.Set(f.ctx, "jA", types.VerdictRound{JuryKey: "jA", Round: 2, CommitEnd: 340,
		RevealEnd: 400, MaxRounds: 2, CommitBlocks: 120, RevealBlocks: 60, Retired: []string{"mOld"}}))
	require.NoError(t, k.VerdictSeals.Set(f.ctx, collections.Join("jA", jsMiner), types.VerdictSeal{JuryKey: "jA", MinerId: jsMiner, Round: 2}))
	// jB: the miner sits on the sealed redo jury, not on the audit jury, and sealed there.
	jsOpenJob(t, f, "jB")
	redo := keeper.RedoAnchorKeyForTest("jB")
	set("jB", "mY")
	set(redo, jsMiner)
	require.NoError(t, k.CommitteeSince.Set(f.ctx, redo, 210))
	require.NoError(t, k.VerdictRounds.Set(f.ctx, redo, types.VerdictRound{JuryKey: redo, Round: 1, CommitEnd: 330,
		RevealEnd: 390, MaxRounds: 1, CommitBlocks: 120, RevealBlocks: 60}))
	require.NoError(t, k.VerdictSeals.Set(f.ctx, collections.Join(redo, jsMiner), types.VerdictSeal{JuryKey: redo, MinerId: jsMiner, Round: 1}))
	// jH: an open audit jury; the miner sits there, with no clock to report.
	jsOpenJob(t, f, "jH")
	set("jH", jsMiner)
	// jI: a padded id is no seat for the seal handler (judge.go::anchoredOn matches exactly), so none here.
	jsOpenJob(t, f, "jI")
	set("jI", " "+jsMiner)
	// jC: a human dispute mark that names the miner seats nobody.
	jsOpenJob(t, f, "jC")
	set(keeper.HumanDisputeKeyForTest("jC"), jsMiner)
	// jD: a resolved job under a stale anchor; jE: an anchor whose job is gone.
	require.NoError(t, gvSetJob(f, f.ctx, "jD", types.Job{JobId: "jD", State: "open+paid+optimistic+resolved"}))
	set("jD", jsMiner)
	set("jE", jsMiner)
	// jF: ids that only look like the miner's.
	jsOpenJob(t, f, "jF")
	set("jF", jsMiner+"x,x"+jsMiner)
	// jG: a sealed audit jury in its first round, sealed and revealed; no anchoring height on record.
	jsOpenJob(t, f, "jG")
	set("jG", jsMiner)
	require.NoError(t, k.VerdictRounds.Set(f.ctx, "jG", types.VerdictRound{JuryKey: "jG", Round: 1, CommitEnd: 520,
		RevealEnd: 580, MaxRounds: 1, CommitBlocks: 120, RevealBlocks: 60}))
	require.NoError(t, k.VerdictSeals.Set(f.ctx, collections.Join("jG", jsMiner), types.VerdictSeal{JuryKey: "jG", MinerId: jsMiner, Round: 1}))
	require.NoError(t, k.VerdictReveals.Set(f.ctx, collections.Join("jG", jsMiner), types.VerdictReveal{JuryKey: "jG", MinerId: jsMiner, Round: 1}))

	kv := jobsKV(t, f)
	before := kvSnapshot(t, kv)
	resp, err := qs.JudgeSeats(f.ctx, &types.QueryJudgeSeatsRequest{MinerId: jsMiner})
	require.NoError(t, err)
	require.Equal(t, before, kvSnapshot(t, kv), "a query writes nothing")
	require.Equal(t, int64(777), resp.Height, "the height of the state read, so the kit compares the clock with it")
	require.Empty(t, resp.NextKey, "a dozen anchors are far below the bound: the walk reached the end")
	require.Equal(t, []types.JudgeSeat{
		{JobId: "jA", Jury: types.JuryKind_JURY_KIND_AUDIT, AnchoredHeight: 100, SealedJury: true, Round: 2, CommitEnd: 340,
			RevealEnd: 400, MaxRounds: 2, CommitBlocks: 120, RevealBlocks: 60, SealPosted: true},
		{JobId: "jB", Jury: types.JuryKind_JURY_KIND_REDO, AnchoredHeight: 210, SealedJury: true, Round: 1, CommitEnd: 330,
			RevealEnd: 390, MaxRounds: 1, CommitBlocks: 120, RevealBlocks: 60, SealPosted: true},
		{JobId: "jG", Jury: types.JuryKind_JURY_KIND_AUDIT, SealedJury: true, Round: 1, CommitEnd: 520, RevealEnd: 580,
			MaxRounds: 1, CommitBlocks: 120, RevealBlocks: 60, SealPosted: true, RevealPosted: true},
		{JobId: "jH", Jury: types.JuryKind_JURY_KIND_AUDIT},
	}, resp.Seats)

	// Another miner sees its own seats only.
	other, err := qs.JudgeSeats(f.ctx, &types.QueryJudgeSeatsRequest{MinerId: "mY"})
	require.NoError(t, err)
	require.Equal(t, []types.JudgeSeat{{JobId: "jB", Jury: types.JuryKind_JURY_KIND_AUDIT}}, other.Seats)
}

// One call reads at most JudgeSeatsScanLimitForTest anchors. Past it the answer carries next_key, and the
// calls that follow it list every seat once, none twice and none lost. At exactly the bound, no next_key.
func TestJudgeSeatsCrossesItsBoundWithNextKey(t *testing.T) {
	limit := keeper.JudgeSeatsScanLimitForTest
	for _, tc := range []struct {
		name    string
		anchors int
		calls   int
	}{
		{"exactly the bound", limit, 1},
		{"one past the bound", limit + 1, 2},
		{"twice the bound and three", 2*limit + 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			qs := keeper.NewQueryServerImpl(f.keeper)
			var want []string
			for i := 0; i < tc.anchors; i++ {
				id := fmt.Sprintf("j%05d", i)
				jsOpenJob(t, f, id)
				members := "mOther"
				// The last anchor of each call is a seat too, so a resumption that read it again would list it twice.
				if i%3 == 0 || (i+1)%limit == 0 || i == tc.anchors-1 {
					members += "," + jsMiner
					want = append(want, id)
				}
				require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, id, members))
			}
			var got []string
			after, calls := "", 0
			for {
				calls++
				require.LessOrEqual(t, calls, tc.calls, "more calls than the bound allows")
				resp, err := qs.JudgeSeats(f.ctx, &types.QueryJudgeSeatsRequest{MinerId: jsMiner, StartAfter: after})
				require.NoError(t, err)
				for _, s := range resp.Seats {
					got = append(got, s.JobId)
				}
				if resp.NextKey == "" {
					break
				}
				after = resp.NextKey
			}
			require.Equal(t, tc.calls, calls)
			require.Equal(t, want, got)
		})
	}
}

func TestJudgeSeatsRefusesAMalformedRequest(t *testing.T) {
	f := initFixture(t)
	qs := keeper.NewQueryServerImpl(f.keeper)
	_, err := qs.JudgeSeats(f.ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = qs.JudgeSeats(f.ctx, &types.QueryJudgeSeatsRequest{MinerId: "  "})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "an empty id names no miner: no seat would hide the mistake")
}

// A clock or an anchoring height the store cannot decode fails the answer: a list without that seat, or
// with a zero in its place, would read as "not seated" or "seated at genesis".
func TestJudgeSeatsFailsOnAnUnreadableClock(t *testing.T) {
	for _, prefix := range [][]byte{types.VerdictRoundKey.Bytes(), types.CommitteeSinceKey.Bytes()} {
		f := initFixture(t)
		qs := keeper.NewQueryServerImpl(f.keeper)
		jsOpenJob(t, f, "jA")
		require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jA", jsMiner))
		jobsKV(t, f).Set(append(append([]byte{}, prefix...), []byte("jA")...), []byte{0xff, 0xff, 0xff})
		resp, err := qs.JudgeSeats(f.ctx, &types.QueryJudgeSeatsRequest{MinerId: jsMiner})
		require.Nil(t, resp, string(prefix))
		require.Equal(t, codes.Internal, status.Code(err), string(prefix))
	}
}
