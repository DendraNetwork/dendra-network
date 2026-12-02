package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// R169, at genesis: a table that pays GPU presence must arm the availability challenges that measure it, and
// with the prorata on, an emission epoch of whole challenge windows that forgives fewer challenges than it
// holds (presenceCadenceOfTable, x/jobs/types::CheckPresenceCadence).
func TestMainnetPresenceCadence(t *testing.T) {
	gpuTable := func(t *testing.T, f *mainnetFixture, epochBlocks uint64) {
		t.Helper()
		cdc := f.app.AppCodec()
		raw, err := json.Marshal(f.param("emission.params"))
		require.NoError(t, err)
		var ep emissiontypes.Params
		require.NoError(t, cdc.UnmarshalJSON(raw, &ep))
		ep.Model = emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE
		ep.EpochBlocks = epochBlocks
		ep.Presence = &emissiontypes.PresenceParams{
			GpuEnabled: true, GpuRatePerEpoch: 300_000, GpuStakeCap: 500_000_000,
			PeriodEpochs: 90, PeriodsPerYear: 4, OutflowCapBpsPerYear: 1000,
		}
		out, err := cdc.MarshalJSON(&ep)
		require.NoError(t, err)
		var em map[string]any
		require.NoError(t, json.Unmarshal(out, &em))
		f.table["params"].(map[string]any)["emission.params"] = em
	}
	jobs := func(f *mainnetFixture) map[string]any {
		return f.table["params"].(map[string]any)["jobs.params"].(map[string]any)
	}
	for _, tc := range []struct {
		name    string
		set     func(f *mainnetFixture)
		refusal string
	}{
		{"GPU presence with no challenge armed", func(f *mainnetFixture) { jobs(f)["avail_epoch_blocks"] = "0" }, "avail_epoch_blocks is 0"},
		{"GPU presence measured by challenges", func(f *mainnetFixture) { jobs(f)["avail_epoch_blocks"] = "10" }, ""},
		{"the prorata over whole windows", func(f *mainnetFixture) {
			jobs(f)["avail_epoch_blocks"], jobs(f)["avail_deadline_blocks"] = "10", "5"
			jobs(f)["presence_prorata"] = map[string]any{"enabled": true, "forgiven_checks": "1"}
		}, ""},
		{"the prorata forgiving every challenge", func(f *mainnetFixture) {
			jobs(f)["avail_epoch_blocks"], jobs(f)["avail_deadline_blocks"] = "10", "5"
			jobs(f)["presence_prorata"] = map[string]any{"enabled": true, "forgiven_checks": "24"}
		}, "forgiven_checks 24 is at or above the 24 challenges"},
		{"the prorata over a fraction of a window", func(f *mainnetFixture) {
			jobs(f)["avail_epoch_blocks"], jobs(f)["avail_deadline_blocks"] = "7", "5"
			jobs(f)["presence_prorata"] = map[string]any{"enabled": true, "forgiven_checks": "1"}
		}, "not a whole number of availability windows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			gpuTable(t, f, 240)
			tc.set(f)
			_, err := f.build(t)
			if tc.refusal == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.refusal)
		})
	}
}
