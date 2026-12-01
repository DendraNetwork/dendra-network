// Package chaintime holds the single definition of the link between a block count and a duration.
//
// The chain counts time in blocks, because height is the only deterministic clock two validators
// agree on. But almost every one of those numbers means a duration: `epoch_blocks = 6 307 200`
// means "one year", `audit_resolve_timeout` means "a few minutes", `miner_prune_blocks` means
// "days of inactivity". Left alone, the conversion happens in the head of whoever writes the
// constant, with an assumed number of seconds per block restated in several places and wordings.
//
// That gives an absolute value, correct when written, whose meaning depends on an outside quantity
// nothing watches. If the real block interval doubles, none of these numbers change, yet the
// emission epoch becomes two years, so "about 22 %/year" becomes about 22 % every two years, with
// no test, guard or parameter changing value. The drift is silent and it lands on the monetary
// curve.
//
// TargetBlockSeconds is a target the chain cannot guarantee. CometBFT does not fix the block
// interval in consensus: it results from `timeout_commit`, which is node configuration, plus real
// network propagation. So no value expressed here can be enforced on-chain, and the real interval
// drifts with load and topology. Any block count that claims to be a duration is an estimate; this
// package only makes the estimate visible and changeable in one place.
package chaintime

// Duration units, in seconds. Written once so that block constants read as `Year / TargetBlockSeconds`
// instead of as figures the reader has to divide mentally.
const (
	Minute uint64 = 60
	Hour   uint64 = 60 * Minute
	Day    uint64 = 24 * Hour
	Year   uint64 = 365 * Day // Plain calendar year: 365 days, not 365.25. The 6-hour difference is
	// far below the uncertainty on the block interval itself, and a round value stays readable.
)

// TargetBlockSeconds is the block interval the network targets, in seconds.
//
// Changing this value changes the meaning of every derived constant, and the genesis app hash
// (`x/emission` derives `DefaultEpochBlocks` from it). It is a consensus decision, taken together
// with a chain reset.
//
// It was aligned at the mainnet genesis reset to the interval the mainnet genesis table decides
// (`block_interval.seconds` of dendra/onchain-staging/mainnet-genesis-table.json: timeout_commit 5 s,
// about 5.02 s measured on the testnet). It was 1 before, five times below what the testnet
// measured. `app/block_interval_table_test.go::TestTargetBlockSecondsIsTheTables` holds the two equal,
// so the table's durations and the binary's are read at the same interval.
//
// It stays a target the chain cannot enforce: the real interval comes from node configuration and
// the network, and it can drift again. So for any duration derived from here, quote the block count,
// which is exact, and attach the assumption to the seconds: a number of days or years is the block
// count multiplied by an assumption. `cmd/dendra-alert/intervalwatch.go::checkInterval` sets the
// measured interval beside this one.
const TargetBlockSeconds uint64 = 5

// Blocks converts a duration in seconds into a block count at the target interval.
// The division is an integer one: a duration that is not a multiple of the interval is truncated.
// Truncating a window is preferable to overshooting it: a window that is too short fires its guard
// early, which is recoverable, while one that is too long fires it late, which is not.
func Blocks(seconds uint64) uint64 { return seconds / TargetBlockSeconds }

// Seconds converts a block count into the targeted duration in seconds. It is the inverse of Blocks
// up to truncation: `Seconds(Blocks(d)) <= d`.
func Seconds(blocks uint64) uint64 { return blocks * TargetBlockSeconds }
