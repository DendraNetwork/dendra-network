package main

import "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"

// kitFloorRefusalMarker is the part of the chain's refusal of a proof below the kit floor that settles the
// challenge (internal/presence/prover.go reads kit.FloorRefusalMarker, the same value): the chain writes it
// from x/jobs/types.KitFloorRefusalMarker, and TestKitFloorMarkerIsTheChains reads that declaration, so the
// two cannot drift apart.
const kitFloorRefusalMarker = kit.FloorRefusalMarker
