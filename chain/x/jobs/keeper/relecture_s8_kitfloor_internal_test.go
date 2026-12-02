package keeper

import (
	"strings"
	"testing"

	errorsmod "cosmossdk.io/errors"
)

// R5. The Go miner settles a presence challenge refused for its kit by reading the substring
// "below min_kit_version" in the refusal (`cmd/dendra-miner/presence.go`, state kit_below_floor). S8
// rewrote that refusal (`kit_floor.go::kitFloorAllows`, wrapped in `ProveAvailability`): the miner no
// longer recognises it and sends the refused proof again at every turn.
func TestRelectureS8KitFloorRefusalKeepsTheMinerMarker(t *testing.T) {
	p := redundantTestParams()
	p.MinKitVersion = 5
	err := kitFloorAllows(p, 100, 1)
	if err == nil {
		t.Fatal("control: a kit below the floor is refused")
	}
	msg := errorsmod.Wrap(err, "this proof writes no presence, update the kit").Error()
	if !strings.Contains(msg, "below min_kit_version") {
		t.Fatalf("the refusal %q no longer carries the substring cmd/dendra-miner/presence.go reads", msg)
	}
}
