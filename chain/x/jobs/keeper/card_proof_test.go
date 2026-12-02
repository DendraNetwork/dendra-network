package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of the card attestations (card_proof.go) and of the registration cap
// (registration_cap.go), G57 with R164 and R165.

func cardFixture(t *testing.T) (*fixture, types.MsgServer, string, string) {
	t.Helper()
	f := initFixture(t)
	at(f, 5, 1_000_000)
	att, err := f.addressCodec.BytesToString([]byte("attestor-of-registry"))
	require.NoError(t, err)
	holder, err := f.addressCodec.BytesToString([]byte("holder-of-one-card__"))
	require.NoError(t, err)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.CardProof = &types.CardProofParams{Attestor: att, MaxValiditySeconds: 30 * 24 * 3600, RequiredForDraw: true, RequiredForPresence: true, RequiredForJury: true}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return f, keeper.NewMsgServerImpl(f.keeper), att, holder
}

func attest(addr string, epoch uint64, expires int64) []types.CardAttestation {
	return []types.CardAttestation{{Address: addr, Class: types.CardClass_CARD_CLASS_STOCK, ExpiresAt: expires, AttestationEpoch: epoch}}
}

func TestCardOnlyTheAttestorAttestsAndRevokes(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: holder, Attestations: attest(holder, 1, 1_000_100)})
	require.Error(t, err)
	_, err = srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 1, 1_000_100)})
	require.NoError(t, err)
	_, err = srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: holder, Addresses: []string{holder}})
	require.Error(t, err)
	require.True(t, f.keeper.CardAllowsForTest(f.ctx, holder, true))
}

func TestCardLowerOrEqualEpochChangesNothing(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 5, 1_000_100)})
	require.NoError(t, err)
	for _, e := range []uint64{5, 4} {
		res, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, e, 1_900_000)})
		require.NoError(t, err)
		require.Equal(t, uint64(0), res.Recorded)
	}
	c, err := f.keeper.AddressCard.Get(f.ctx, holder)
	require.NoError(t, err)
	require.Equal(t, int64(1_000_100), c.ExpiresAt)
	res, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 6, 1_000_200)})
	require.NoError(t, err)
	require.Equal(t, uint64(1), res.Recorded)
}

func TestCardExpiryAtTheSecond(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 1, 1_000_100)})
	require.NoError(t, err)
	at(f, 6, 1_000_099)
	require.True(t, f.keeper.CardAllowsForTest(f.ctx, holder, true))
	at(f, 7, 1_000_100)
	require.False(t, f.keeper.CardAllowsForTest(f.ctx, holder, true))
	require.True(t, f.keeper.CardAllowsForTest(f.ctx, holder, false), "a reader that does not require a card")
	require.NoError(t, f.keeper.PurgeExpiredCardsForTest(f.ctx, 1_000_100))
	_, err = f.keeper.AddressCard.Get(f.ctx, holder)
	require.Error(t, err)
}

func TestCardBoundedValidity(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	for _, exp := range []int64{1_000_000, 999_999, 1_000_000 + 30*24*3600 + 1} {
		_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 1, exp)})
		require.Error(t, err, exp)
	}
	bad := attest(holder, 1, 1_000_100)
	bad[0].Class = types.CardClass_CARD_CLASS_UNSPECIFIED
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: bad})
	require.Error(t, err)
}

// A revoked card reads as no card for the three readers: the work draw, presence and the juries.
func TestCardRevocationReachesTheReaders(t *testing.T) {
	f, srv, att, _ := cardFixture(t)
	m, _ := stakeMiner(t, f, 1, 1000)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(m.Creator, 1, 1_000_100)})
	require.NoError(t, err)
	jury := f.keeper.AppendJurorForTest(f.ctx, nil, m.MinerId, m)
	require.Len(t, jury, 1)
	// The work draw and presence see it before the revocation.
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", Fee: 1}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 0))
	drawn, err := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "j", 3)
	require.NoError(t, err)
	require.Equal(t, []string{m.MinerId}, drawn)
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 1, Low: m.Stake}))
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 3))
	require.Len(t, presenceOf(t, f, 1, 5), 1)
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 1, Low: m.Stake}))
	res, err := srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{m.Creator}})
	require.NoError(t, err)
	require.Equal(t, uint64(1), res.Revoked)
	require.False(t, f.keeper.CardAllowsForTest(f.ctx, m.Creator, true))
	require.Empty(t, f.keeper.AppendJurorForTest(f.ctx, nil, m.MinerId, m), "jury")
	p, _ := f.keeper.Params.Get(f.ctx)
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, 1), "the draw's guard skips it")
	drawn, err = f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "j", 3)
	require.NoError(t, err)
	require.Empty(t, drawn, "work draw")
	require.Empty(t, presenceOf(t, f, 1, 5), "presence")
}

