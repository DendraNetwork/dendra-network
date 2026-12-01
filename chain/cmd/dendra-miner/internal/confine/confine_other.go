//go:build !linux

package confine

// Outside Linux the prctl controls do not exist and are reported as not applied, as modea/confine.py does.
func setNonDumpable() bool          { return false }
func setNoNewPrivs() (bool, string) { return false, "not Linux" }
func disableCoreDumps() bool        { return false }
func lockAllMemory() bool           { return false }
func setUmask() bool                { return false }
