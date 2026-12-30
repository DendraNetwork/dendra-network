//go:build !unix

package selftest

// OneAtATime returns Unguarded on systems without flock.
func OneAtATime(Env, string) (LockState, func()) { return Unguarded, func() {} }
