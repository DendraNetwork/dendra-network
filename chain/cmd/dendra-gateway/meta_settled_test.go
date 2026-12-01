package main

import (
	"testing"
)

// Payment metadata preserves accepted, unpaid and unknown outcomes.

func jobResultForMeta(settle *settleOut) *jobResult {
	return &jobResult{
		JID: "job1", Committee: []string{"dm1m"}, Beacon: "ab",
		FeeActual: ptrInt64(120), FeeEscrow: ptrInt64(900), Settle: settle,
	}
}

func ptrInt64(v int64) *int64 { return &v }
func ptrBool(v bool) *bool    { return &v }

func metaOf(t *testing.T, g *gateway, r *jobResult) *dendraMeta {
	t.Helper()
	m := g.dendraMeta(r)
	if m == nil {
		t.Fatal("dendraMeta is nil for a completed job")
	}
	return m
}

func Test_settled_is_read_from_the_settlement_in_three_states(t *testing.T) {
	g := &gateway{cfg: &config{exposeMeta: true, proofURL: "/proof"}}
	cases := []struct {
		name   string
		settle *settleOut
		want   *bool
	}{
		{"accepted", &settleOut{Settled: true, Reason: ""}, ptrBool(true)},
		{"refused", &settleOut{Settled: false, Reason: "primary commit missing"}, ptrBool(false)},
		{"no answer at all", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := metaOf(t, g, jobResultForMeta(c.settle))
			if c.want == nil && m.Settled != nil || c.want != nil && (m.Settled == nil || *m.Settled != *c.want) {
				t.Errorf("settled = %v, want %v", m.Settled, c.want)
			}
			if m.AuditState != "pending" {
				t.Errorf("audit_state = %q, want the documented constant", m.AuditState)
			}
			if m.JobID != "job1" {
				t.Errorf("job_id = %q", m.JobID)
			}
			if m.MinerID == nil || *m.MinerID != "dm1m" {
				t.Errorf("miner_id = %v, want the primary of a one-member committee", m.MinerID)
			}
		})
	}
}

func Test_no_job_id_no_block(t *testing.T) {
	g := &gateway{cfg: &config{exposeMeta: true}}
	if m := g.dendraMeta(&jobResult{Settle: &settleOut{Settled: true}}); m != nil {
		t.Errorf("a job without an id gave a block: %+v", m)
	}
}

// Test_meta_switched_off_and_partial_committee covers the two remaining readings of the same
// extractor: the block is switchable, and a committee that is not exactly one member leaves
// miner_id unknown with the full committee listed.
func Test_meta_switched_off_and_partial_committee(t *testing.T) {
	off := &gateway{cfg: &config{exposeMeta: false}}
	if m := off.dendraMeta(jobResultForMeta(nil)); m != nil {
		t.Error("the block is exposed with DENDRA_EXPOSE_META=0")
	}
	g := &gateway{cfg: &config{exposeMeta: true, proofURL: "/proof"}}
	r := jobResultForMeta(nil)
	r.Committee = []string{"a", "b"}
	m := metaOf(t, g, r)
	if m.MinerID != nil {
		t.Errorf("miner_id = %v for a committee of two, want unknown", *m.MinerID)
	}
	if len(m.Committee) != 2 {
		t.Errorf("committee = %v, want both members", m.Committee)
	}
	if m.CostUdndr == nil || *m.CostUdndr != 120 || m.EscrowUdndr == nil || *m.EscrowUdndr != 900 {
		t.Errorf("fees = %v escrowed, %v actual", m.EscrowUdndr, m.CostUdndr)
	}
}
