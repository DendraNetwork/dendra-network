package keeper_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// r189TableFile is the file that declares the r189 constants of the welcome bench.
const r189TableFile = "stake_open_phase_welcome_test.go"

// r189TableEntry pins one r189 constant to its entry of the mainnet genesis table: want is the value the binary
// writes there, a decimal string for an integer, a JSON boolean for a boolean.
type r189TableEntry struct {
	name, path string
	want       any
}

var r189TableEntries = []r189TableEntry{
	{"r189MinStake", "jobs.params.min_stake", r189MinStake},
	{"r189VerificationMode", "jobs.params.verification_mode", r189VerificationMode},
	{"r189AuditSampleBps", "jobs.params.audit_sample_bps", r189AuditSampleBps},
	{"r189SlashLeakBps", "jobs.params.slash_leak_bps", r189SlashLeakBps},
	{"r189DisputeWindow", "jobs.params.dispute_window", r189DisputeWindow},
	{"r189DisputeBond", "jobs.params.dispute_bond", r189DisputeBond},
	{"r189CommitteeRevealDelay", "jobs.params.committee_reveal_delay", r189CommitteeRevealDelay},
	{"r189AuditResolveTimeout", "jobs.params.audit_resolve_timeout", r189AuditResolveTimeout},
	{"r189AuditMinQuorum", "jobs.params.audit_min_quorum", r189AuditMinQuorum},
	{"r189HoldBps", "jobs.params.hold_bps", r189HoldBps},
	{"r189OpenPhaseEnabled", "jobs.params.open_phase.enabled", r189OpenPhaseEnabled},
	{"r189EntryStake", "jobs.params.open_phase.entry_stake_udndr", r189EntryStake},
	{"r189HeldPayBps", "jobs.params.open_phase.held_pay_bps", r189HeldPayBps},
	{"r189HeldPaySeconds", "jobs.params.open_phase.held_pay_seconds", r189HeldPaySeconds},
	{"r189HeldPayToStake", "jobs.params.open_phase.held_pay_to_stake", r189HeldPayToStake},
	{"r189JuryMinStake", "jobs.params.open_phase.jury_min_stake_udndr", r189JuryMinStake},
	{"r189PresenceFloor", "jobs.params.open_phase.presence_floor_stake_udndr", r189PresenceFloor},
	{"r189NewcomerSeconds", "jobs.params.stake.newcomer_seconds", uint64(r189NewcomerSeconds)},
	{"r189NewcomerMaxFee", "jobs.params.stake.newcomer_max_fee_udndr", r189NewcomerMaxFee},
	{"r189NewcomerAuditBps", "jobs.params.stake.newcomer_audit_bps", r189NewcomerAuditBps},
	{"r189ZeroStakeDrawWeight", "jobs.params.stake.zero_stake_draw_weight_udndr", r189ZeroStakeDrawWeight},
	{"r189DrawCap", "jobs.params.stake.draw_cap_udndr", r189DrawCap},
	{"r189JuryCap", "jobs.params.stake.jury_cap_udndr", r189JuryCap},
	{"r189JudgeMinStake", "jobs.params.stake.judge_min_stake_udndr", r189JudgeMinStake},
	{"r189UnbondingSeconds", "jobs.params.stake.unbonding_seconds", r189UnbondingSeconds},
	{"r189MaxUnbondingEntries", "jobs.params.stake.max_unbonding_entries", r189MaxUnbondingEntries},
	{"r189AuditAdaptive", "jobs.params.audit_adaptive", r189AuditAdaptive},
	{"r189AuditProbationJobs", "jobs.params.audit_probation_jobs", r189AuditProbationJobs},
	{"r189AuditCommitteeDrawSize", "jobs.params.audit_committee_draw_size", r189AuditCommitteeDrawSize},
	{"r189JudgeMissedDrawsMax", "jobs.params.judge_missed_draws_max", r189JudgeMissedDrawsMax},
	{"r189AuditUnwindBlocks", "jobs.params.audit_unwind_blocks", r189AuditUnwindBlocks},
	{"r189RegistrationCapEnabled", "jobs.params.registration_cap.enabled", r189RegistrationCapEnabled},
	{"r189RegistrationCapPerWindow", "jobs.params.registration_cap.cap_per_window", r189RegistrationCapPerWindow},
	{"r189RegistrationWindowSeconds", "jobs.params.registration_cap.window_seconds", r189RegistrationWindowSeconds},
	{"r189CardMaxValiditySeconds", "jobs.params.card_proof.max_validity_seconds", r189CardMaxValiditySeconds},
	{"r189CardRequiredForDraw", "jobs.params.card_proof.required_for_draw", r189CardRequiredForDraw},
	{"r189CardRequiredForPresence", "jobs.params.card_proof.required_for_presence", r189CardRequiredForPresence},
	{"r189CardRequiredForJury", "jobs.params.card_proof.required_for_jury", r189CardRequiredForJury},
}

