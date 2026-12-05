// Package workloadbudget holds the transaction count used to reserve gas for a paid job.
package workloadbudget

// MaxSettlements covers a three-minute wait with a three-second poll and one final attempt.
const MaxSettlements = 61

// PricedSettlements bounds the priced runner used by the private driver and the free tier.
const PricedSettlements = 3

// R293 caps the dedicated workload key in micro-DNDR.
const DailyLimit int64 = 200_000_000
const MinimumFloor int64 = 100_000
const LifetimeLimit int64 = 10_000_000_000

const MaxConcurrency = 32

// GenerationRequest in the work engine rounds smaller requests up to 64.
const MinOutputTokens = 64
const MaxOutputTokens = 4096
