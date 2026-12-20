package presence

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// G107: a create-commit carries --kit-version only on a chain whose jobs module reads kit_version on a commit
// (consensus version 3, epoch 16), read on the chain and not inferred from this kit's dendrad alone: an epoch 16
// kit staged before the upgrade height talks to an epoch 15 chain, which refuses a message with the field.

type chainDouble struct {
	answers []Answer // one per query, the last repeated
	asked   int
}

func (d *chainDouble) run(args ...string) Answer {
	d.asked++
	if strings.Join(args[:4], " ") != "query upgrade module-versions --output" {
		return Answer{Err: "unexpected query " + strings.Join(args, " "), Code: 1, Ran: true}
	}
	i := min(d.asked-1, len(d.answers)-1)
	return d.answers[i]
}

func jobsAt(v int) Answer {
	return Answer{Out: fmt.Sprintf(`{"module_versions":[{"name":"jobs","version":"%d"}]}`, v), Ran: true}
}

func withCommitDoubles(t *testing.T, chain *chainDouble) *time.Time {
	t.Helper()
	savedHelp, savedChain, savedNow := commitHelp, commitChain, commitNow
	now := time.Unix(1_800_000_000, 0)
	commitHelp = func(args ...string) Answer {
		return Answer{Out: "Usage:\n  dendrad tx jobs create-commit [job_id] [prompt-commit] [result-commit] [kind] [flags]\n\nFlags:\n      --kit-version uint\n", Ran: true}
	}
	commitChain = chain.run
	commitNow = func() time.Time { return now }
	resetCommitKit()
	t.Cleanup(func() { commitHelp, commitChain, commitNow = savedHelp, savedChain, savedNow; resetCommitKit() })
	return &now
}

func TestCommitKitFlagsFollowTheChainEpoch(t *testing.T) {
	kit := uint64(17)
	want := []string{"--kit-version", "17"}

	d := &chainDouble{answers: []Answer{jobsAt(3)}}
	withCommitDoubles(t, d)
	if got := CommitKitFlags(&kit); !reflect.DeepEqual(got, want) {
		t.Fatalf("epoch 16 chain: %v", got)
	}

	d = &chainDouble{answers: []Answer{jobsAt(2)}}
	withCommitDoubles(t, d)
	if got := CommitKitFlags(&kit); got != nil {
		t.Fatalf("epoch 15 chain with a dendrad that lists the flag: %v", got)
	}

	d = &chainDouble{answers: []Answer{{Err: "Error: post failed: connection refused", Code: 1, Ran: true}}}
	withCommitDoubles(t, d)
	if got := CommitKitFlags(&kit); got != nil {
		t.Fatalf("an unread chain: %v", got)
	}
}

// The chain moves from epoch 15 to 16 while the process runs: a reading below is asked again after
// EpochRetryEvery, not at every commit, and a reading at or above is kept (an epoch never goes back).
func TestCommitKitFlagsRereadTheEpoch(t *testing.T) {
	kit := uint64(17)
	d := &chainDouble{answers: []Answer{jobsAt(2), jobsAt(3)}}
	now := withCommitDoubles(t, d)
	for range 3 {
		if got := CommitKitFlags(&kit); got != nil {
			t.Fatalf("before the upgrade: %v", got)
		}
	}
	if d.asked != 1 {
		t.Fatalf("the chain was asked %d times within EpochRetryEvery, want once", d.asked)
	}
	*now = now.Add(EpochRetryEvery)
	if got := CommitKitFlags(&kit); !reflect.DeepEqual(got, []string{"--kit-version", "17"}) {
		t.Fatalf("after the upgrade: %v", got)
	}
	*now = now.Add(10 * EpochRetryEvery)
	for range 3 {
		_ = CommitKitFlags(&kit)
	}
	if d.asked != 2 {
		t.Fatalf("the chain was asked %d times, want twice: a reading of epoch 16 is kept", d.asked)
	}
}

// configHelp is the help of a dendrad that lists --config-hash on `tx jobs create-commit`.
const configHelp = `Usage:
  dendrad tx jobs create-commit [job_id] [prompt-commit] [result-commit] [kind] [flags]

Flags:
      --config-hash string
      --kit-version uint
`

