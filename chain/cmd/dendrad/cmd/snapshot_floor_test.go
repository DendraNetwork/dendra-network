package cmd

import (
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
)

type snapshotReceiver struct {
	servertypes.Application
	restored uint64
}

func (s *snapshotReceiver) OfferSnapshot(r *abci.RequestOfferSnapshot) (*abci.ResponseOfferSnapshot, error) {
	s.restored = r.Snapshot.Height
	return &abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_ACCEPT}, nil
}
func TestOfferedSnapshotFloor(t *testing.T) {
	receiver := new(snapshotReceiver)
	application := withSnapshotFloor(receiver, 200)
	for _, h := range []uint64{199, 200, 201} {
		response, err := application.OfferSnapshot(&abci.RequestOfferSnapshot{Snapshot: &abci.Snapshot{Height: h}})
		if err != nil || (response.Result == abci.ResponseOfferSnapshot_ACCEPT) != (h >= 200) || h < 200 && receiver.restored != 0 {
			t.Fatalf("offered %d, restored %d: %v", h, receiver.restored, err)
		}
	}
}
