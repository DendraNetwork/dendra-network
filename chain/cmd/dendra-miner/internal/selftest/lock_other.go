//go:build !unix

package selftest

// OneAtATime takes no lock where the platform has no flock, as miner_selftest.py::_one_at_a_time does
// without fcntl: the run goes on, unguarded.
func OneAtATime(Env, string) (LockState, func()) { return Unguarded, func() {} }
