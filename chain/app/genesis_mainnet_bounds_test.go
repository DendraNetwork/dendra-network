package app

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The sanity bounds of a vesting pocket (genesis_mainnet.go::parseVesting): at most 120 periods, each of at
// least one day. At the bound the table is accepted; one past it is refused with its message.
func TestMainnetVestingBounds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		periods, seconds int
		refusal          string
	}{
		{"120 periods of one day", 120, 86_400, ""},
		{"121 periods", 121, 86_400, "periods: 121 is more than 120"},
		{"periods of one day less a second", 12, 86_399, "period_seconds: 86399 is less than 86400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			f.vesting(PocketTeam)["periods"] = tc.periods
			f.vesting(PocketTeam)["period_seconds"] = tc.seconds
			_, err := f.build(t)
			if tc.refusal == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.refusal)
		})
	}
}
