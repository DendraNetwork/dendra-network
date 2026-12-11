package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Review benches of the sealed judge (sealed judge review): B1 and its variants (C1), B2 and B3 (C2).

const reviewListJob = `{"job":[{"job_id":"job1","miner_id":"dm1primary","state":"open+paid+optimistic+disputed"}],"pagination":{}}`

func absentRevealRelay(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// reviewFake is the sealed fake chain with job1 under dispute. The fake simulates at the last committed height
// (sealedChain), as the real chain does.
func reviewFake(t *testing.T) *sealedFake {
	t.Helper()
	f := newSealedFake(t)
	f.set("list-job", reviewListJob)
	return f
}

// reviewPasses runs the judge's passes at the given heights.
func reviewPasses(t *testing.T, f *sealedFake, w *judgeWorker, heights ...int) {
	t.Helper()
	for _, h := range heights {
		f.set("height", h)
		if err := w.pass(); err != nil {
			t.Fatal(err)
		}
	}
}

// B1: a judge seated on the redo jury of a human dispute, whose audit jury is anchored one block later with the
// same judge on it. Driven through pass(): the first pass seals the redo seat and closes the job; the audit jury
// anchored afterwards must be seen and sealed by the running judge within its commit phase.
func TestReviewRedoFirstThenAuditJuryIsNeverSealed(t *testing.T) {
	f := reviewFake(t)
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
	dir := t.TempDir()
	f.set("height", 9)
	f.jury(true, 9, 1, 30, 40, "dm1juror", "dm1x")
	w := f.armedWorker(dir)
	w.relay = absentRevealRelay(t)
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.read("tx.log"), "seal job1 dm1juror redo 1 ") {
		t.Fatalf("setup: no redo seal\n%s", f.read("tx.log"))
	}
	// Block 10: the audit lottery anchors the audit jury (same clock in this fake), the judge seated on it.
	f.set("height", 10)
	f.set("jury-0", `{"members":["dm1juror","dm1y"],"anchored_height":"10"}`)
	f.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"round","value":"1"},{"key":"commit_end","value":"30"},{"key":"reveal_end","value":"40"}]}]}`)
	for h := 11; h <= 29; h += 3 {
		f.set("height", h)
		if err := w.pass(); err != nil {
			t.Fatal(err)
		}
	}
	audit := strings.Contains(f.read("tx.log"), "seal job1 dm1juror audit 1 ")
	t.Logf("audit seal sent by the running judge during the whole commit phase: %v", audit)
	if !audit {
		t.Errorf("defect: the judge holds an audit seat it never seals (commit phase 10..30)\n%s", f.read("tx.log"))
	}
	// Control: a restarted judge (same directory) does seal the audit jury.
	w2 := f.armedWorker(dir)
	w2.relay = w.relay
	if err := w2.pass(); err != nil {
		t.Fatal(err)
	}
	t.Logf("after a restart, audit seal sent: %v", strings.Contains(f.read("tx.log"), "seal job1 dm1juror audit 1 "))
}

// B1, audit first: the judge seats on the audit jury and seals it, then a human dispute anchors the redo jury with
// the judge on it. The running judge seals the redo seat with the verdict it sealed on the audit jury.
func TestReviewAuditFirstThenRedoJuryIsSealed(t *testing.T) {
	f := reviewFake(t)
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
	f.set("height", 9)
	f.jury(false, 9, 1, 30, 40, "dm1juror", "dm1b")
	w := f.armedWorker(t.TempDir())
	w.relay = absentRevealRelay(t)
	reviewPasses(t, f, w, 9)
	if !strings.Contains(f.read("tx.log"), "seal job1 dm1juror audit 1 ") {
		t.Fatalf("setup: no audit seal\n%s", f.read("tx.log"))
	}
	reviewPasses(t, f, w, 10, 11)
	f.jury(true, 12, 1, 30, 40, "dm1juror", "dm1z")
	reviewPasses(t, f, w, 13, 16)
	if !strings.Contains(f.read("tx.log"), "seal job1 dm1juror redo 1 ") {
		t.Fatalf("the redo seat anchored after the audit jury was never sealed\n%s", f.read("tx.log"))
	}
	box, _ := w.sealedBox()
	r, err := box.Load(w.seat("job1", sealbox.JuryRedo))
	if err != nil || r == nil || r.Vote != sealbox.VoteInvalid {
		t.Fatalf("the redo seat does not hold the audit seat's verdict: %+v %v", r, err)
	}
}

// B1, replacement round: the judge is not drawn on the audit jury, then a replacement round at the end of the first
// commit phase draws it in place of a mute seat. The running judge seals the new seat in round 2 and reveals it.
func TestReviewReplacementSeatIsSealed(t *testing.T) {
	f := reviewFake(t)
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
	f.set("height", 12)
	f.jury(false, 10, 1, 20, 30, "dm1a", "dm1mute")
	w := f.armedWorker(t.TempDir())
	w.relay = absentRevealRelay(t)
	reviewPasses(t, f, w, 12, 15, 19)
	if f.read("tx.log") != "" {
		t.Fatalf("setup: a judge not drawn sent something\n%s", f.read("tx.log"))
	}
	f.set("block-20.json", `{"height":20,"finalize_block_events":[{"type":"audit_round_opened","attributes":[
{"key":"job_id","value":"job1"},{"key":"round","value":"2"},{"key":"committee","value":"dm1a,dm1juror"},
{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`)
	f.set("jury-0", `{"members":["dm1a","dm1juror"],"anchored_height":"10"}`)
	f.clock(2, 40, 50)
	reviewPasses(t, f, w, 21, 24)
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "2 ") {
		t.Fatalf("the seat drawn in a replacement round was not sealed in round 2\n%s", f.read("tx.log"))
	}
	reviewPasses(t, f, w, 41)
	if got := f.read("revealed-job1-audit-dm1juror"); got != "invalid" {
		t.Fatalf("revealed %q\n%s", got, f.read("tx.log"))
	}
}

// B1, during a retry delay: a judge that read no jury on a job retries it later and later (judgeWorker.retry, up to
// 30 minutes, longer than a commit phase). Its seats are read again whatever that delay: a jury anchored meanwhile
// is sealed at once.
func TestReviewSeatAnchoredDuringARetryDelayIsSealed(t *testing.T) {
	f := reviewFake(t)
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
	w := f.armedWorker(t.TempDir())
	w.relay = absentRevealRelay(t)
	reviewPasses(t, f, w, 5)
	a := w.audits["job1"]
	if a == nil || a.tries != 1 || f.read("tx.log") != "" {
		t.Fatalf("setup: no jury read once: %+v\n%s", a, f.read("tx.log"))
	}
	a.tries, a.next = 6, time.Now().Add(30*time.Minute) // six reads of no jury: the retry delay is at its cap
	f.jury(false, 10, 1, 30, 40, "dm1juror", "dm1b")
	reviewPasses(t, f, w, 11)
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("a seat anchored during the retry delay waited for it\n%s", f.read("tx.log"))
	}
}

// The delay between two reads of a seat that is not definite: the retry pause, never grown, never above a minute.
func TestSealedSeatsAreReadAgainAtTheRetryPause(t *testing.T) {
	for _, k := range []struct{ pause, want time.Duration }{
		{0, 0}, {30 * time.Second, 30 * time.Second}, {time.Minute, time.Minute}, {30 * time.Minute, time.Minute},
	} {
		if got := judgeSeatRecheck(k.pause); got != k.want {
			t.Errorf("pause %v: read again after %v, want %v", k.pause, got, k.want)
		}
	}
	f := reviewFake(t)
	f.set("height", 5)
	w := f.worker(t.TempDir())
	w.options.pause = time.Minute
	a := &judgeAudit{}
	o := judgeObservation{judgeJob: sealedJobs[0], audit: a}
	now := time.Now()
	w.watchSeats(o, now)
	w.watchSeats(o, now.Add(59*time.Second))
	if n := strings.Count(f.read("calls.log"), "audit-committee"); n != 2 {
		t.Fatalf("%d seat reads within the pause, two (one per jury) expected", n)
	}
	w.watchSeats(o, now.Add(time.Minute))
	if n := strings.Count(f.read("calls.log"), "audit-committee"); n != 4 {
		t.Fatalf("%d seat reads after the pause, four expected", n)
	}
}

// B2: with the simulation at the last committed height, a reveal at latest == commit_end would be refused: the kit
// sends none then, and reveals one block later.
func TestReviewRevealAtCommitEndIsRefusedBySimulation(t *testing.T) {
	f := reviewFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(dir)
	w.send(sealedObservation(10, 0), judgeTrue, false)
	f.set("height", 20)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	first := f.read("revealed-job1-audit-dm1juror")
	sent := strings.Contains(f.read("tx.log"), "reveal ")
	f.set("height", 21)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	t.Logf("revealed at latest=20 (commit_end): %q; at latest=21: %q", first, f.read("revealed-job1-audit-dm1juror"))
	if first != "" || sent {
		t.Errorf("a reveal was sent at commit_end, where its simulation is refused (sent %v)\n%s", sent, f.read("tx.log"))
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Errorf("revealed %q at commit_end+1, want valid", got)
	}
}

// B3: a reveal phase of one block leaves no height where a client that simulates (`--gas auto`) can reveal: the
// simulation needs latest > commit_end, the delivery latest+1 <= reveal_end. No kit can reveal there, so the premise
// changes: the chain refuses such parameters (Params.Validate, validateJudges), and with two blocks the judge
// reveals under the fake chain that simulates at the last committed height.
func TestReviewRevealPhaseOfOneBlockNeverReveals(t *testing.T) {
	p := jobstypes.DefaultParams()
	p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = true, 120, 1, 1
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "verdict_reveal_blocks") {
		t.Fatalf("a reveal phase of one block is not refused for itself: %v", err)
	}
	p.VerdictRevealBlocks = 2
	if err := p.Validate(); err != nil {
		t.Fatalf("a reveal phase of two blocks is refused: %v", err)
	}
	f := reviewFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 22, "dm1juror")
	w := f.armedWorker(dir)
	w.send(sealedObservation(10, 0), judgeFalse, false)
	for h := 19; h <= 23; h++ {
		f.set("height", h)
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
	}
	got := f.read("revealed-job1-audit-dm1juror")
	t.Logf("revealed with a two-block reveal phase: %q", got)
	if got != "invalid" {
		t.Errorf("with verdict_reveal_blocks=2 the judge did not reveal\n%s", f.read("tx.log"))
	}
}

// R4 of the consensus review (all juries sealed, the mainnet's configuration): job2's sealed audit jury does not hold
// the judge in round 1; the replacement round at its commit_end (20) draws it while the engine judges job1 in one
// long call, and the whole round-2 commit phase (until 40) passes during that call. No verdict is held on job2 and
// nothing judges it before the pass ends: the seat placed then holds a retried abstention, sealed `ABSTAIN` in the last
// share of the round's commit phase, and revealed.
func TestRelReplacementSeatPlacedDuringALongJudgement(t *testing.T) {
	f, _ := redoWorld(t)
	if err := os.Remove(filepath.Join(f.state, "jury-1")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_STATUS_FILE", filepath.Join(t.TempDir(), "status.json"))
	f.set("height", 11)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	f.set("block-10.json", `{"height":10,"txs_results":null,"finalize_block_events":[
{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"committee","value":"dm1juror"},{"key":"round","value":"1"},{"key":"commit_end","value":"20"},{"key":"reveal_end","value":"30"}]},
{"type":"audit_requested","attributes":[{"key":"job_id","value":"job2"},{"key":"committee","value":"dm1a,dm1mute"},{"key":"round","value":"1"},{"key":"commit_end","value":"20"},{"key":"reveal_end","value":"30"}]}]}`)
	f.set("jury-job2-0", `{"members":["dm1a","dm1mute"],"anchored_height":"10"}`)
	jobs := []judgeJob{{id: "job1", primary: "dm1primary", disputed: true}, {id: "job2", primary: "dm1primary", disputed: true}}
	e := newSlowEngine(t, "/api/embed", true)
	w := f.slowWorker(e, t.TempDir())
	a1, a2 := &judgeAudit{}, &judgeAudit{}
	w.audits["job1"], w.audits["job2"] = a1, a2
	o1 := judgeObservation{judgeJob: jobs[0], audit: a1,
		reveal: object{"prompt": redoPrompt, "answer": redoPrimaryAnswer, "psalt": redoSalt}, readable: true}
	o2 := judgeObservation{judgeJob: jobs[1], audit: a2}
	now := time.Now()
	w.watchSeats(o1, now)
	w.watchSeats(o2, now)
	if a2.seat != "not-seated" || a2.settled[0] {
		t.Fatalf("setup: job2 %+v", a2)
	}
	a2.done = true // as pass() does for a job whose seat reads not-seated
	go func() {
		defer e.release()
		select {
		case <-e.entered:
		case <-time.After(20 * time.Second):
			t.Error("no engine call")
			return
		}
		// The round closes at 20 with job2's round 2, the judge drawn in it; the fake's one clock follows that round
		// (job1, being judged, seals nothing).
		for name, v := range map[string]string{
			"block-20.json": `{"height":20,"finalize_block_events":[{"type":"audit_round_opened","attributes":[{"key":"job_id","value":"job2"},{"key":"round","value":"2"},{"key":"committee","value":"dm1a,dm1juror"},{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`,
			"jury-job2-0":   `{"members":["dm1a","dm1juror"],"anchored_height":"10"}`,
			"round":         "2", "commit_end": "40", "reveal_end": "50",
			"height": "21",
		} {
			if err := os.WriteFile(filepath.Join(f.state, name), []byte(v), 0600); err != nil {
				t.Error(err)
			}
		}
		// The whole round-2 commit phase passes while the call runs (one block every 100 ms here). The late seal is due
		// in the last 5 blocks (35 to 39, judge_sealed.go::sealedAbstainDue), 500 ms here, and each seal runs the fake
		// dendrad, a shell script, several times: on a loaded host that took longer than the window (red once in the
		// parallel battery of 2026-11-28 on 69d6011, green 40 times alone under load), while a real block takes seconds.
		// So the last block of the window, 39, lasts until the seal is there, 20 s at most: a judge that never seals
		// late still meets 40 and 41 and fails below.
		for h := 22; h <= 41; h++ {
			time.Sleep(100 * time.Millisecond)
			if err := os.WriteFile(filepath.Join(f.state, "height"), []byte(fmt.Sprint(h)), 0600); err != nil {
				t.Error(err)
			}
			for deadline := time.Now().Add(20 * time.Second); h == 39 && f.read("seal-job2-audit-dm1juror") == "" && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
	w.judgeEach([]judgeObservation{o1}, jobs, w.judge)
	t.Logf("job2 after the judgement of job1: done=%v onAudit=%v auditAt=%d settled=%v abstainPending=%v", a2.done, a2.onAudit, a2.auditAt, a2.settled, a2.abstainPending)
	if !a2.onAudit || a2.auditAt != 10 {
		t.Fatalf("setup: the replacement seat of job2 was not read during the call\n%s", f.read("tx.log"))
	}
	if !strings.HasPrefix(f.read("seal-job2-audit-dm1juror"), "2 ") {
		t.Fatalf("R4: the replacement seat placed at 21 got no seal, not even a late abstention, before its commit_end 40\n%s", f.read("tx.log"))
	}
	if err := w.sealedDuties(jobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job2-audit-dm1juror"); got != "abstain" {
		t.Fatalf("revealed %q for a seat placed without a verdict, want abstain\n%s", got, f.read("tx.log"))
	}
}
