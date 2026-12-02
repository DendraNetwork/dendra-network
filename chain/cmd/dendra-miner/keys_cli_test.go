package main

import (
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

// R3 of the G73 step 2 review: the add-second command a refusal hints at is the shipped hint, extracted and
// parsed by the verb's own argument checks, and accepted as given; without --keydir, the kit's directory.
func TestAddSecondRunsAsHinted(t *testing.T) {
	for _, cause := range []string{identity.CauseAnotherKey, identity.CauseKeyLost} {
		hint := (&identity.KeyringError{Cause: cause, Fill: map[string]string{"name": "m-x"}}).Hint()
		_, rest, found := strings.Cut(hint, "`dendra-miner keys add-second ")
		cmd, _, closed := strings.Cut(rest, "`")
		if !found || !closed {
			t.Fatalf("%s: no add-second command in the hint: %s", cause, hint)
		}
		flags, pos, err := splitArgs(strings.Fields(cmd), keysValued, keysBools)
		keydir, name, ok := addSecondTarget(flags, pos)
		if err != nil || !ok || keydir != identity.DefaultKeyDir || name != "m-x" || flags["yes"] != "true" {
			t.Fatalf("%s: the hinted command %q is not accepted: %v %v %q %q", cause, cmd, err, ok, keydir, name)
		}
	}
	flags, pos, err := splitArgs([]string{"--name", "m-x", "--yes"}, keysValued, keysBools)
	if keydir, _, ok := addSecondTarget(flags, pos); err != nil || !ok || keydir != "/data/keys" {
		t.Fatalf("add-second without --keydir: %q %v %v", keydir, ok, err)
	}
}
