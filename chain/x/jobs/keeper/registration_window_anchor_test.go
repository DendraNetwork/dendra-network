package keeper_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G125: the window of the registration cap is anchored on the first registration that follows the
// end of the previous one (registration_cap.go::admitRegistration), never on the clock: windows aligned on
// now / window_seconds would admit a second registration as soon as the clock crossed a multiple of the window,
// which the bench of the cap (welcome_cheat_g125_registration_test.go) could not tell apart.
func TestTSTheRegistrationWindowIsAnchoredOnItsFirstRegistration(t *testing.T) {
	f := initFixture(t)
	p, _ := g125RegistrationParams(t, f)
	const window = int64(3600)
	p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, CapPerWindow: 1, WindowSeconds: uint64(window)}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	srv := keeper.NewMsgServerImpl(f.keeper)

	base := welcomeGenesis + 9*welcomeDay
	t0 := base - base%window + window + window/2 // half a window past a multiple of the window
	register := func(offset int64, seed byte) error {
		at(f, welcomeHeight, t0+offset)
		_, err := lateMinerErr(t, f, srv, seed, 0)
		return err
	}
	start := func() int64 {
		w, err := f.keeper.RegistrationWindow.Get(f.ctx)
		require.NoError(t, err)
		return w.StartTime
	}

	require.NoError(t, register(0, 10))
	require.Equal(t, t0, start(), "the window starts at its first registration")
	require.ErrorContains(t, register(window/2, 11), "registration cap reached",
		"past the multiple of the window, still the window of the first registration")
	err := register(window-1, 12)
	require.ErrorContains(t, err, "registration cap reached")
	require.ErrorContains(t, err, "the next window opens at "+strconv.FormatInt(t0+window, 10))
	require.NoError(t, register(window, 13), "a full window after the first registration")
	require.Equal(t, t0+window, start())

	// After a gap, the next window starts at the registration that ends the gap, off any multiple.
	gap := 5*window + 7
	require.NoError(t, register(gap, 14))
	require.Equal(t, t0+gap, start(), "the first registration after the gap anchors the window")
	require.ErrorContains(t, register(gap+window-1, 15), "registration cap reached")
	require.NoError(t, register(gap+window, 16))
}
