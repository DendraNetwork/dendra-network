package types

import (
	"encoding/hex"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"testing"
)

func FuzzParamsStrings(f *testing.F) {
	f.Add("", "")
	f.Add("00", "invalid")
	f.Add("0000000000000000000000000000000000000000000000000000000000000000", "")
	f.Fuzz(func(t *testing.T, key, team string) {
		p := DefaultParams()
		p.VrfBeaconPubkey, p.TeamAddress = key, team
		if p.Validate() != nil {
			return
		}
		// x/jobs/keeper/msg_server_submit_vrf_beacon.go::SubmitVrfBeacon consumes
		// the public key; protocol_cut.go::payRetainedCut consumes the team address.
		if key != "" {
			b, err := hex.DecodeString(key)
			if err != nil || len(b) != 32 {
				t.Fatal("accepted invalid beacon key")
			}
		}
		if team != "" {
			_, b, err := bech32.DecodeAndConvert(team)
			if err != nil || (len(b) != 20 && len(b) != 32) {
				t.Fatal("accepted invalid team address")
			}
		}
	})
}
