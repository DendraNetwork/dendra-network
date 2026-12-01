package sealbox

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func seat() Seat {
	return Seat{ChainID: "dendra-bench", JobID: "job1", MinerID: "dm1abc", Jury: JuryAudit}
}

// The seal a judge sends is the chain's own definition (types/verdict_seal.go::SealOf), for every field.
func TestSealIsTheChainsSealOf(t *testing.T) {
	r := Record{Seat: seat(), Vote: VoteInvalid, Salt: strings.Repeat("ab", 32)}
	want := jobstypes.SealOf("dendra-bench", "job1", "dm1abc", jobstypes.JuryKind_JURY_KIND_AUDIT, 2,
		jobstypes.VerdictVote_VERDICT_VOTE_INVALID, strings.Repeat("ab", 32))
	if got := r.Seal(2); got != want {
		t.Fatalf("seal %s, the chain computes %s", got, want)
	}
	r.Seat.Jury, r.Vote = JuryRedo, VoteValid
	want = jobstypes.SealOf("dendra-bench", "job1", "dm1abc", jobstypes.JuryKind_JURY_KIND_REDO, 1,
		jobstypes.VerdictVote_VERDICT_VOTE_VALID, strings.Repeat("ab", 32))
	if got := r.Seal(1); got != want {
		t.Fatalf("redo seal %s, the chain computes %s", got, want)
	}
	if JuryAudit != int32(jobstypes.JuryKind_JURY_KIND_AUDIT) || JuryRedo != int32(jobstypes.JuryKind_JURY_KIND_REDO) ||
		VoteInvalid != int32(jobstypes.VerdictVote_VERDICT_VOTE_INVALID) || VoteValid != int32(jobstypes.VerdictVote_VERDICT_VOTE_VALID) {
		t.Fatal("the numbers drifted from the chain's enums")
	}
}

// The record is on disk, private, before Create returns, and a second Create for the same seat keeps the
// first vote and salt: a judge never seals a vote other than the one it wrote first.
func TestCreateWritesOnceAndNeverChangesTheVote(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Create(seat(), VoteInvalid)
	if err != nil {
		t.Fatal(err)
	}
	if !jobstypes.IsLowerHex(r.Salt, jobstypes.VerdictSaltHexLen) {
		t.Fatalf("salt %q is not 64 lowercase hex", r.Salt)
	}
	st, err := os.Stat(b.path(seat()))
	if err != nil {
		t.Fatal("no record on disk after Create:", err)
	}
	if st.Mode().Perm() != 0600 {
		t.Fatalf("record mode %v, want 0600: the salt is a secret until the reveal", st.Mode().Perm())
	}
	again, err := b.Create(seat(), VoteValid)
	if err != nil {
		t.Fatal(err)
	}
	if again.Vote != VoteInvalid || again.Salt != r.Salt {
		t.Fatalf("a second Create changed the seat: vote %d salt %s, first vote %d salt %s", again.Vote, again.Salt, r.Vote, r.Salt)
	}
	other := seat()
	other.Jury = JuryRedo
	o, err := b.Create(other, VoteValid)
	if err != nil {
		t.Fatal(err)
	}
	if o.Salt == r.Salt {
		t.Fatal("two seats share a salt")
	}
}

// A restarted judge reads back what it wrote: the vote, the salt, the rounds noted and the state.
func TestARestartReadsTheRecordBack(t *testing.T) {
	dir := t.TempDir()
	b, _ := Open(dir)
	r, err := b.Create(seat(), VoteValid)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.NoteRound(r, 1); err != nil {
		t.Fatal(err)
	}
	if err := b.Confirm(r, 1); err != nil {
		t.Fatal(err)
	}
	b2, _ := Open(dir)
	got, err := b2.Load(seat())
	if err != nil || got == nil {
		t.Fatalf("load after restart: %v %v", got, err)
	}
	if got.Vote != VoteValid || got.Salt != r.Salt || len(got.Rounds) != 1 || got.Rounds[0] != 1 || got.Confirmed != 1 || got.Revealed {
		t.Fatalf("record read back %+v, written %+v", got, r)
	}
	all, err := b2.List()
	if err != nil || len(all) != 1 || all[0].Seat != seat() {
		t.Fatalf("list %v %v", all, err)
	}
	if err := b2.MarkRevealed(got); err != nil {
		t.Fatal(err)
	}
	got, _ = b2.Load(seat())
	if !got.Revealed {
		t.Fatal("revealed state lost")
	}
}

