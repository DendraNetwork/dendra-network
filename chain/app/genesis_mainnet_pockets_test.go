package app

import (
	"encoding/json"
	"math/rand"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	"github.com/stretchr/testify/require"
)

// The pockets of the genesis under the chain's rules (roadmap G55): the startup, team and treasury pockets are
// periodic vesting accounts that x/bank holds to their schedule, the community pocket is the community pool of
// x/distribution, and the treasury bonds the table's amount to the project validator by its gentx (roadmap G61).

func udndr(a int64) sdk.Coins { return sdk.NewCoins(sdk.NewCoin(MainnetDenom, sdkmath.NewInt(a))) }

// genesisAccounts reads the accounts of a built genesis by address, as InitChain unpacks them.
func (f *mainnetFixture) genesisAccounts(t *testing.T, gen *genutiltypes.AppGenesis) map[string]sdk.AccountI {
	t.Helper()
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	var auth authtypes.GenesisState
	require.NoError(t, f.app.AppCodec().UnmarshalJSON(state[authtypes.ModuleName], &auth))
	accounts, err := authtypes.UnpackAccounts(auth.Accounts)
	require.NoError(t, err)
	out := map[string]sdk.AccountI{}
	for _, a := range accounts {
		out[a.GetAddress().String()] = a
	}
	return out
}

// startChain builds the genesis, collects the launch's gentxs (the treasury's delegation only when the table bonds
// the treasury), verifies the file and starts a chain on it, its first block committed at the genesis time.
func (f *mainnetFixture) startChain(t *testing.T) *guardChain {
	t.Helper()
	gen, err := f.build(t)
	require.NoError(t, err)
	consKey := ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus"))
	txs, power := f.genTxs(t, consKey), int64(mainnetTestBond+mainnetTestTreasuryBond)
	if f.pocket(PocketTreasury)["genesis_bond_udndr"] == "0" {
		txs, power = txs[:1], mainnetTestBond
	}
	gen = f.withGenTxs(t, gen, txs...)
	require.NoError(t, f.verify(t, gen, true))
	cmtPub, err := cryptocodec.ToCmtPubKeyInterface(consKey.PubKey())
	require.NoError(t, err)
	valSet := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(cmtPub, power/1_000_000)})
	return startGenesisChain(t, f.app, mainnetTestChainID, gen, valSet)
}

// startGenesisChain runs InitChain on app from the genesis file gen, with its own consensus params as CometBFT sends
// them, and commits its first block at the genesis time. The staking unbonding time is judged against the evidence
// window of those params (unbonding_floor.go), not against the SDK's simulation defaults that startGuardChain sends.
func startGenesisChain(t *testing.T, app *App, chainID string, gen *genutiltypes.AppGenesis, valSet *cmttypes.ValidatorSet) *guardChain {
	t.Helper()
	require.NotNil(t, gen.Consensus)
	require.NotNil(t, gen.Consensus.Params)
	cp := gen.Consensus.Params.ToProto()
	_, err := app.InitChain(&abci.RequestInitChain{
		ChainId: chainID, Time: gen.GenesisTime, InitialHeight: 1, ConsensusParams: &cp, AppStateBytes: gen.AppState,
	})
	require.NoError(t, err)
	c := &guardChain{app: app, valSet: valSet}
	_, err = c.block(1, gen.GenesisTime)
	require.NoError(t, err, "the first block of the genesis")
	c.commit(t)
	return c
}

// Each vesting pocket holds its whole pocket and locks the pocket less its free part, in periods of period_seconds
// from the genesis time whose amounts sum to the locked part: equal integer amounts of udndr, the remainder of the
// division on the last period. The other pockets do not vest.
func TestMainnetVestingPocketsSumTheirPeriodsToTheLockedPart(t *testing.T) {
	f := newMainnetFixture(t)
	gen, err := f.build(t)
	require.NoError(t, err)
	accounts := f.genesisAccounts(t, gen)
	start := mainnetTestTime.Unix()
	for role, lock := range mainnetTestVesting {
		addr := f.pocket(role)["address"].(string)
		acc, ok := accounts[addr].(*vestingtypes.PeriodicVestingAccount)
		require.True(t, ok, "pocket %s is a %T, not a periodic vesting account", role, accounts[addr])
		locked := mainnetTestPockets[role] - lock.free
		each, rem := locked/lock.periods, locked%lock.periods
		require.NotZero(t, rem, "the test amounts leave a remainder, so its place is seen")

		require.Equal(t, udndr(locked), acc.OriginalVesting, "pocket %s locks its pocket less its free part", role)
		require.Equal(t, start, acc.StartTime, "pocket %s vests from the genesis time", role)
		require.Equal(t, start+lock.periods*mainnetTestPeriod, acc.EndTime)
		require.Len(t, acc.VestingPeriods, int(lock.periods))
		sum := int64(0)
		for i, p := range acc.VestingPeriods {
			require.Equal(t, int64(mainnetTestPeriod), p.Length, "pocket %s period %d", role, i)
			want := each
			if i == len(acc.VestingPeriods)-1 {
				want = each + rem
			}
			require.Equal(t, udndr(want), p.Amount, "pocket %s period %d", role, i)
			sum += p.Amount.AmountOf(MainnetDenom).Int64()
		}
		require.Equal(t, locked, sum, "pocket %s: its periods sum to its locked part", role)
		require.True(t, acc.DelegatedVesting.IsZero() && acc.DelegatedFree.IsZero())
		require.NoError(t, acc.Validate())
	}
	val := accounts[f.pocket(PocketValidator)["address"].(string)]
	_, isBase := val.(*authtypes.BaseAccount)
	require.True(t, isBase, "the validator pocket is a %T, and it does not vest", val)

	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	var bank banktypes.GenesisState
	require.NoError(t, f.app.AppCodec().UnmarshalJSON(state[banktypes.ModuleName], &bank))
	held := map[string]sdk.Coins{}
	for _, b := range bank.Balances {
		held[b.Address] = b.Coins
	}
	for role := range mainnetTestVesting {
		require.Equal(t, udndr(mainnetTestPockets[role]), held[f.pocket(role)["address"].(string)],
			"pocket %s holds the whole pocket, its free part and its locked part", role)
	}
}

