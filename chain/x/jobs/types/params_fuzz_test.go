package types

import (
	"math"
	"math/big"
	"math/bits"
	"reflect"
	"testing"
)

// The maximum height is an explicit test assumption. Addition is monotone, so
// checking its largest operand certifies every height in [0, 2^32].
const assumedChainHeight = uint64(1 << 32)

func deadlineFitsAssumingHeightAtMost2To32(blocks uint64) bool {
	return blocks <= math.MaxInt64-assumedChainHeight
}

func TestDeadlineAdditionsAssumingHeightAtMost2To32(t *testing.T) {
	for _, blocks := range []uint64{0, 1, 1 << 32, math.MaxInt64 - assumedChainHeight, math.MaxInt64 - assumedChainHeight + 1, math.MaxInt64, math.MaxUint64} {
		largest := new(big.Int).Add(new(big.Int).SetUint64(blocks), new(big.Int).SetUint64(assumedChainHeight))
		want := largest.Cmp(big.NewInt(math.MaxInt64)) <= 0
		if got := deadlineFitsAssumingHeightAtMost2To32(blocks); got != want {
			t.Fatalf("blocks=%d largest_deadline=%s safe=%t want=%t", blocks, largest, got, want)
		}
	}
}

func FuzzParamsArithmetic(f *testing.F) {
	typ := reflect.TypeOf(Params{})
	bounds := []uint64{0, 1, 2, 3, 4, 14, 15, 16, 63, 64, 65, 99, 100, 101, 499, 500, 501, 2499, 2500, 2501, 6666, 6667, 6668, 9999, 10000, 10001, 9999999, 10000000, 10000001, 1<<32 - 1, 1 << 32, 1<<32 + 1, math.MaxInt64 - 1, math.MaxInt64, math.MaxInt64 + 1, math.MaxUint64}
	defaults := reflect.ValueOf(DefaultParams())
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).Type.Kind() != reflect.Uint64 {
			continue
		}
		f.Add(uint8(i), defaults.Field(i).Uint(), uint64(0), false)
		for _, v := range bounds {
			f.Add(uint8(i), v, uint64(0), false)
			f.Add(uint8(i), v, uint64(0), true)
		}
	}
	reward, _ := typ.FieldByName("ValidatorRewardBps")
	f.Add(uint8(reward.Index[0]), uint64(math.MaxUint64), uint64(1), false)
	dispute, _ := typ.FieldByName("DisputeWindow")
	f.Add(uint8(dispute.Index[0]), uint64(100), uint64(200), true)
	f.Fuzz(func(t *testing.T, field uint8, value, peer uint64, armed bool) {
		p := DefaultParams()
		if armed {
			p.VerificationMode = 1
			p.AuditSampleBps = 1000
			p.DisputeWindow = 100
			p.AuditResolveTimeout = 200
			p.DisputeBond = 1000
			p.CommitteeRevealDelay = 1
			p.HoldBps = 10000
			p.AvailEpochBlocks = 100
			p.AvailDeadlineBlocks = 10
			p.AvailSlashBps = 500
			p.AvailFailWindow = 10
			p.AvailFailK = 3
		}
		i := int(field) % typ.NumField()
		v := reflect.ValueOf(&p).Elem().Field(i)
		if v.Kind() != reflect.Uint64 {
			return
		}
		v.SetUint(value)
		name := typ.Field(i).Name
		if name == "ValidatorRewardBps" {
			p.TeamFeeBps = peer
		}
		if name == "TeamFeeBps" {
			p.ValidatorRewardBps = peer
		}
		if peer > 0 && name == "DisputeWindow" {
			p.AuditResolveTimeout = peer
		}
		if peer > 0 && name == "AuditResolveTimeout" {
			p.DisputeWindow = peer
		}
		if p.Validate() != nil {
			return
		}
		sum, carry := bits.Add64(p.ValidatorRewardBps, p.TeamFeeBps, 0)
		// x/jobs/keeper/msg_server_settle_semantic.go::settleOptimistic
		// subtracts these two shares from the protocol cut.
		if carry != 0 || sum > 10000 {
			t.Fatalf("accepted unsafe cut: validator=%d team=%d carry=%d", p.ValidatorRewardBps, p.TeamFeeBps, carry)
		}
		// These paths multiply a monetary amount by a rate before division.
		// x/jobs/keeper/msg_server_claim_subsidy.go::ClaimSubsidy (WorkGateBps)
		// x/jobs/keeper/msg_server_settle_semantic.go::settleOptimistic (cut/hold/burn)
		// x/jobs/keeper/availability.go::runAvailabilitySlash (AvailSlashBps)
		// x/jobs/keeper/antievasion.go::clawbackPayment (SilenceSlashBps)
		const supply = uint64(10_000_000_000_000)
		for label, rate := range map[string]uint64{
			"ProtocolFeeBps": p.ProtocolFeeBps, "ValidatorRewardBps": p.ValidatorRewardBps,
			"TeamFeeBps": p.TeamFeeBps, "MinerVestBps": p.MinerVestBps,
			"SlashLeakBps": p.SlashLeakBps, "FeeBurnBps": p.FeeBurnBps,
			"HoldBps": p.HoldBps, "SilenceSlashBps": p.SilenceSlashBps,
			"AvailSlashBps": p.AvailSlashBps, "WorkGateBps": p.WorkGateBps,
		} {
			if hi, _ := bits.Mul64(supply, rate); hi != 0 {
				t.Fatalf("accepted overflowing %s=%d", label, rate)
			}
		}
		// x/jobs/keeper/availability.go::runAvailabilityEpoch and
		// msg_server_prove_availability.go::ProveAvailability cast periods to int64.
		// The period is a divisor, not an offset added to a height.
		if p.AvailEpochBlocks > math.MaxInt64 {
			t.Fatalf("accepted unsafe AvailEpochBlocks=%d as a signed period", p.AvailEpochBlocks)
		}
		// The endpoint check covers every height up to the named assumption.
		for _, deadline := range []struct {
			name   string
			blocks uint64
		}{
			{"DisputeWindow", p.DisputeWindow},               // msg_server_adjudicate.go::AdjudicateDispute
			{"AuditResolveTimeout", p.AuditResolveTimeout},   // audit_sampling.go::runOptimisticAudit
			{"AvailDeadlineBlocks", p.AvailDeadlineBlocks},   // msg_server_prove_availability.go::ProveAvailability
			{"CommitteeRevealDelay", p.CommitteeRevealDelay}, // msg_server_open_job.go::OpenJob
			{"AppealWindow", p.AppealWindow},                 // audit_sampling.go::resolveDisputedAudit
			{"JobExpiryBlocks", p.JobExpiryBlocks},           // policy_params.go::effectiveJobExpiry
			{"JobEarlyExpiryBlocks", p.JobEarlyExpiryBlocks}, // msg_server_declare_unserved.go::DeclareUnserved
		} {
			if !deadlineFitsAssumingHeightAtMost2To32(deadline.blocks) {
				t.Fatalf("accepted unsafe %s=%d assuming height at most 2^32", deadline.name, deadline.blocks)
			}
		}
		// x/jobs/keeper/antievasion.go::effectiveSlashFloor casts this to int.
		if p.AuditMinQuorum > 0 && int(p.AuditMinQuorum) <= 0 {
			t.Fatalf("accepted negative quorum %d", p.AuditMinQuorum)
		}
		// x/jobs/keeper/policy_params.go::effectiveWorkCommitteeSize and
		// effectiveAuditDrawSize convert the configured draw sizes to int.
		for _, size := range []uint64{p.WorkCommitteeSize, p.AuditCommitteeDrawSize} {
			if size > 0 && int(size) <= 0 {
				t.Fatalf("accepted negative committee size %d", size)
			}
		}
		// x/jobs/keeper/availability.go::runAvailabilitySlash shifts a uint64 mask.
		if p.AvailSlashBps > 0 && (p.AvailFailWindow > 64 || p.AvailFailK > p.AvailFailWindow) {
			t.Fatal("accepted unsafe availability mask")
		}
		// Other fields are comparisons, clamped before casts, big.Int operands,
		// or reserved. Their use-site inventory is in the task report.
	})
}
