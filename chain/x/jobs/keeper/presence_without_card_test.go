package keeper_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
)

// The card flags of the mainnet genesis table. R237: card_proof.required_for_presence is false until the card proof
// exists (attesteur-cartes-s2, after the launch, R236). Until then the attestor signs no card, and a presence that
// required one would count nobody present (presence_source.go::GPUPresence, needCard).
var presenceCardFlags = [3]string{
	"jobs.params.card_proof.required_for_draw",
	"jobs.params.card_proof.required_for_presence",
	"jobs.params.card_proof.required_for_jury",
}

// presenceWithoutCard arms the registration cap and the card on the welcome bench's params, with an attestor of the
// bench's set, then the three card flags given, and returns the presence a miner staked at min_stake earns over a
// window: without a card, then once its creator holds a valid card.
func presenceWithoutCard(t *testing.T, draw, presence, jury bool) (without, withCard uint64) {
	t.Helper()
	f := initFixture(t)
	p, att := g125RegistrationParams(t, f)
	require.NotEmpty(t, p.CardProof.Attestor, "premise: the attestor is set, as step 4 sets it")
	p.CardProof.RequiredForDraw, p.CardProof.RequiredForPresence, p.CardProof.RequiredForJury = draw, presence, jury
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	at(f, 1, welcomeGenesis+9*welcomeDay)
	m := welcomeMiner(t, f, 1, r189MinStake)
	without = g125PresenceIn(t, f, m.MinerId, 1, 100, r189MinStake)
	srv := keeper.NewMsgServerImpl(f.keeper)
	g125Card(t, f, srv, att, 1, 1)
	withCard = g125PresenceIn(t, f, m.MinerId, 100, 200, r189MinStake)
	return without, withCard
}

// requirePresenceWithoutCard is the claim of R237 on the three flags given, with a control on the same fixture:
// the flags as given count a miner without a card present, for the same stake as one with a card; the same flags
// with required_for_presence forced on count it for nothing until its card is attested, so the bench sees the card
// gate and is not green on a presence that ignores it.
func requirePresenceWithoutCard(t *testing.T, draw, presence, jury bool, origin string) {
	t.Helper()
	without, withCard := presenceWithoutCard(t, draw, presence, jury)
	require.Equalf(t, r189MinStake, withCard, "premise: a miner with a valid card counts for its stake (%s)", origin)
	require.Equalf(t, withCard, without,
		"%s: a miner without an attested card is not counted present (required_for_presence %v); R237 leaves the card off for presence until the card proof exists", origin, presence)
	ctlWithout, ctlWithCard := presenceWithoutCard(t, draw, true, jury)
	require.Zero(t, ctlWithout, "control: with required_for_presence on, a miner without a card counts for nothing")
	require.Equal(t, r189MinStake, ctlWithCard, "control: with required_for_presence on, its card counts it again")
}

// The welcome bench's card constants, pinned to the mainnet table by
// stake_open_phase_welcome_table_test.go::TestWelcomeConstantsAreTheMainnetTable: with the attestor set and no card
// required for presence, a miner without an attested card counts present. Runs in every battery.
func TestR189PresenceCountsAMinerWithoutCard(t *testing.T) {
	requirePresenceWithoutCard(t, r189CardRequiredForDraw, r189CardRequiredForPresence, r189CardRequiredForJury, "the r189 constants")
}

// The rule of chain/docs/PARAMETERS.md still holds with the presence flag off: each of the three flags, alone
// on, with no attestor is refused (params_stake.go::Params.Validate), and accepted with the attestor set; the three
// off are accepted either way, so the decided table does not depend on the attestor to validate.
func TestCardRequiredWithoutAttestorIsRefused(t *testing.T) {
	f := initFixture(t)
	p, att := g125RegistrationParams(t, f)
	set := func(draw, presence, jury bool, attestor string) error {
		p.CardProof.RequiredForDraw, p.CardProof.RequiredForPresence, p.CardProof.RequiredForJury = draw, presence, jury
		p.CardProof.Attestor = attestor
		return p.Validate()
	}
	for i, name := range presenceCardFlags {
		flags := [3]bool{}
		flags[i] = true
		require.ErrorContainsf(t, set(flags[0], flags[1], flags[2], ""), "card_proof requires a card with no attestor", "%s on, no attestor", name)
		require.NoErrorf(t, set(flags[0], flags[1], flags[2], att), "%s on, the attestor set", name)
	}
	require.NoError(t, set(false, false, false, ""), "no card required, no attestor")
	require.NoError(t, set(false, false, false, att), "no card required, the attestor set")
}

// The same claim on the card flags the shipped table holds, read from the table itself: each of the three must be
// a decided JSON boolean, nothing defaults. It runs only when DENDRA_MAINNET_TABLE names the table, which is not
// in the public tree; dendra/onchain-staging/dendra_genesis_table_decided_test.sh drives it and is red when it
// fails or skips.
func TestMainnetTablePresenceCountsAMinerWithoutCard(t *testing.T) {
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		t.Skip("DENDRA_MAINNET_TABLE is not set")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab))
	var flags [3]bool
	for i, p := range presenceCardFlags {
		e, ok := tab.Entries[p]
		require.Truef(t, ok, "%s: no entry in the table", p)
		v, ok := e["value"]
		require.Truef(t, ok, "%s: the table holds no value for it", p)
		var b *bool
		require.NoErrorf(t, json.Unmarshal(v, &b), "%s: %s is not a JSON boolean", p, v)
		require.NotNilf(t, b, "%s: null is not a decided boolean", p)
		flags[i] = *b
	}
	requirePresenceWithoutCard(t, flags[0], flags[1], flags[2], "the mainnet table")
}
