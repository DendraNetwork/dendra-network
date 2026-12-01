package selftest

// LockState is the answer of OneAtATime.
type LockState int

// The three answers of OneAtATime: only a lock another process holds is Busy.
const (
	Held LockState = iota
	Busy
	Unguarded
)