// The registration cap: refused past the cap in the same second, open again in the next window,
// and an attested address is not counted. It counts the registrations without a stake the open phase
// lets in: one staked at min_stake is not counted (R209), so the phase is on and the registrations
// carry no stake.
func TestRegistrationCap(t *testing.T) {
	f, srv, att, _ := cardFixture(t)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.CardProof.RequiredForDraw, p.CardProof.RequiredForPresence, p.CardProof.RequiredForJury = false, false, false
	p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, WindowSeconds: 3600, CapPerWindow: 2}
	end := int64(1_000_000 + 10*3600)
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, RampStartTime: end, RampEndTime: end, EndTime: end}
	p.Stake.ZeroStakeDrawWeightUdndr = p.MinStake // with the phase on, the entry weight may not exceed min_stake
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	createWith := func(seed byte, stake uint64) error {
		raw := make([]byte, 20)
		for i := range raw {
			raw[i] = seed + byte(i)
		}
		addr, err := f.addressCodec.BytesToString(raw)
		require.NoError(t, err)
		id, err := types.DeriveMinerID(raw)
		require.NoError(t, err)
		f.bank.setBalance(sdk.AccAddress(raw), richCoins())
		_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: addr, MinerId: id, Stake: stake})
		return err
	}
	create := func(seed byte) error { return createWith(seed, 0) }
	require.NoError(t, create(1))
	require.NoError(t, create(30))
	require.ErrorContains(t, create(60), "registration cap reached", "third in the window")
	require.NoError(t, createWith(150, p.MinStake), "staked at min_stake: not counted")
	// An attested address is not counted.
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = 90 + byte(i)
	}
	addr, _ := f.addressCodec.BytesToString(raw)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(addr, 1, 1_000_100)})
	require.NoError(t, err)
	require.NoError(t, create(90))
	// The next window.
	at(f, 6, 1_000_000+3599)
	require.ErrorContains(t, create(120), "registration cap reached")
	at(f, 7, 1_000_000+3600)
	require.NoError(t, create(120))
	w, err := f.keeper.RegistrationWindow.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, types.RegistrationWindow{StartTime: 1_000_000 + 3600, Count: 1}, w)
}

// The epoch-16 state travels through an export and an import: the queue (re-dated at the anchor),
// the cards, the window and the registration times.
func TestStakeGenesisRoundTrip(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	m, _ := stakeMiner(t, f, 1, 1000)
	require.NoError(t, f.keeper.MinerRegisteredTime.Set(f.ctx, m.MinerId, 999))
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 300})
	require.NoError(t, err)
	_, err = srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 3, 1_000_100)})
	require.NoError(t, err)
	require.NoError(t, f.keeper.RegistrationWindow.Set(f.ctx, types.RegistrationWindow{StartTime: 900, Count: 4}))
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	require.Len(t, gs.UnbondingQueue, 1)

	g := initFixture(t)
	at(g, 0, 1_000_000)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	es, err := g.keeper.MinerUnbondingForTest(g.ctx, m.MinerId)
	require.NoError(t, err)
	require.Len(t, es, 1)
	require.Equal(t, uint64(300), es[0].Amount)
	require.Equal(t, int64(keeper.FrozenPoolAnchorForTest(0)), es[0].CreationHeight)
	c, err := g.keeper.AddressCard.Get(g.ctx, holder)
	require.NoError(t, err)
	require.Equal(t, uint64(3), c.AttestationEpoch)
	w, err := g.keeper.RegistrationWindow.Get(g.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(4), w.Count)
	rt, err := g.keeper.MinerRegisteredTime.Get(g.ctx, m.MinerId)
	require.NoError(t, err)
	require.Equal(t, int64(999), rt)
	// The sequence restarts above the imported one: a new entry does not overwrite it.
	srv2 := keeper.NewMsgServerImpl(g.keeper)
	_, err = srv2.UnbondStake(g.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
	require.NoError(t, err)
	es, _ = g.keeper.MinerUnbondingForTest(g.ctx, m.MinerId)
	require.Len(t, es, 2)
}

// A genesis queue entry the keeper could not pay out is refused.
func TestStakeGenesisValidateQueue(t *testing.T) {
	m := registeredMiner(t, 1, 1000)
	base := func() types.GenesisState {
		gs := *types.DefaultGenesis()
		gs.MinerMap = []types.Miner{m}
		gs.UnbondingQueue = []types.UnbondingEntry{{Seq: 0, MinerId: m.MinerId, Amount: 5, CompletionTime: 10, Recipient: m.Creator}}
		return gs
	}
	gs := base()
	keeper.RequireValidButForTheMode(t, gs)
	for name, mut := range map[string]func(*types.GenesisState){
		"amount 0":       func(g *types.GenesisState) { g.UnbondingQueue[0].Amount = 0 },
		"no completion":  func(g *types.GenesisState) { g.UnbondingQueue[0].CompletionTime = 0 },
		"foreign id":     func(g *types.GenesisState) { g.UnbondingQueue[0].MinerId = "m-chosen" },
		"duplicated seq": func(g *types.GenesisState) { g.UnbondingQueue = append(g.UnbondingQueue, g.UnbondingQueue[0]) },
	} {
		g := base()
		mut(&g)
		require.Error(t, keeper.ValidateButForTheMode(g), name)
	}
}
