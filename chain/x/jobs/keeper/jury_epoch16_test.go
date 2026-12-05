package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The votes are inputs here. The live rehearsal obtains them from the Go miners.
// The keeper settles the primary's work, draws the jury and accounts for every escrow.
func TestEpoch16JurySettlements(t *testing.T) {
	f := initFixture(t)
	welcomeAt(f, welcomeDay)
	g125Params(t, f)
	p := hpSet(t, f, func(p *types.Params) {
		p.SealedVerdicts = true
		p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = 120, 60, 2
		p.FeeBurnBps, p.ProtocolFeeBps, p.JudgeShareBps = 500, 1500, 800
		p.SilenceSlashBps = 0
	})
	srv := keeper.NewMsgServerImpl(f.keeper)
	n := s14DrawSize(t)
	ops := make(map[string]string)
	ids := make([]string, n+1)
	for i := range ids {
		id := fmt.Sprintf("miner-%02d", i)
		ids[i] = id
		ops[id] = hpMiner(t, f, id, p.MinStake)
		require.NoError(t, f.keeper.MinerRegisteredTime.Set(f.ctx, id, welcomeGenesis))
	}

	for i := 0; i < 15; i++ {
		jid, primary := fmt.Sprintf("job-%02d", i), ids[i]
		start := welcomeHeight + int64(i)*200
		at(f, start, welcomeGenesis+welcomeDay+5*start)
		client := hpJob(t, f, jid, r189NewcomerMaxFee, hpSame(primary))
		balance := ssBal(t, f, ops[primary])
		_, err := srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: client, JobId: jid})
		require.NoError(t, err)
		draw := start + 1
		require.NoError(t, f.keeper.RunOptimisticAuditForTest(s5At(f, draw), draw, g125Seed))
		committee, err := f.keeper.AuditCommittee.Get(f.ctx, jid)
		require.NoError(t, err, jid)
		jurors := strings.Split(committee, ",")
		require.Len(t, jurors, n)
		require.NotContains(t, jurors, primary)
		round, err := f.keeper.VerdictRounds.Get(f.ctx, jid)
		require.NoError(t, err)
		require.Equal(t, draw+120, round.CommitEnd)
		require.Equal(t, draw+180, round.RevealEnd)
		silent := i == 14
		for j, id := range jurors {
			vote := vVal
			if silent || j >= 10 {
				vote = vAbs
			}
			salt := s5Salt(i*n + j)
			require.NoError(t, s5Seal(f, srv, round.CommitEnd, jid, id, ops[id], vote, salt))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, round.CommitEnd)))
		for j, id := range jurors {
			vote := vVal
			if silent || j >= 10 {
				vote = vAbs
			}
			require.NoError(t, s5Reveal(f, srv, round.CommitEnd+1, jid, id, ops[id], vote, s5Salt(i*n+j)))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, round.RevealEnd)))
		job, err := f.keeper.Job.Get(f.ctx, jid)
		require.NoError(t, err)
		require.Empty(t, job.SlashRecords)
		for _, id := range ids {
			miner, err := f.keeper.Miner.Get(f.ctx, id)
			require.NoError(t, err)
			require.Equal(t, p.MinStake, miner.Stake, "%s stake of %s", jid, id)
		}
		paid := ssBal(t, f, ops[primary]) - balance
		refund := ssBal(t, f, client)
		if silent {
			require.Contains(t, job.State, "+resolved+unwound")
			require.Equal(t, r189NewcomerMaxFee, refund)
			require.Zero(t, paid)
		} else {
			require.Contains(t, job.State, "+resolved+vindicated+quorum")
			require.Equal(t, g125MinerNet, paid)
			require.Zero(t, refund)
		}
		t.Logf("%s primary=%s draw=%d commit_end=%d reveal_end=%d state=%s paid=%d refund=%d", jid, primary, draw, round.CommitEnd, round.RevealEnd, job.State, paid, refund)
	}
}