// After InitChain, x/bank lets a vesting pocket spend its free part, then each tranche from the second it vests and
// not one second before, the last tranche with the remainder. A message that would make an account vest is refused.
func TestMainnetVestingPocketSpendsOnlyWhatHasVested(t *testing.T) {
	f := newMainnetFixture(t)
	c := f.startChain(t)
	startup := sdk.AccAddress(f.startupKey.PubKey().Address())
	to := sdk.AccAddress([]byte("vesting_spend_target"))
	acc := f.app.AuthKeeper.GetAccount(c.headCtx(), startup)
	require.NotNil(t, acc)
	number, seq := acc.GetAccountNumber(), acc.GetSequence()

	send := func(amount int64) []byte {
		tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(int64(seq))), f.app.TxConfig(),
			[]sdk.Msg{banktypes.NewMsgSend(startup, to, udndr(amount))}, sdk.NewCoins(), 1_000_000, mainnetTestChainID,
			[]uint64{number}, []uint64{seq}, f.startupKey)
		require.NoError(t, err)
		bz, err := f.app.TxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		seq++ // the ante handler takes the sequence even when the send itself fails
		return bz
	}
	block := func(at time.Time, txs ...[]byte) []*abci.ExecTxResult {
		rsp, err := f.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: f.app.LastBlockHeight() + 1, Time: at, Txs: txs,
			NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		c.commit(t)
		require.Len(t, rsp.TxResults, len(txs))
		return rsp.TxResults
	}
	refused := func(r *abci.ExecTxResult, what string) {
		require.Equal(t, sdkerrors.ErrInsufficientFunds.ABCICode(), r.Code, "%s: %s", what, r.Log)
		require.Contains(t, r.Log, "spendable balance", what)
	}
	accepted := func(r *abci.ExecTxResult, what string) { require.Zero(t, r.Code, "%s: %s", what, r.Log) }

	lock := mainnetTestVesting[PocketStartup]
	locked := mainnetTestPockets[PocketStartup] - lock.free
	n := lock.periods
	each, rem := locked/n, locked%n
	period := time.Duration(mainnetTestPeriod) * time.Second
	at := func(d time.Duration) time.Time { return mainnetTestTime.Add(d) }

	// A message of x/auth/vesting is not a message of this chain: the decoder refuses it, so no sequence is taken.
	b := f.app.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(vestingtypes.NewMsgCreateVestingAccount(startup, to, udndr(1), at(period).Unix(), false)))
	b.SetGasLimit(1_000_000)
	vestTx, err := f.app.TxConfig().TxEncoder()(b.GetTx())
	require.NoError(t, err)

	r := block(at(time.Second), vestTx, send(lock.free+1), send(lock.free))
	require.Equal(t, sdkerrors.ErrTxDecode.ABCICode(), r[0].Code, "MsgCreateVestingAccount: %s", r[0].Log)
	refused(r[1], "one udndr above the free part")
	accepted(r[2], "the free part")

	refused(block(at(period-time.Second), send(1))[0], "one second before the first tranche")
	r = block(at(period), send(each+1), send(each))
	refused(r[0], "the first tranche and one udndr")
	accepted(r[1], "the first tranche, at the second it vests")

	refused(block(at(2*period-time.Second), send(1))[0], "one second before the next month's tranche")
	accepted(block(at(2*period), send(each))[0], "the next month's tranche, at the second it vests")

	// Two tranches spent: one second before the end, the vested part less them is all that can go.
	refused(block(at(time.Duration(n)*period-time.Second), send((n-3)*each+1))[0], "one second before the last tranche")
	accepted(block(at(time.Duration(n)*period), send((n-2)*each+rem))[0], "everything left, the last tranche with the remainder")

	ctx := c.headCtx()
	require.True(t, f.app.BankKeeper.GetAllBalances(ctx, startup).IsZero(), "the startup pocket is spent to the last udndr")
	require.Equal(t, udndr(mainnetTestPockets[PocketStartup]), f.app.BankKeeper.GetAllBalances(ctx, to))
}