// G8: a create-commit carries --config-hash only on a chain whose jobs module reads config_hash on a commit
// (consensus version 4), read on the chain like the kit flag: a kit's dendrad newer than its chain would put
// field 81 in a message the chain refuses, and every commit would fall.
func TestCommitConfigFlagsFollowTheChainEpoch(t *testing.T) {
	const h = "41f8c3c0b1f3ccfee3923d1d4a21ca4c9022b2fb7ffe8469d5dc93ef60d2c902"
	for name, tc := range map[string]struct {
		answer Answer
		want   []string
	}{
		"jobs at 4":   {jobsAt(4), []string{"--config-hash", h}},
		"jobs at 5":   {jobsAt(5), []string{"--config-hash", h}},
		"jobs at 3":   {jobsAt(3), nil},
		"jobs at 2":   {jobsAt(2), nil},
		"unread":      {Answer{Err: "Error: post failed: connection refused", Code: 1, Ran: true}, nil},
		"no jobs row": {Answer{Out: `{"module_versions":[{"name":"bank","version":"4"}]}`, Ran: true}, nil},
	} {
		d := &chainDouble{answers: []Answer{tc.answer}}
		withCommitDoubles(t, d)
		commitHelp = func(...string) Answer { return Answer{Out: configHelp, Ran: true} }
		if got := CommitConfigFlags(h); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The reading is the kit flag's own: a chain read below 4 is asked again after EpochRetryEvery, one at 4 is kept,
// and the kit flag, which needs 3, goes out on the reading the config flag made.
func TestCommitConfigFlagsShareTheEpochReading(t *testing.T) {
	const h = "41f8c3c0b1f3ccfee3923d1d4a21ca4c9022b2fb7ffe8469d5dc93ef60d2c902"
	kit := uint64(17)
	d := &chainDouble{answers: []Answer{jobsAt(3), jobsAt(4)}}
	now := withCommitDoubles(t, d)
	commitHelp = func(...string) Answer { return Answer{Out: configHelp, Ran: true} }
	for range 3 {
		if got := CommitConfigFlags(h); got != nil {
			t.Fatalf("jobs at 3: %v", got)
		}
	}
	if got := CommitKitFlags(&kit); !reflect.DeepEqual(got, []string{"--kit-version", "17"}) || d.asked != 1 {
		t.Fatalf("the kit flag on the same reading: %v, chain asked %d times", got, d.asked)
	}
	*now = now.Add(EpochRetryEvery)
	if got := CommitConfigFlags(h); !reflect.DeepEqual(got, []string{"--config-hash", h}) || d.asked != 2 {
		t.Fatalf("after the upgrade: %v, chain asked %d times", got, d.asked)
	}
	*now = now.Add(10 * EpochRetryEvery)
	for range 3 {
		_ = CommitConfigFlags(h)
		_ = CommitKitFlags(&kit)
	}
	if d.asked != 2 {
		t.Fatalf("the chain was asked %d times, want twice: a reading of 4 is kept", d.asked)
	}
}

func TestCommitEpochExpires(t *testing.T) {
	d := &chainDouble{answers: []Answer{jobsAt(99), jobsAt(2)}}
	now := withCommitDoubles(t, d)
	dir := t.TempDir()
	RestoreCommitEpoch(dir, "dendra", nil)
	kit := uint64(9)
	if flags, ready := CommitKitReading(&kit); !ready || len(flags) == 0 {
		t.Fatal("missing initial kit flags")
	}
	*now = now.Add(time.Hour)
	if flags, ready := CommitKitReading(&kit); !ready || len(flags) != 0 || d.asked != 2 {
		t.Errorf("a superseded jobs version survived revalidation: %v, ready %t, reads %d", flags, ready, d.asked)
	}
	resetCommitKit()
	d.answers = []Answer{{}}
	RestoreCommitEpoch(dir, "dendra", nil)
	if flags, ready := CommitKitReading(&kit); ready || len(flags) != 0 {
		t.Fatal("restart brought back the superseded jobs version")
	}
}

func TestCommitEpochOfflineExpiry(t *testing.T) {
	d := &chainDouble{answers: []Answer{jobsAt(99), {}}}
	now := withCommitDoubles(t, d)
	dir := t.TempDir()
	kit := uint64(9)
	RestoreCommitEpoch(dir, "dendra", nil)
	if flags, _ := CommitKitReading(&kit); len(flags) == 0 {
		t.Fatal("missing initial kit flags")
	}
	*now = now.Add(59 * time.Minute)
	resetCommitKit()
	RestoreCommitEpoch(dir, "dendra", nil)
	if flags, _ := CommitKitReading(&kit); len(flags) == 0 {
		t.Fatal("restart lost a recent reading")
	}
	*now = now.Add(time.Minute)
	if _, at := commitKit.cache.Read(*now); !at.IsZero() {
		t.Error("disk cache accepted an expired reading")
	}
	if _, at := commitKit.cache.Read(now.Add(-2 * time.Hour)); !at.IsZero() {
		t.Error("disk cache accepted a future reading")
	}
	for range 2 {
		if flags, ready := CommitKitReading(&kit); ready || len(flags) != 0 {
			t.Error("an expired reading allowed signing while offline")
		}
		resetCommitKit()
		RestoreCommitEpoch(dir, "dendra", nil)
	}
}
