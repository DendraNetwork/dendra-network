package types

// KitFloorRefusalMarker is the part of the refusal of a presence proof or a commit below the kit floor
// (`keeper/kit_floor.go::kitFloorAllows`) that the kits read to settle the challenge instead of sending it
// again. The miner matches this text in internal/presence/prover.go to stop retrying.
const KitFloorRefusalMarker = "below min_kit_version"