// r189WelcomeEntries are the dates of the open phase, which step 4 poses with genesis_time: the table says how
// in their decide text, and the constant beside each is the offset that text gives (R273: the ramp starts at day
// 30, and rises to min_stake at day 60, when the phase ends, R275).
var r189WelcomeEntries = []struct {
	path, name string
	offset     int64
}{
	{"jobs.params.open_phase.ramp_start_time", "r189RampStartSeconds", r189RampStartSeconds},
	{"jobs.params.open_phase.ramp_end_time", "r189WelcomeSeconds", r189WelcomeSeconds},
	{"jobs.params.open_phase.end_time", "r189WelcomeSeconds", r189WelcomeSeconds},
}

var genesisOffset = regexp.MustCompile(`genesis_time \+ ([0-9]+)`)

// TestWelcomeConstantsAreTheMainnetTable checks every r189 constant of the welcome bench against the mainnet
// genesis table (dendra/onchain-staging/mainnet-genesis-table.json), so that the bench runs on the values the
// genesis will hold and not on a copy of them that could drift. Each decided entry must hold the constant's
// value; each date of the open phase must still be to decide, with a decide text that gives genesis_time + the
// offset r189WelcomeEntries pins beside it. An entry that is absent, holds no value or does not parse is red: nothing defaults.
// Every r189 constant of the bench is pinned here, which the parse of its file checks.
//
// It runs only when DENDRA_MAINNET_TABLE names the table, which is not in the public tree, as
// app/genesis_mainnet_decided_table_test.go::TestMainnetGenesisFromTheDecidedTable does. The bench
// dendra/onchain-staging/dendra_genesis_table_decided_test.sh drives it and is red when it fails or skips.
func TestWelcomeConstantsAreTheMainnetTable(t *testing.T) {
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		t.Skip("DENDRA_MAINNET_TABLE is not set")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab))
	require.NotEmpty(t, tab.Entries, "the table has no entries")

	pinned := map[string]bool{}
	for _, w := range r189WelcomeEntries {
		pinned[w.name] = true
	}
	for _, c := range r189TableEntries {
		pinned[c.name] = true
		e, ok := tab.Entries[c.path]
		if !ok {
			t.Errorf("%s (%s): no entry in the table", c.path, c.name)
			continue
		}
		v, ok := e["value"]
		if !ok {
			t.Errorf("%s (%s): no value in the table", c.path, c.name)
			continue
		}
		switch want := c.want.(type) {
		case uint64:
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				t.Errorf("%s (%s): value %s is not a decimal string, as the binary writes an integer", c.path, c.name, v)
				continue
			}
			got, err := strconv.ParseUint(s, 10, 64)
			if err != nil || strconv.FormatUint(got, 10) != s {
				t.Errorf("%s (%s): value %q is not a decimal integer", c.path, c.name, s)
				continue
			}
			if got != want {
				t.Errorf("%s is %d in the table, and the welcome bench pins %d (%s)", c.path, got, want, c.name)
			}
		case bool:
			var got bool
			if err := json.Unmarshal(v, &got); err != nil {
				t.Errorf("%s (%s): value %s is not a JSON boolean", c.path, c.name, v)
				continue
			}
			if got != want {
				t.Errorf("%s is %t in the table, and the welcome bench pins %t (%s)", c.path, got, want, c.name)
			}
		default:
			t.Fatalf("%s: a pin of type %T this test cannot read", c.name, c.want)
		}
	}

	for _, w := range r189WelcomeEntries {
		p := w.path
		e, ok := tab.Entries[p]
		if !ok {
			t.Errorf("%s: no entry in the table", p)
			continue
		}
		if v, posed := e["value"]; posed {
			t.Errorf("%s holds the value %s: step 4 posed it, so this test must read it against genesis_time + %d (%s)", p, v, w.offset, w.name)
			continue
		}
		var decide string
		if err := json.Unmarshal(e["decide"], &decide); err != nil || decide == "" {
			t.Errorf("%s: neither a value nor a readable decide text (%s)", p, e["decide"])
			continue
		}
		offsets := genesisOffset.FindAllStringSubmatch(decide, -1)
		if len(offsets) == 0 {
			t.Errorf("%s: its decide text gives no genesis_time + offset (%q)", p, decide)
		}
		for _, o := range offsets {
			if o[1] != strconv.FormatInt(w.offset, 10) {
				t.Errorf("%s: its decide text gives genesis_time + %s, and the welcome bench pins %d (%s)", p, o[1], w.offset, w.name)
			}
		}
	}

	// Every r189 constant the bench declares is pinned above.
	file, err := parser.ParseFile(token.NewFileSet(), r189TableFile, nil, 0)
	require.NoError(t, err)
	var declared []string
	for _, d := range file.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			for _, n := range s.(*ast.ValueSpec).Names {
				if strings.HasPrefix(n.Name, "r189") {
					declared = append(declared, n.Name)
				}
			}
		}
	}
	sort.Strings(declared)
	require.NotEmpty(t, declared, "%s declares no r189 constant", r189TableFile)
	for _, n := range declared {
		if !pinned[n] {
			t.Errorf("%s declares %s, which this test does not check against the table", r189TableFile, n)
		}
	}
	for n := range pinned {
		if i := sort.SearchStrings(declared, n); i == len(declared) || declared[i] != n {
			t.Errorf("this test pins %s, which %s does not declare", n, r189TableFile)
		}
	}
}
