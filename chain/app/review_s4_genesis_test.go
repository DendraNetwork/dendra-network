package app

import (
	"encoding/json"
	"math/rand"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Adversarial review of s4-mise, genesis lens.

// reviewMaxPeriods is a bound a table can be held to: 100 years of monthly tranches. The fiche's suite s6 says
// the bound is a value to decide; any bound would do for the test.
const reviewMaxPeriods = 1200

// s6: `periods` has no upper bound. A table that swaps periods and period_seconds (24 periods of 30 days
// written as 2 592 000 periods of 24 seconds) ends at the same date and is accepted. This test uses 100 000
// periods of 1 second for the startup pocket, then measures what the account costs on the chain it starts.
func TestReviewS4VestingPeriodsHaveNoUpperBound(t *testing.T) {
	f := newMainnetFixture(t)
	const n = 100_000
	f.vesting(PocketStartup)["periods"] = n
	f.vesting(PocketStartup)["period_seconds"] = 1
	gen, err := f.build(t)
	if err != nil {
		return // refused: the property holds
	}
	acc := f.genesisAccounts(t, gen)[f.pocket(PocketStartup)["address"].(string)].(*vestingtypes.PeriodicVestingAccount)
	bz, err := f.app.AppCodec().MarshalInterface(acc)
	require.NoError(t, err)
	t.Logf("startup pocket: %d periods, account %d bytes in the store, genesis app_state %d bytes", len(acc.VestingPeriods), len(bz), len(gen.AppState))

	// The chain starts on it, and a send from the startup pocket pays for reading and rewriting that account.
	c := f.startChain(t)
	startup := sdk.AccAddress(f.startupKey.PubKey().Address())
	to := sdk.AccAddress([]byte("vesting_spend_target"))
	a := f.app.AuthKeeper.GetAccount(c.headCtx(), startup)
	send := func(gas uint64) *abci.ExecTxResult {
		tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), f.app.TxConfig(),
			[]sdk.Msg{banktypes.NewMsgSend(startup, to, udndr(1))}, sdk.NewCoins(), gas, mainnetTestChainID,
			[]uint64{a.GetAccountNumber()}, []uint64{a.GetSequence()}, f.startupKey)
		require.NoError(t, err)
		txBz, err := f.app.TxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		rsp, err := f.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: f.app.LastBlockHeight() + 1, Time: mainnetTestTime.Add(10 * time.Second), Txs: [][]byte{txBz},
			NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		c.commit(t)
		return rsp.TxResults[0]
	}
	r := send(100_000_000) // the block max gas of the fixture's consensus parameters
	t.Logf("a 1 udndr send from the pocket: code %d, gas used %d (%s)", r.Code, r.GasUsed, r.Log)
	require.LessOrEqual(t, n, reviewMaxPeriods, "a table of %d periods is accepted, and each transaction of the pocket uses %d gas", n, r.GasUsed)
}

// The vesting schedule has no floor on period_seconds either: 24 periods of 1 second vest a pocket in 24
// seconds, and the table is accepted. Reported with s6, as the same missing sanity bound.
func TestReviewS4VestingPeriodSecondsHaveNoFloor(t *testing.T) {
	f := newMainnetFixture(t)
	f.vesting(PocketTeam)["period_seconds"] = 1
	_, err := f.build(t)
	require.Error(t, err, "12 tranches of one second each are accepted for the team pocket")
}

// s3, from the application: x/emission, wired in app.go::New, receives GPU presence from x/jobs and pays it at
// the miner's payee. The chain is the mainnet fixture's, with the presence model at an epoch of 10 blocks; the
// miner is written into x/jobs between blocks through the application's own store.
func TestReviewS4EmissionPaysThePresenceOfXJobs(t *testing.T) {
	f := newMainnetFixture(t)
	cdc := f.app.AppCodec()
	emRaw, err := json.Marshal(f.param("emission.params"))
	require.NoError(t, err)
	var ep emissiontypes.Params
	require.NoError(t, cdc.UnmarshalJSON(emRaw, &ep))
	ep.Model = emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE
	ep.EpochBlocks = 10
	ep.Presence = &emissiontypes.PresenceParams{
		GpuEnabled: true, GpuRatePerEpoch: 300_000, GpuStakeCap: 500_000_000,
		PeriodEpochs: 90, PeriodsPerYear: 4, OutflowCapBpsPerYear: 1000,
	}
	emJSON, err := cdc.MarshalJSON(&ep)
	require.NoError(t, err)
	var em map[string]any
	require.NoError(t, json.Unmarshal(emJSON, &em))
	f.table["params"].(map[string]any)["emission.params"] = em
	// R169: GPU presence is measured by the availability challenges of x/jobs, and the table refuses it paid
	// with none armed (x/jobs/types::CheckPresenceCadence). Challenges every 5 blocks, two per epoch.
	f.table["params"].(map[string]any)["jobs.params"].(map[string]any)["avail_epoch_blocks"] = "5"
	c := f.startChain(t)

	creator := sdk.AccAddress([]byte("miner_of_the_review_"))
	payout := sdk.AccAddress([]byte("payout_of_the_miner_"))
	id, err := jobstypes.DeriveMinerID(creator)
	require.NoError(t, err)
	ctx := c.headCtx()
	jp, err := f.app.JobsKeeper.Params.Get(ctx)
	require.NoError(t, err)
	stake := max(jp.MinStake, 1_000_000)
	require.NoError(t, f.app.JobsKeeper.Miner.Set(ctx, id, jobstypes.Miner{MinerId: id, Creator: creator.String(),
		Operator: creator.String(), PayoutAddress: payout.String(), Stake: stake}))
	require.NoError(t, f.app.JobsKeeper.StakeLow.Set(ctx, id, jobstypes.StakeLow{SinceHeight: 0, Low: stake}))
	require.NoError(t, f.app.JobsKeeper.MinerLastCommitHeight.Set(ctx, id, 1))
	require.NoError(t, f.app.JobsKeeper.MinerRegisteredHeight.Set(ctx, id, 1))
	if jp.AvailEpochBlocks > 0 {
		require.NoError(t, f.app.JobsKeeper.MinerLastPresentEpoch.Set(ctx, id, 10/jp.AvailEpochBlocks))
	}
	t.Logf("jobs: min_stake %d, avail_epoch_blocks %d, card required for presence %v", jp.MinStake, jp.AvailEpochBlocks, jp.CardProofOrZero().RequiredForPresence)

	var events []abci.Event
	for h := f.app.LastBlockHeight() + 1; h <= 10; h++ {
		rsp, err := f.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: h, Time: mainnetTestTime.Add(time.Duration(h) * time.Second),
			NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		events = append(events, rsp.Events...)
		c.commit(t)
	}
	for _, e := range events {
		if len(e.Type) >= 8 && e.Type[:8] == "emission" {
			t.Logf("event %s %v", e.Type, e.Attributes)
		}
	}
	paid := f.app.BankKeeper.GetBalance(c.headCtx(), payout, MainnetDenom).Amount
	t.Logf("paid at the payee after the first epoch: %s udndr", paid)
	require.True(t, paid.GT(sdkmath.ZeroInt()), "x/emission paid nothing for the GPU presence x/jobs reports")
	require.True(t, f.app.BankKeeper.GetBalance(c.headCtx(), creator, MainnetDenom).Amount.IsZero(), "paid at the payee, not at the creator")
}
