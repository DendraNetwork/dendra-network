package types_test

import (
	"math"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G125, follow-up of the welcome: the welcome's audit threshold H* (keeper/audit_sampling.go::welcomeAuditThreshold) is taken at
// the newcomer cap, H* = ceil((10000 - a) x cap / a) with a = baseAuditBps(cap). It must cover every smaller fee f:
// ceil(g(f)) <= H*, g(f) = (10000 - a(f)) x f / a(f). Params.Validate refuses, with the open phase on in optimistic
// mode and the adaptive part on, a cap that breaks either of two rules:
//   - the continuous one: with a(f) = s x (1 + f / A) (s = audit_sample_bps, A = audit_adaptive), g grows while
//     f < A x (sqrt(10000 / s) - 1), so the cap must be below that bound; in integers s x (cap + A)^2 < 10000 x A^2;
//   - the exact one: the chain's rate is a staircase, s + floor(s x f / A), and the take drops at each step, so a
//     cap below the bound can still leave the end of an earlier step uncovered (found by the consensus review of
//     this chantier: cap 999 000 at the mainnet rates leaves 998 999 uncovered). The end of every step is checked.

// welcomeAdaptive is welcomeOn with the mainnet table's adaptive reference, 6 DNDR, at its 20 % audit: the bound is
// 6 000 000 x (sqrt(5) - 1) = 7 416 407.86 udndr, so a cap of 7 416 407 is the largest accepted. min_stake is raised
// so that the cover of a job of the cap (params_stake.go::NashMinStake, 5 x fee + 1) never binds first.
func welcomeAdaptive() types.Params {
	p := welcomeOn()
	p.AuditAdaptive = 6_000_000
	p.MinStake = 100_000_000
	return p
}

func TestWelcomeCapReferenceIsAccepted(t *testing.T) {
	require.NoError(t, welcomeAdaptive().Validate(),
		"the mainnet table's set (cap 1 DNDR, adaptive 6 DNDR, 20 %) must pass, otherwise the cases below go red for the wrong reason")
}

// notTheContinuousRule fails when err is the continuous rule's refusal: a cap below the bound may still be refused,
// by the exact rule only.
func notTheContinuousRule(t *testing.T, err error, msg string, args ...any) {
	t.Helper()
	if err != nil {
		require.NotContainsf(t, err.Error(), "is not below audit_adaptive", msg, args...)
		require.ErrorContainsf(t, err, "leaves a smaller fee uncovered", msg, args...)
	}
}

// The continuous bound, to the udndr: 7 416 407 is not refused by it, 7 416 408 is, with the bound named in the
// error.
func TestWelcomeCapBelowTheAdaptiveBound(t *testing.T) {
	p := welcomeAdaptive()
	p.Stake.NewcomerMaxFeeUdndr = 7_416_407
	notTheContinuousRule(t, p.Validate(), "the largest cap below the bound")
	p.Stake.NewcomerMaxFeeUdndr = 7_416_408
	err := p.Validate()
	require.ErrorContains(t, err, "stake.newcomer_max_fee_udndr 7416408 is not below audit_adaptive 6000000 x (sqrt(10000 / audit_sample_bps 2000) - 1)")
	require.ErrorContains(t, err, "at most 7416407")

	// The bound is independent of the arithmetic it is computed with: a cap far past it (whose (cap + A)^2 does not
	// fit 64 bits) is refused too, and a zero cap is accepted.
	p.MinStake = math.MaxUint64
	p.Stake.NewcomerMaxFeeUdndr = math.MaxUint64 / 8
	require.ErrorContains(t, p.Validate(), "is not below audit_adaptive")
	p = welcomeAdaptive()
	p.Stake.NewcomerMaxFeeUdndr = 0
	require.NoError(t, p.Validate(), "a zero cap")
}

// Each rate moves the bound as the formula says: at 5 % the bound is A x (sqrt(20) - 1) = 3.47 x A, at 50 % it is
// A x (sqrt(2) - 1) = 0.414 x A. Each case checks the last accepted cap and the first refused one against an
// independent computation in big floats.
func TestWelcomeCapFollowsTheRate(t *testing.T) {
	for _, tc := range []struct {
		s, a uint64
	}{
		// At 25 % the bound is A x (sqrt(4) - 1) = A exactly, which a strict bound refuses.
		{500, 6_000_000}, {1000, 6_000_000}, {2000, 6_000_000}, {2500, 6_000_000}, {5000, 6_000_000}, {9999, 6_000_000},
		{2000, 1}, {2000, 3}, {500, 1_000_000_000_000},
	} {
		last := floatBound(tc.s, tc.a)
		p := welcomeAdaptive()
		p.MinStake = math.MaxUint64 - 1
		p.AuditSampleBps, p.AuditAdaptive = tc.s, tc.a
		p.Stake.NewcomerMaxFeeUdndr = last
		notTheContinuousRule(t, p.Validate(), "s=%d A=%d cap=%d (the last below the bound)", tc.s, tc.a, last)
		p.Stake.NewcomerMaxFeeUdndr = last + 1
		err := p.Validate()
		require.ErrorContainsf(t, err, "is not below audit_adaptive", "s=%d A=%d cap=%d (the first at or past the bound)", tc.s, tc.a, last+1)
		// The message names the largest cap the continuous rule lets through.
		require.ErrorContainsf(t, err, "at most "+new(big.Int).SetUint64(last).String()+",", "s=%d A=%d", tc.s, tc.a)
	}
}

// The consensus review's example, on the mainnet rates (s = 2000, A = 6 DNDR): a cap of 999 000 (rate 2333, H* =
// 3 283 041) leaves the fee 998 999 (rate 2332, take 3 284 874) uncovered; the table's cap of 1 DNDR covers every
// smaller fee.
func TestWelcomeCapCoversEverySmallerFee(t *testing.T) {
	p := welcomeAdaptive()
	p.Stake.NewcomerMaxFeeUdndr = 999_000
	require.ErrorContains(t, p.Validate(), "stake.newcomer_max_fee_udndr 999000 leaves a smaller fee uncovered: a job of 998999 udndr asks a take of 3284874, above the 3283041")
	p.Stake.NewcomerMaxFeeUdndr = 1_000_000
	require.NoError(t, p.Validate())
	// The first step counts: at the mainnet rates the cap 3000 (rate 2001) leaves 2999 (rate 2000) uncovered.
	p.Stake.NewcomerMaxFeeUdndr = 3_000
	require.ErrorContains(t, p.Validate(), "a job of 2999 udndr asks a take of 11996, above the 11993")
}

// Validate's verdict equals a direct computation, in plain 64-bit integers, for every cap of three windows: accepted
// exactly when the cap is below the continuous bound and no smaller fee asks a larger take than the cap.
func TestWelcomeCapMatchesTheDirectComputation(t *testing.T) {
	// The last window has A above s^2, as the mainnet rates do (6 000 000 against 2000^2): there the end of the first
	// step asks more than the start of the second (cap 2000 leaves 1999 uncovered).
	for _, tc := range []struct{ s, a, upTo uint64 }{{2000, 6000, 8000}, {500, 3000, 11000}, {2500, 4000, 4500}, {500, 1_000_000, 20_000}} {
		rate := func(f uint64) uint64 { return min(tc.s+tc.s*f/tc.a, 10000) }
		take := func(f uint64) uint64 { r := rate(f); return ((10000-r)*f + r - 1) / r }
		p := welcomeAdaptive()
		p.MinStake = math.MaxUint64 - 1
		p.AuditSampleBps, p.AuditAdaptive = tc.s, tc.a
		var worst uint64 // the largest take of the fees below the cap
		accepted, refused := 0, 0
		for capFee := uint64(0); capFee <= tc.upTo; capFee++ {
			continuous := tc.s*(capFee+tc.a)*(capFee+tc.a) < 10000*tc.a*tc.a
			want := continuous && worst <= take(capFee)
			p.Stake.NewcomerMaxFeeUdndr = capFee
			err := p.Validate()
			require.Equalf(t, want, err == nil, "s=%d A=%d cap=%d: %v", tc.s, tc.a, capFee, err)
			if want {
				accepted++
			} else {
				refused++
			}
			worst = max(worst, take(capFee))
		}
		require.Positivef(t, accepted, "s=%d A=%d: no cap accepted, the window proves nothing", tc.s, tc.a)
		require.Positivef(t, refused, "s=%d A=%d: no cap refused, the window proves nothing", tc.s, tc.a)
		t.Logf("s=%d A=%d caps 0..%d: %d accepted, %d refused", tc.s, tc.a, tc.upTo, accepted, refused)
	}
}

// floatBound is the largest integer cap strictly below A x (sqrt(10000 / s) - 1), computed in big floats of 256 bits,
// apart from the integer test Validate runs.
func floatBound(s, a uint64) uint64 {
	prec := uint(256)
	r := new(big.Float).SetPrec(prec).Quo(new(big.Float).SetPrec(prec).SetUint64(10000), new(big.Float).SetPrec(prec).SetUint64(s))
	r.Sqrt(r)
	r.Sub(r, big.NewFloat(1).SetPrec(prec))
	r.Mul(r, new(big.Float).SetPrec(prec).SetUint64(a))
	c, _ := r.Int(nil) // floor for a positive value
	// Strictly below: an exact integer bound is itself refused.
	if new(big.Float).SetPrec(prec).SetInt(c).Cmp(r) == 0 {
		c.Sub(c, big.NewInt(1))
	}
	return c.Uint64()
}

// Where the bound does not hold, nothing is refused: the adaptive part off (a constant rate makes g grow with f), the
// phase off (nobody is welcomed), and a 100 % audit (g is zero at every fee). The redundant mode, where there was no
// optimistic audit to bound, is refused itself (G160).
func TestWelcomeCapBoundOnlyWhereItHolds(t *testing.T) {
	refused := func() types.Params {
		p := welcomeAdaptive()
		p.Stake.NewcomerMaxFeeUdndr = 10_000_000 // past the bound of 7 416 407; its cover, 50 000 001, under min_stake
		return p
	}
	require.ErrorContains(t, refused().Validate(), "is not below audit_adaptive", "the reference refusal")

	p := refused()
	p.AuditAdaptive = 0
	require.NoError(t, p.Validate(), "the adaptive part off")

	p = refused()
	p.OpenPhase.Enabled = false
	require.NoError(t, p.Validate(), "the phase off")

	requireRedundantRefused(t, refused())

	p = refused()
	p.AuditSampleBps = 10000
	require.NoError(t, p.Validate(), "every job audited")
}
