// Package kit reads the installed version and the minimum version policy.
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

// FloorRefusalMarker must match the chain's refusal text so a settled challenge is never retried.
const FloorRefusalMarker = "below min_kit_version"

// VersionFile is where the image records the kit it was built for.
const VersionFile = "/app/built-for/KIT_VERSION"

// Version is the first line of path as a kit number, or nil when it cannot be read.
func Version(path string) *uint64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	// A carriage return also ends the first line.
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

// PolicyFromEnv reads DENDRA_KIT_MIN and DENDRA_KIT_DEADLINE: both
// absent is dormant, one without the other or a malformed value is refused.
func PolicyFromEnv() (Policy, error) {
	return PolicyOf(os.Getenv("DENDRA_KIT_MIN"), os.Getenv("DENDRA_KIT_DEADLINE"))
}

// PolicyOf reads the minimum kit version and its enforcement deadline.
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

// InForce is the floor at now: zero while dormant or before the deadline.
func (p Policy) InForce(now time.Time) uint64 {
	if p.Floor == 0 || now.Before(p.Deadline) {
		return 0
	}
	return p.Floor
}
