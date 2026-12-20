package identity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

const (
	AutoStakeMinimum = "minimum"
	AutoStakeTarget  = "target"
	AutoStakeOff     = "off"

	// The initial mainnet supply bounds any single stake target.
	AutoStakeTargetCap = 10_000_000 * units.PerDNDR
	autoStakeFile      = "auto-stake.json"
)

type AutoStakePolicy struct {
	Mode   string `json:"mode"`
	Target uint64 `json:"target_udndr,omitempty"`
}

func (p AutoStakePolicy) Valid() bool {
	switch p.Mode {
	case AutoStakeMinimum, AutoStakeOff:
		return p.Target == 0
	case AutoStakeTarget:
		return p.Target > 0 && p.Target <= AutoStakeTargetCap
	}
	return false
}

// AutoStakeUnreadable is what a read answers when the settings file exists but cannot be trusted (a read error, broken
// JSON, an unknown mode, an amount outside 0 < target <= AutoStakeTargetCap). It is never written, and it pauses the
// automatic staking: a file that said "off" must not turn into "minimum" by being unreadable (the rule of the zero).
const AutoStakeUnreadable = "unreadable"

// ReadAutoStakePolicy reads the settings. An absent file is the zero policy (Effective then says minimum, or off for an
// installer opt-out). Any other failure is the AutoStakeUnreadable policy, which stakes nothing.
func ReadAutoStakePolicy(dir string) AutoStakePolicy {
	if dir == "" {
		return AutoStakePolicy{}
	}
	raw, err := os.ReadFile(filepath.Join(dir, autoStakeFile))
	if errors.Is(err, os.ErrNotExist) {
		return AutoStakePolicy{}
	}
	var p AutoStakePolicy
	if err != nil || json.Unmarshal(raw, &p) != nil || !p.Valid() {
		return AutoStakePolicy{Mode: AutoStakeUnreadable}
	}
	return p
}

// Effective preserves the installer's opt-out until the app saves an explicit mode.
func (p AutoStakePolicy) Effective(legacyEnabled bool) AutoStakePolicy {
	if p.Mode != "" {
		return p
	}
	if !legacyEnabled {
		return AutoStakePolicy{Mode: AutoStakeOff}
	}
	return AutoStakePolicy{Mode: AutoStakeMinimum}
}

func (p AutoStakePolicy) Hold(roleMin, stakeMax uint64, stakeAuto bool) uint64 {
	if p.Mode == AutoStakeOff {
		return 0
	}
	return StakeHold(max(roleMin, p.Target), stakeMax, stakeAuto)
}

func WriteAutoStakePolicy(dir string, p AutoStakePolicy) error {
	if !p.Valid() {
		return errors.New("invalid automatic staking settings")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeStakeFile(dir, autoStakeFile, raw)
}

// PolicyAfterWithdrawal is the settings an operator's withdrawal leaves, so that the funds it frees are never staked
// again by the automatic staking (the owner's decision on C2). cur is the effective policy, remaining the stake the
// withdrawal leaves, roleMin the role's minimum, read whether both were read. It never raises anything:
//   - off and unreadable stay as they are;
//   - a stake left under the role's minimum (or a reading that failed) switches the staking off, since the minimum
//     itself would stake the freed funds again;
//   - in target mode, a target above the stake left drops to it.
//
// The sentence says it in the plan, before the confirmation; it is empty when nothing changes.
func PolicyAfterWithdrawal(cur AutoStakePolicy, remaining, roleMin uint64, read bool) (AutoStakePolicy, string) {
	if cur.Mode != AutoStakeMinimum && cur.Mode != AutoStakeTarget {
		return cur, ""
	}
	if !read {
		return AutoStakePolicy{Mode: AutoStakeOff}, "Auto-stake switches off because the stake left or the minimum of the role could not be read; the withdrawn amount will not be staked again."
	}
	if remaining == 0 || remaining < roleMin {
		return AutoStakePolicy{Mode: AutoStakeOff}, "Auto-stake switches off: the stake left, " + units.DNDR(remaining) + ", is under the minimum of " + units.DNDR(roleMin) + ", and the minimum would stake the withdrawn amount again. Below the required stake the miner receives no jobs."
	}
	if cur.Mode == AutoStakeTarget && remaining < cur.Target {
		return AutoStakePolicy{Mode: AutoStakeTarget, Target: remaining}, "Auto-stake target lowers to " + units.DNDR(remaining) + "; the withdrawn amount will not be staked again."
	}
	return cur, ""
}

// SnapshotAutoStakePolicy keeps the settings file as it is, to put it back when a withdrawal is proven not sent.
func SnapshotAutoStakePolicy(dir string) (raw []byte, existed bool, err error) {
	raw, err = os.ReadFile(filepath.Join(dir, autoStakeFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return raw, err == nil, err
}

// RestoreAutoStakePolicy puts a snapshot back.
func RestoreAutoStakePolicy(dir string, raw []byte, existed bool) error {
	if !existed {
		err := os.Remove(filepath.Join(dir, autoStakeFile))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return writeStakeFile(dir, autoStakeFile, raw)
}

// LockStake serializes local funding decisions with manual stake sends and settings saves.
func LockStake(dir string) (func(), error) {
	if dir == "" {
		return func() {}, nil
	}
	lock := flock.New(filepath.Join(dir, ".stake.lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("another stake operation is in progress")
	}
	return func() { _ = lock.Close() }, nil
}

func writeStakeFile(dir, name string, raw []byte) error {
	f, err := os.CreateTemp(dir, ".stake-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncStakeDir(dir)
}

func syncStakeDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
