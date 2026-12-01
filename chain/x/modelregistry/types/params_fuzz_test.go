package types

import "testing"

func FuzzParamsValidate(f *testing.F) {
	for _, v := range []uint64{0, 1, DefaultMinAnnounceBlocks, MaxDelayBlocks, MaxDelayBlocks + 1, ^uint64(0)} {
		f.Add(v, v)
	}
	f.Fuzz(func(t *testing.T, announce, transition uint64) {
		if (Params{MinAnnounceBlocks: announce, MinTransitionBlocks: transition}).Validate() != nil {
			return
		}
		// `keeper/msg_server_model.go` adds each delay to a block height as an int64: an accepted value
		// must be non-zero and keep that sum far from overflow.
		for _, v := range []uint64{announce, transition} {
			if v == 0 || v > MaxDelayBlocks {
				t.Fatalf("accepted delay %d", v)
			}
		}
	})
}
