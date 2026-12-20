package presence

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestCommitKitFlags puts --kit-version on a create-commit only for a kit read above zero and a dendrad that
// lists the flag on `tx jobs create-commit`, whose help is read once per process (registry follow-up s11).
func TestCommitKitReadingSurvivesRPCFailure(t *testing.T) {
	resetCommitKit()
	oldChain, oldHelp, oldNow := commitChain, commitHelp, commitNow
	t.Cleanup(func() {
		resetCommitKit()
		commitChain, commitHelp, commitNow = oldChain, oldHelp, oldNow
	})
	now := time.Unix(1000, 0)
	commitNow = func() time.Time { return now }
	commitHelp = func(...string) Answer {
		return Answer{Ran: true, Out: "Usage:\n  dendrad tx jobs create-commit [flags]\nFlags:\n  --kit-version uint\n"}
	}
	commitChain = func(...string) Answer { return Answer{} }
	kit := uint64(9)
	dir := t.TempDir()
	RestoreCommitEpoch(dir, "dendra-test", nil)
	if flags, ready := CommitKitReading(&kit); ready || len(flags) != 0 {
		t.Fatalf("unread jobs version allowed a commit: %v, %t", flags, ready)
	}
	commitChain = func(...string) Answer {
		return Answer{Ran: true, Out: `{"module_versions":[{"name":"jobs","version":"3"}]}`}
	}
	now = now.Add(EpochRetryEvery)
	if flags, ready := CommitKitReading(&kit); !ready || len(flags) != 2 || flags[1] != "9" {
		t.Fatalf("the recovered RPC did not enable kit flags: %v, %t", flags, ready)
	}
	resetCommitKit()
	commitChain = func(...string) Answer { return Answer{} }
	RestoreCommitEpoch(dir, "dendra-test", nil)
	if flags, ready := CommitKitReading(&kit); !ready || len(flags) != 2 || flags[1] != "9" {
		t.Fatalf("cold restart lost the kit flags: %v, %t", flags, ready)
	}
}

func TestCommitKitFlags(t *testing.T) {
	help := func(flag string) string {
		return "Create a new commit\n\nUsage:\n  dendrad tx jobs create-commit [job_id] [prompt-commit] [result-commit] [kind] [flags]\n\nFlags:\n" + flag + "      --model-id string\n"
	}
	var asked [][]string
	answer := Answer{}
	saved, savedChain := commitHelp, commitChain
	defer func() { commitHelp, commitChain = saved, savedChain; resetCommitKit() }()
	// The chain runs epoch 16 here: commit_epoch_test.go holds the epoch's own cases.
	commitChain = func(...string) Answer { return jobsAt(CommitKitJobsVersion) }
	commitHelp = func(args ...string) Answer {
		asked = append(asked, args)
		return answer
	}
	reset := func(a Answer) {
		resetCommitKit()
		asked = nil
		answer = a
	}
	kit := func(n uint64) *uint64 { return &n }

	reset(Answer{Out: help("      --kit-version uint   the kit number\n"), Ran: true})
	for range 3 {
		if got := CommitKitFlags(kit(17)); !reflect.DeepEqual(got, []string{"--kit-version", "17"}) {
			t.Fatalf("listed flag: %v", got)
		}
	}
	if len(asked) != 1 || strings.Join(asked[0], " ") != "tx jobs create-commit --help" {
		t.Fatalf("the help is read once per process: %v", asked)
	}

	reset(Answer{Out: help("      --kit-version uint\n"), Ran: true})
	if got := CommitKitFlags(nil); got != nil || len(asked) != 0 {
		t.Fatalf("an unread kit is sent: %v (help read %d)", got, len(asked))
	}
	if got := CommitKitFlags(kit(0)); got != nil {
		t.Fatalf("kit zero is sent: %v", got)
	}

	reset(Answer{Out: help(""), Ran: true})
	if got := CommitKitFlags(kit(17)); got != nil {
		t.Fatalf("a dendrad without the flag: %v", got)
	}
	answer = Answer{Out: help("      --kit-version uint\n"), Ran: true}
	if got := CommitKitFlags(kit(17)); got != nil || len(asked) != 1 {
		t.Fatalf("a help read without the flag is kept for the process: %v (help read %d)", got, len(asked))
	}

	reset(Answer{Err: "Error: node unreachable", Code: 1, Ran: true})
	if got := CommitKitFlags(kit(17)); got != nil {
		t.Fatalf("an unread help: %v", got)
	}
	answer = Answer{Out: help("      --kit-version uint\n"), Ran: true}
	if got := CommitKitFlags(kit(17)); !reflect.DeepEqual(got, []string{"--kit-version", "17"}) || len(asked) != 2 {
		t.Fatalf("an unread help is asked again: %v (help read %d)", got, len(asked))
	}

	reset(Answer{Out: "Usage:\n  dendrad tx jobs [command]\n\nFlags:\n      --kit-version uint\n", Ran: true})
	if got := CommitKitFlags(kit(17)); got != nil {
		t.Fatalf("the parent's help: %v", got)
	}
}

// TestCommitConfigFlags puts --config-hash on a create-commit only for a digest of 64 lowercase hex digits and a
// dendrad that lists the flag on `tx jobs create-commit`; the help is read once per process, and a malformed
// hash reads nothing.
func TestCommitConfigFlags(t *testing.T) {
	const h = "41f8c3c0b1f3ccfee3923d1d4a21ca4c9022b2fb7ffe8469d5dc93ef60d2c902"
	help := func(flag string) string {
		return "Create a new commit\n\nUsage:\n  dendrad tx jobs create-commit [job_id] [prompt-commit] [result-commit] [kind] [flags]\n\nFlags:\n" + flag + "      --model-id string\n"
	}
	var asked [][]string
	answer := Answer{}
	saved, savedChain := commitHelp, commitChain
	defer func() { commitHelp, commitChain = saved, savedChain; resetCommitKit() }()
	// The chain's jobs module reads config_hash here: commit_epoch_test.go holds the epoch's own cases.
	commitChain = func(...string) Answer { return jobsAt(4) }
	commitHelp = func(args ...string) Answer {
		asked = append(asked, args)
		return answer
	}
	reset := func(a Answer) {
		resetCommitKit()
		asked = nil
		answer = a
	}

	reset(Answer{Out: help("      --config-hash string\n"), Ran: true})
	for range 3 {
		if got := CommitConfigFlags(h); !reflect.DeepEqual(got, []string{"--config-hash", h}) {
			t.Fatalf("listed flag: %v", got)
		}
	}
	if len(asked) != 1 || strings.Join(asked[0], " ") != "tx jobs create-commit --help" {
		t.Fatalf("the help is read once per process: %v", asked)
	}

	reset(Answer{Out: help("      --config-hash string\n"), Ran: true})
	for _, bad := range []string{"", strings.ToUpper(h), h[:63], h + "0", " " + h} {
		if got := CommitConfigFlags(bad); got != nil {
			t.Fatalf("hash %q sent: %v", bad, got)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("a malformed hash read the help: %v", asked)
	}

	reset(Answer{Out: help("      --kit-version uint\n"), Ran: true})
	if got := CommitConfigFlags(h); got != nil {
		t.Fatalf("a dendrad without the flag: %v", got)
	}

	reset(Answer{Err: "Error: node unreachable", Code: 1, Ran: true})
	if got := CommitConfigFlags(h); got != nil {
		t.Fatalf("an unread help: %v", got)
	}
}