// A record that cannot be read is an error, never an absence: an absence would let the judge draw a new
// salt and a new vote for a seat that may already be sealed.
func TestAnUnreadableRecordIsAnErrorNotAnAbsence(t *testing.T) {
	b, _ := Open(t.TempDir())
	if err := os.WriteFile(b.path(seat()), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if r, err := b.Load(seat()); err == nil {
		t.Fatalf("a corrupt record read as %+v", r)
	}
	if _, err := b.Create(seat(), VoteInvalid); err == nil {
		t.Fatal("Create replaced a corrupt record with a fresh salt")
	}
	if _, err := b.List(); err == nil {
		t.Fatal("List hid a corrupt record")
	}
}

// Every field is checked on read: a record for another seat, a salt in upper case, an unknown vote, a
// confirmed round never noted, rounds out of order.
func TestValidateRefusesARecordThatCouldNotOpenItsSeal(t *testing.T) {
	good := Record{Version: 1, Seat: seat(), Vote: VoteInvalid, Salt: strings.Repeat("0f", 32), Rounds: []uint64{1, 2}, Confirmed: 2}
	if err := good.validate(seat()); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*Record){
		"other seat":       func(r *Record) { r.Seat.MinerID = "dm1other" },
		"other chain":      func(r *Record) { r.Seat.ChainID = "other" },
		"upper salt":       func(r *Record) { r.Salt = strings.Repeat("0F", 32) },
		"short salt":       func(r *Record) { r.Salt = "0f" },
		"unknown vote":     func(r *Record) { r.Vote = 5 },
		"zero vote":        func(r *Record) { r.Vote = 0 },
		"unknown jury":     func(r *Record) { r.Seat.Jury = 0 },
		"round zero":       func(r *Record) { r.Rounds = []uint64{0} },
		"rounds unordered": func(r *Record) { r.Rounds = []uint64{2, 1} },
		"confirm unnoted":  func(r *Record) { r.Confirmed = 3 },
		"version":          func(r *Record) { r.Version = 2 },
	}
	for name, mutate := range bad {
		r := good
		r.Rounds = append([]uint64(nil), good.Rounds...)
		mutate(&r)
		if err := r.validate(seat()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// NoteRound is on disk before it returns, and once only per round; Confirm needs a noted round.
func TestNoteRoundIsDurableAndConfirmNeedsANotedRound(t *testing.T) {
	dir := t.TempDir()
	b, _ := Open(dir)
	r, _ := b.Create(seat(), VoteInvalid)
	if err := b.Confirm(r, 1); err == nil {
		t.Fatal("confirmed a round that was never noted")
	}
	for _, n := range []uint64{1, 1, 2} {
		if err := b.NoteRound(r, n); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(b.path(seat()))
	if err != nil {
		t.Fatal(err)
	}
	var disk Record
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk.Rounds) != 2 || disk.Rounds[0] != 1 || disk.Rounds[1] != 2 {
		t.Fatalf("rounds on disk %v, want [1 2]", disk.Rounds)
	}
	if err := b.NoteRound(r, 1); err != nil {
		t.Fatal(err)
	}
	if err := b.NoteRound(r, 0); err == nil {
		t.Fatal("round 0 noted")
	}
}

// The candidates of a reveal: the confirmed round alone when there is one, otherwise every noted round, the
// latest first. Every candidate opens with the same vote and salt.
func TestRevealRounds(t *testing.T) {
	r := Record{Rounds: []uint64{1, 2}}
	if got := r.RevealRounds(); len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("unconfirmed candidates %v, want [2 1]", got)
	}
	r.Confirmed = 1
	if got := r.RevealRounds(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("confirmed candidates %v, want [1 2]", got)
	}
	if got := (Record{}).RevealRounds(); len(got) != 0 {
		t.Fatalf("a record with no seal sent has candidates %v", got)
	}
}

// Remove forgets one seat and nothing else; a missing seat is not an error.
func TestRemove(t *testing.T) {
	b, _ := Open(t.TempDir())
	_, _ = b.Create(seat(), VoteInvalid)
	other := seat()
	other.JobID = "job2"
	_, _ = b.Create(other, VoteValid)
	if err := b.Remove(seat()); err != nil {
		t.Fatal(err)
	}
	if err := b.Remove(seat()); err != nil {
		t.Fatal(err)
	}
	if r, _ := b.Load(seat()); r != nil {
		t.Fatal("removed seat still read")
	}
	if r, _ := b.Load(other); r == nil {
		t.Fatal("the other seat was removed too")
	}
	entries, _ := os.ReadDir(filepath.Join(b.dir))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("a temporary file was left: %s", e.Name())
		}
	}
}

// createRace has n callers, each with a box of its own on dir as a second process would hold, create the same seat
// at once, with alternate votes; it returns what each caller got and the record on disk.
func createRace(t *testing.T, dir string, n int) ([]*Record, []error, *Record) {
	t.Helper()
	got, errs := make([]*Record, n), make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		b, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		vote := VoteInvalid
		if i%2 == 1 {
			vote = VoteValid
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = b.Create(seat(), vote)
		}()
	}
	close(start)
	wg.Wait()
	b, _ := Open(dir)
	disk, err := b.Load(seat())
	if err != nil || disk == nil {
		t.Fatalf("no record on disk after the race: %v", err)
	}
	return got, errs, disk
}

