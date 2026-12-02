package presence

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// answerHelp is the help of a dendrad that lists --answer-hash on `tx jobs create-commit`.
const answerHelp = `Usage:
  dendrad tx jobs create-commit [job_id] [prompt-commit] [result-commit] [kind] [flags]

Flags:
      --answer-hash string
      --config-hash string
      --kit-version uint
`

// F15: a primary commit carries --answer-hash only for a hash of 64 lowercase hex digits (the form
// x/jobs/keeper/msg_server_commit.go::commitAnswerHashAllowed requires), a dendrad that lists the flag on
// `tx jobs create-commit`, and a chain whose jobs module reads the field (CommitAnswerJobsVersion); the help is
// read once per process, a malformed hash reads nothing.
func TestCommitAnswerFlags(t *testing.T) {
	const h = "9d1e4c2b7a3f5e6d8c0b1a2f3e4d5c6b7a8f9e0d1c2b3a4f5e6d7c8b9a0f1e2d"
	d := &chainDouble{answers: []Answer{jobsAt(CommitAnswerJobsVersion)}}
	withCommitDoubles(t, d)
	var asked [][]string
	help := Answer{Out: answerHelp, Ran: true}
	commitHelp = func(args ...string) Answer {
		asked = append(asked, args)
		return help
	}
	for range 3 {
		if got := CommitAnswerFlags(h); !reflect.DeepEqual(got, []string{"--answer-hash", h}) {
			t.Fatalf("listed flag: %v", got)
		}
	}
	if len(asked) != 1 || strings.Join(asked[0], " ") != "tx jobs create-commit --help" {
		t.Fatalf("the help is read once per process: %v", asked)
	}

	resetCommitKit()
	asked = nil
	for _, bad := range []string{"", strings.ToUpper(h), h[:63], h + "0", " " + h, h[:63] + "g"} {
		if got := CommitAnswerFlags(bad); got != nil {
			t.Fatalf("hash %q sent: %v", bad, got)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("a malformed hash read the help: %v", asked)
	}

	resetCommitKit()
	help = Answer{Out: configHelp, Ran: true}
	if got := CommitAnswerFlags(h); got != nil {
		t.Fatalf("a dendrad without the flag: %v", got)
	}

	resetCommitKit()
	help = Answer{Err: "Error: node unreachable", Code: 1, Ran: true}
	if got := CommitAnswerFlags(h); got != nil {
		t.Fatalf("an unread help: %v", got)
	}
}

// F15 on the juror: on a chain whose jobs module may carry answer_hash, a dendrad that does not list the flag (a
// binary from before F15, whose query drops field 90) or whose help is unread cannot show the field, and the juror is
// told so; a dendrad that lists it, or a chain below the version, reads as before. A chain read at 4 is an epoch 16
// chain from before F15, which carries no answer_hash on any commit, whatever this process's dendrad lists.
func TestCommitAnswerUnread(t *testing.T) {
	for name, tc := range map[string]struct {
		chain Answer
		help  Answer
		want  bool
	}{
		"jobs at 5, flag listed":      {jobsAt(5), Answer{Out: answerHelp, Ran: true}, false},
		"jobs at 5, old dendrad":      {jobsAt(5), Answer{Out: configHelp, Ran: true}, true},
		"jobs at 6, old dendrad":      {jobsAt(6), Answer{Out: configHelp, Ran: true}, true},
		"jobs at 5, help unread":      {jobsAt(5), Answer{Err: "Error: exec format error", Code: 1, Ran: true}, true},
		"jobs at 4, flag listed":      {jobsAt(4), Answer{Out: answerHelp, Ran: true}, false},
		"jobs at 4, old dendrad":      {jobsAt(4), Answer{Out: configHelp, Ran: true}, false},
		"jobs at 4, help unread":      {jobsAt(4), Answer{Err: "Error: exec format error", Code: 1, Ran: true}, false},
		"jobs at 3, old dendrad":      {jobsAt(3), Answer{Out: configHelp, Ran: true}, false},
		"version unread, flag kept":   {Answer{Err: "Error: post failed", Code: 1, Ran: true}, Answer{Out: answerHelp, Ran: true}, false},
		"version unread, old dendrad": {Answer{Err: "Error: post failed", Code: 1, Ran: true}, Answer{Out: configHelp, Ran: true}, true},
		"no jobs row, old dendrad": {Answer{Out: `{"module_versions":[{"name":"bank","version":"4"}]}`, Ran: true},
			Answer{Out: configHelp, Ran: true}, true},
	} {
		d := &chainDouble{answers: []Answer{tc.chain}}
		withCommitDoubles(t, d)
		help := tc.help
		commitHelp = func(...string) Answer { return help }
		if got := CommitAnswerUnread(); got != tc.want {
			t.Fatalf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The juror's reading is closed on an unread version: until a version below CommitAnswerJobsVersion is read, an old
// dendrad means the field may be lost, through the whole wait before the next asking too; a version read below is
// kept as below until the next asking, and a failed asking after it goes back to closed. The version read below is
// 4, the one just under CommitAnswerJobsVersion.
func TestCommitAnswerUnreadStaysClosedUntilAVersionIsRead(t *testing.T) {
	failed := Answer{Err: "Error: post failed", Code: 1, Ran: true}
	d := &chainDouble{answers: []Answer{failed, jobsAt(4), failed, jobsAt(5)}}
	now := withCommitDoubles(t, d)
	commitHelp = func(...string) Answer { return Answer{Out: configHelp, Ran: true} }
	for _, step := range []struct {
		name  string
		after time.Duration
		want  bool
		asked int
	}{
		{"version unread", 0, true, 1},
		{"60 s later, node back but not asked", 60 * time.Second, true, 1},
		{"after the wait, read at 4", EpochRetryEvery, false, 2},
		{"60 s later, still at 4", 60 * time.Second, false, 2},
		{"after the wait, unread again", EpochRetryEvery, true, 3},
		{"after the wait, read at 5", EpochRetryEvery, true, 4},
	} {
		*now = now.Add(step.after)
		if got := CommitAnswerUnread(); got != step.want || d.asked != step.asked {
			t.Fatalf("%s: unread=%v asked %d, want %v asked %d", step.name, got, d.asked, step.want, step.asked)
		}
	}
}

// G154: only a chain read below CommitAnswerJobsVersion takes the embedding as a primary result; a version unread,
// absent or at or above it is not below, whatever this process's dendrad lists.
func TestCommitAnswerReadBelow(t *testing.T) {
	for name, tc := range map[string]struct {
		chain Answer
		want  bool
	}{
		"jobs at 3":      {jobsAt(3), true},
		"jobs at 4":      {jobsAt(4), true},
		"jobs at 5":      {jobsAt(5), false},
		"jobs at 6":      {jobsAt(6), false},
		"version unread": {Answer{Err: "Error: post failed", Code: 1, Ran: true}, false},
		"no jobs row":    {Answer{Out: `{"module_versions":[{"name":"bank","version":"4"}]}`, Ran: true}, false},
	} {
		d := &chainDouble{answers: []Answer{tc.chain}}
		withCommitDoubles(t, d)
		commitHelp = func(...string) Answer { return Answer{Out: configHelp, Ran: true} }
		if got := CommitAnswerReadBelow(); got != tc.want {
			t.Fatalf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The flag follows the chain's epoch like --config-hash: a dendrad newer than its chain would put field 90 in a
// message an older chain refuses. A chain at 4 is an epoch 16 chain from before F15, which refuses the field as an
// unknown critical field.
func TestCommitAnswerFlagsFollowTheChainEpoch(t *testing.T) {
	const h = "9d1e4c2b7a3f5e6d8c0b1a2f3e4d5c6b7a8f9e0d1c2b3a4f5e6d7c8b9a0f1e2d"
	for name, tc := range map[string]struct {
		answer Answer
		want   []string
	}{
		"jobs at 5":   {jobsAt(5), []string{"--answer-hash", h}},
		"jobs at 6":   {jobsAt(6), []string{"--answer-hash", h}},
		"jobs at 4":   {jobsAt(4), nil},
		"jobs at 3":   {jobsAt(3), nil},
		"unread":      {Answer{Err: "Error: post failed: connection refused", Code: 1, Ran: true}, nil},
		"no jobs row": {Answer{Out: `{"module_versions":[{"name":"bank","version":"4"}]}`, Ran: true}, nil},
	} {
		d := &chainDouble{answers: []Answer{tc.answer}}
		withCommitDoubles(t, d)
		commitHelp = func(...string) Answer { return Answer{Out: answerHelp, Ran: true} }
		if got := CommitAnswerFlags(h); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
