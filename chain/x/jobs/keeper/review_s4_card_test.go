package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Adversarial review of s4-mise (genesis lens), card attestations. Each test states the property the code
// claims and fails when the claim does not hold.

// card_proof.go::AttestCards says "a replayed or reordered message changes nothing". RevokeCards deletes the
// record, epoch included, so the attestation the revocation was meant to end comes back when it is delivered
// again or late (the app enables unordered transactions, app_config.go EnableUnorderedTransactions).
func TestReviewS4RevokedCardComesBackWithAnOlderEpoch(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 5, 1_000_100)})
	require.NoError(t, err)
	_, err = srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{holder}})
	require.NoError(t, err)
	require.False(t, f.keeper.CardAllowsForTest(f.ctx, holder, true))

	// The same statement, epoch 5, or an older one, epoch 3, delivered after the revocation.
	for _, e := range []uint64{5, 3} {
		res, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, e, 1_000_100)})
		require.NoError(t, err)
		require.Equal(t, uint64(0), res.Recorded, "epoch %d, not newer than the revoked epoch 5, must change nothing", e)
		require.False(t, f.keeper.CardAllowsForTest(f.ctx, holder, true), "the revoked card is valid again with epoch %d", e)
	}
}

// AttestCards keys the record by the address string as sent; the bech32 decoder also accepts the upper-case
// form. RevokeCards neither decodes nor canonicalises: a revocation sent in the other case answers revoked=0
// without an error, and the card stays valid.
func TestReviewS4RevocationInAnotherCaseLeavesTheCard(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	_, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(holder, 1, 1_000_100)})
	require.NoError(t, err)
	res, err := srv.RevokeCards(f.ctx, &types.MsgRevokeCards{Attestor: att, Addresses: []string{strings.ToUpper(holder)}})
	if err == nil {
		require.Equal(t, uint64(1), res.Revoked, "the upper-case form names the same account and must revoke it, or be refused")
	}
	require.False(t, f.keeper.CardAllowsForTest(f.ctx, holder, true), "the card survives its revocation")
}

// The attestation in upper case is accepted and stored under a key no reader reads.
func TestReviewS4UpperCaseAttestationIsStoredUnderAnUnreadKey(t *testing.T) {
	f, srv, att, holder := cardFixture(t)
	res, err := srv.AttestCards(f.ctx, &types.MsgAttestCards{Attestor: att, Attestations: attest(strings.ToUpper(holder), 1, 1_000_100)})
	if err != nil {
		return // refused: the property holds
	}
	require.Equal(t, uint64(1), res.Recorded)
	require.True(t, f.keeper.CardAllowsForTest(f.ctx, holder, true), "recorded=1, yet the account it names holds no card")
}