// The community pocket is the community pool of x/distribution, which only governance spends: the builder writes the
// pool and the balance of the distribution module account, net of the conversion when the community funds it. The
// chain starts, so InitGenesis of x/distribution, which requires that balance to equal the pool and the outstanding
// rewards, accepted it.
func TestMainnetCommunityPocketIsTheCommunityPool(t *testing.T) {
	for name, funder := range map[string]string{"the community funds the conversion": PocketCommunity, "the treasury funds it": PocketTreasury} {
		t.Run(name, func(t *testing.T) {
			f := newMainnetFixture(t)
			f.table["conversion"].(map[string]any)["funded_by"] = funder
			c := f.startChain(t)
			ctx := c.headCtx()
			want := mainnetTestPockets[PocketCommunity]
			if funder == PocketCommunity {
				want -= 2_650_000_000
			}
			pool, err := f.app.DistrKeeper.FeePool.Get(ctx)
			require.NoError(t, err)
			require.Equal(t, sdk.NewDecCoinsFromCoins(udndr(want)...), pool.CommunityPool)
			addr := authtypes.NewModuleAddress(distrtypes.ModuleName)
			require.Equal(t, udndr(want), f.app.BankKeeper.GetAllBalances(ctx, addr))
			acc, ok := f.app.AuthKeeper.GetAccount(ctx, addr).(sdk.ModuleAccountI)
			require.True(t, ok, "the community pool is held by a module account")
			require.Equal(t, distrtypes.ModuleName, acc.GetName())
			require.Empty(t, acc.GetPermissions(), "x/distribution neither mints nor burns")
		})
	}
}

// The treasury bonds genesis_bond_udndr to the project validator by its gentx, delivered at InitChain after the
// validator's. The bond comes out of the locked part first and stays locked in the delegation (delegated_vesting):
// what the treasury can spend at genesis is its free part, and nothing of the bond.
func TestMainnetTreasuryBondsAtGenesisAndKeepsItsLock(t *testing.T) {
	f := newMainnetFixture(t)
	c := f.startChain(t)
	ctx := c.headCtx().WithBlockTime(mainnetTestTime.Add(time.Second))
	treasury := sdk.AccAddress(f.treasuryKey.PubKey().Address())
	val, err := sdk.ValAddressFromBech32(f.valoper())
	require.NoError(t, err)

	validator, err := f.app.StakingKeeper.GetValidator(ctx, val)
	require.NoError(t, err)
	require.Equal(t, sdkmath.NewInt(mainnetTestBond+mainnetTestTreasuryBond), validator.Tokens,
		"the project validator holds its own bond and the treasury's")
	d, err := f.app.StakingKeeper.GetDelegation(ctx, treasury, val)
	require.NoError(t, err)
	require.Equal(t, sdkmath.NewInt(mainnetTestTreasuryBond), validator.TokensFromShares(d.Shares).TruncateInt(),
		"the treasury's delegation is the table's genesis_bond_udndr")

	acc, ok := f.app.AuthKeeper.GetAccount(ctx, treasury).(*vestingtypes.PeriodicVestingAccount)
	require.True(t, ok, "the treasury is still a periodic vesting account")
	require.Equal(t, udndr(mainnetTestTreasuryBond), acc.DelegatedVesting, "the bond is taken from the locked part")
	require.True(t, acc.DelegatedFree.IsZero())
	lock := mainnetTestVesting[PocketTreasury]
	require.Equal(t, udndr(mainnetTestPockets[PocketTreasury]-mainnetTestTreasuryBond), f.app.BankKeeper.GetAllBalances(ctx, treasury))
	require.Equal(t, udndr(lock.free), f.app.BankKeeper.SpendableCoins(ctx, treasury), "the treasury spends its free part only")
}

// A table that bonds nothing of the treasury at genesis, written "0", takes no delegation gentx: the launch's
// gentxs are the validator's alone, and a delegation added to them is refused.
func TestMainnetTreasuryBondOfZeroTakesNoDelegation(t *testing.T) {
	f := newMainnetFixture(t)
	f.pocket(PocketTreasury)["genesis_bond_udndr"] = "0"
	c := f.startChain(t)
	treasury := sdk.AccAddress(f.treasuryKey.PubKey().Address())
	require.Equal(t, udndr(mainnetTestPockets[PocketTreasury]), f.app.BankKeeper.GetAllBalances(c.headCtx(), treasury))

	gen, err := f.build(t)
	require.NoError(t, err)
	consKey := ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus"))
	require.ErrorContains(t, f.verify(t, f.withGenTxs(t, gen, f.genTxs(t, consKey)...), true),
		"genutil.gen_txs holds 2 gentx(s), and the table makes one")
}
