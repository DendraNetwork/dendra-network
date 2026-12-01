package main

import (
	"os"
	"regexp"
	"testing"
)

// The miner recognises the refusal by the marker the chain declares (x/jobs/types/kit_floor.go), the one the
// chain's refusal is built from (x/jobs/keeper/kit_floor.go::kitFloorAllows). The declaration is read from the
// chain's source, since the miner does not link the chain's types.
func TestKitFloorMarkerIsTheChains(t *testing.T) {
	src, err := os.ReadFile("../../x/jobs/types/kit_floor.go")
	if err != nil {
		t.Fatalf("the chain's marker cannot be read: %v", err)
	}
	m := regexp.MustCompile(`(?m)^const KitFloorRefusalMarker = "([^"]*)"$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("x/jobs/types/kit_floor.go declares no KitFloorRefusalMarker")
	}
	if string(m[1]) != kitFloorRefusalMarker {
		t.Fatalf("the chain refuses with %q, the miner reads %q", m[1], kitFloorRefusalMarker)
	}
	used, err := os.ReadFile("../../x/jobs/keeper/kit_floor.go")
	if err != nil {
		t.Fatalf("the chain's refusal cannot be read: %v", err)
	}
	if !regexp.MustCompile(`types\.KitFloorRefusalMarker`).Match(used) {
		t.Fatal("kitFloorAllows no longer builds its refusal from the marker")
	}
}
