package types

// KitFloorRefusalMarker is the part of the refusal of a presence proof or a commit below the kit floor
// (`keeper/kit_floor.go::kitFloorAllows`) that the kits read to settle the challenge instead of sending it
// again: `cmd/dendra-miner/presence.go` and `services/miner.py`. Changing it breaks them.
const KitFloorRefusalMarker = "below min_kit_version"