// Two judges on the same directory open the same seat at once: one salt and one vote are drawn for good, and every
// caller gets the record on disk, so no seal leaves for a salt another write replaced (sealed judge review C6).
func TestCreateIsExclusiveAcrossGoroutines(t *testing.T) {
	for trial := range 30 {
		dir := t.TempDir()
		got, errs, disk := createRace(t, dir, 16)
		for i := range got {
			if errs[i] != nil || got[i] == nil || got[i].Salt != disk.Salt || got[i].Vote != disk.Vote {
				t.Fatalf("trial %d, caller %d: %+v %v, the disk holds salt %s vote %d", trial, i, got[i], errs[i], disk.Salt, disk.Vote)
			}
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Fatalf("trial %d: %d files in the box, one record expected", trial, len(entries))
		}
	}
}

// The same race between processes: the bench runs itself as children (TestCreateChild), which wait on a file
// before they create the seat, and print the salt and the vote they got.
func TestCreateIsExclusiveAcrossProcesses(t *testing.T) {
	if os.Getenv("SEALBOX_CHILD_DIR") != "" {
		t.Skip("a child of this bench")
	}
	for trial := range 5 {
		dir, gate := t.TempDir(), filepath.Join(t.TempDir(), "go")
		var cmds []*exec.Cmd
		var outs []*strings.Builder
		for i := range 4 {
			c := exec.Command(os.Args[0], "-test.run=^TestCreateChild$", "-test.count=1")
			c.Env = append(os.Environ(), "SEALBOX_CHILD_DIR="+dir, "SEALBOX_CHILD_GATE="+gate, fmt.Sprintf("SEALBOX_CHILD_VOTE=%d", 1+i%2))
			out := &strings.Builder{}
			c.Stdout, c.Stderr = out, out
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			cmds, outs = append(cmds, c), append(outs, out)
		}
		time.Sleep(300 * time.Millisecond)
		if err := os.WriteFile(gate, nil, 0600); err != nil {
			t.Fatal(err)
		}
		b, _ := Open(dir)
		for i, c := range cmds {
			if err := c.Wait(); err != nil {
				t.Fatalf("trial %d, child %d: %v\n%s", trial, i, err, outs[i])
			}
		}
		disk, err := b.Load(seat())
		if err != nil || disk == nil {
			t.Fatalf("trial %d: no record on disk: %v", trial, err)
		}
		want := fmt.Sprintf("CREATED %s %d", disk.Salt, disk.Vote)
		for i, out := range outs {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("trial %d, child %d got another record than the disk's (%s)\n%s", trial, i, want, out)
			}
		}
	}
}

// A record that vanishes between the failed link and the read of the winner (another process on the directory forgot
// the seat) is an error, never a nil record without an error, which a caller would dereference (consensus review
// R6). A dangling symbolic link holds the record's name: the link fails with "exists", the read finds nothing.
func TestCreateNeverReturnsNoRecord(t *testing.T) {
	b, _ := Open(t.TempDir())
	if err := os.Symlink(filepath.Join(b.dir, "gone.json"), b.path(seat())); err != nil {
		t.Fatal(err)
	}
	r, err := b.Create(seat(), VoteValid)
	if err == nil || r != nil {
		t.Fatalf("Create rendered %+v, %v: a record that vanished is not an error", r, err)
	}
}

func TestCreateChild(t *testing.T) {
	dir := os.Getenv("SEALBOX_CHILD_DIR")
	if dir == "" {
		t.Skip("run by TestCreateIsExclusiveAcrossProcesses")
	}
	vote := VoteInvalid
	if os.Getenv("SEALBOX_CHILD_VOTE") == "2" {
		vote = VoteValid
	}
	b, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(os.Getenv("SEALBOX_CHILD_GATE")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no gate")
		}
	}
	r, err := b.Create(seat(), vote)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("CREATED %s %d\n", r.Salt, r.Vote)
}

// The four votes a seat may seal (R226: abstentions are sealed too), each with the chain's own seal.
func TestEveryVoteIsSealedAsTheChainDoes(t *testing.T) {
	for _, v := range []int32{VoteInvalid, VoteValid, VoteAbstain, VoteAbstainAnswer} {
		r := Record{Version: 1, Seat: seat(), Vote: v, Salt: strings.Repeat("0f", 32)}
		if err := r.validate(seat()); err != nil {
			t.Fatalf("vote %d refused: %v", v, err)
		}
		want := jobstypes.SealOf("dendra-bench", "job1", "dm1abc", jobstypes.JuryKind_JURY_KIND_AUDIT, 1,
			jobstypes.VerdictVote(v), r.Salt)
		if r.Seal(1) != want || !jobstypes.VoteIsKnown(jobstypes.VerdictVote(v)) {
			t.Fatalf("vote %d: seal %s, the chain computes %s", v, r.Seal(1), want)
		}
	}
	if VoteAbstain != int32(jobstypes.VerdictVote_VERDICT_VOTE_ABSTAIN) || VoteAbstainAnswer != int32(jobstypes.VerdictVote_VERDICT_VOTE_ABSTAIN_ANSWER) {
		t.Fatal("the abstention numbers drifted from the chain's enum")
	}
}
