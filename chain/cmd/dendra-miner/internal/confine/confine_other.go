//go:build !linux

package confine

// Platforms without prctl report its controls as inactive.
func setNonDumpable() bool          { return false }
func setNoNewPrivs() (bool, string) { return false, "not Linux" }
func disableCoreDumps() bool        { return false }
func lockAllMemory() bool           { return false }
func setUmask() bool                { return false }
