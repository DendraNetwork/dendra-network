// Package kit reads the kit's version and the floor it is held to. The floor is read from the environment
// as modea/kit_floor.py does today; R151 moves it to the chain, through Floor, with G68 (G73 section 4).
package kit

import (
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// FloorRefusalMarker is the part of the chain's refusal of a proof below the kit floor that settles the
// challenge (internal/presence/prover.go): the chain writes it from x/jobs/types.KitFloorRefusalMarker, and
// kit_floor_test.go::TestKitFloorMarkerIsTheChains reads that declaration, so the two cannot drift apart.
const FloorRefusalMarker = "below min_kit_version"

// VersionFile is where the image records the kit it was built for.
const VersionFile = "/app/built-for/KIT_VERSION"

// Version is the first line of path as a kit number, or nil when it cannot be read.
func Version(path string) *uint64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	// The first line as Python's text mode reads it (modea/kit_version.py::read_kit_version, readline in
	// universal newlines): a carriage return ends a line too.
	first := strings.TrimSpace(strings.SplitN(strings.ReplaceAll(string(b), "\r", "\n"), "\n", 2)[0])
	if n, ok := wire.UintValue(first); ok {
		return &n
	}
	return nil
}

var (
	kitMin      = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
	kitDeadline = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
)

// Policy is a floor and its deadline. The zero Policy is dormant.
type Policy struct {
	Floor    uint64
	Deadline time.Time
}

// PolicyFromEnv reads DENDRA_KIT_MIN and DENDRA_KIT_DEADLINE (modea/kit_floor.py::policy_from_env): both
// absent is dormant, one without the other or a malformed value is refused.
func PolicyFromEnv() (Policy, error) {
	return PolicyOf(os.Getenv("DENDRA_KIT_MIN"), os.Getenv("DENDRA_KIT_DEADLINE"))
}

// PolicyOf reads a floor and its deadline from their raw texts (modea/kit_floor.py::policy_from_env), the
// published KIT_MIN and KIT_DEADLINE included: whitespace around a value is ignored, both absent is dormant,
// one without the other or a malformed value is refused, never read as a default.
func PolicyOf(minRaw, deadlineRaw string) (Policy, error) {
	min, deadline := strings.TrimSpace(minRaw), strings.TrimSpace(deadlineRaw)
	if min == "" && deadline == "" {
		return Policy{}, nil
	}
	if min == "" || deadline == "" {
		return Policy{}, errors.New("kit floor and deadline: one without the other is not a policy")
	}
	if !kitMin.MatchString(min) {
		return Policy{}, errors.New("kit floor is not a kit number")
	}
	if !kitDeadline.MatchString(deadline) {
		return Policy{}, errors.New("kit deadline is not a UTC instant")
	}
	t, err := time.Parse(time.RFC3339, deadline)
	if err != nil {
		return Policy{}, errors.New("kit deadline does not exist on the calendar")
	}
	n, _ := strconv.ParseUint(min, 10, 64)
	return Policy{Floor: n, Deadline: t}, nil
}

// InForce is the floor at now: zero while dormant or before the deadline (modea/kit_floor.py::floor_in_force).
func (p Policy) InForce(now time.Time) uint64 {
	if p.Floor == 0 || now.Before(p.Deadline) {
		return 0
	}
	return p.Floor
}
