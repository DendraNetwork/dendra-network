package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// sealedChain is a `dendrad` that keeps one seat of one jury the way x/jobs/keeper/msg_server_verdict.go does:
// a seal only in the commit phase of the current round and once per seat, a reveal only in the reveal phase,
// under the seal's round, once, and only when the vote and salt open the seal (the seal recomputed as
// types/verdict_seal.go::SealOf, by sha256sum). A refusal fails like the simulation of `--gas auto`: exit 1, the
// chain's message on stderr. The simulation runs on the state of the last committed height H (baseapp's check
// state, measured on a real chain: sealed judge review C2) and the transaction lands at N = H+1: RevealVerdict's
// h > commit_end is checked at H, its h <= reveal_end and SealVerdict's h <= commit_end at N. The state lives in
// files under $FAKE_STATE: height, round, commit_end, reveal_end, jury-0 and jury-1 (the audit-committee answers;
// jury-<job>-0 and jury-<job>-1, when present, answer for that job alone),
// block-<h>.json (block-results-refused: the node refuses the method, as the public gate does), list-job (the
// dispute list; list-unreadable: it does not read; list-job-2: the page after the key k2, which fails once while
// list-page2-fails-once is present), seats (the JudgeSeats answer of `query jobs judge-seats`; seats-<key>: the
// answer after --start-after <key>; seats-err: what dendrad prints on a failed call; absent: the answer of a dendrad
// built before the query, which does not know the command), job-<id> (the get-job answer; job-err: a failed read;
// absent: NotFound), and the seat's seal-* and
// revealed-* files. lose-next-seal: the next seal is lost; drop-next-seal (drop-next-reveal): the next seal (reveal)
// lands but its answer does not come back; exec-fail-next-seal: the next seal is broadcast but fails in its block,
// which query tx reports with its code.
const sealedChain = `#!/bin/sh
S="$FAKE_STATE"
echo "$*" >> "$S/calls.log"
pos=""; seen=0; redo=0
for a in "$@"; do
  if [ "$seen" = 1 ]; then pos="$pos $a"; continue; fi
  [ "$a" = "--" ] && seen=1
  [ "$a" = "--redo" ] && redo=1
done
H=$(cat "$S/height")
catching=false
[ ! -e "$S/catching" ] || catching=$(cat "$S/catching")
case "$*" in *"--node tcp://127.0.0.1:1234"*) if [ -e "$S/lagging" ]; then H=11; catching=true; fi ;; esac
N=$((H + 1))
refuse() { echo "Error: rpc error: code = Unknown desc = failed to execute message; message index: 0: $1: invalid request" >&2; exit 1; }
hash() { printf '%064d' "$(wc -l < "$S/calls.log")"; }
case "$*" in
  status*) printf '{"node_info":{"network":"dendra-bench"},"sync_info":{"latest_block_height":"%s","catching_up":%s,"latest_block_time":"%s"}}\n' "$H" "$catching" "$(date -u +%FT%TZ)"; exit 0 ;;
  "query block-results "*)
    # The public gate's refusal, as the CLI prints it (rpc-gate/rpcgate.go: 403 and JSON-RPC -32601).
    [ -e "$S/block-results-refused" ] && { echo "Error: error in json rpc client, with http response metadata: (Status: 403 Forbidden, Protocol HTTP/1.1). response error: RPC error -32601 - method not allowed: block_results" >&2; exit 1; }
    # The real command prints YAML unless --output json is asked for (server/cmt_cmds.go, PrintRaw).
    case "$*" in *"--output json"*) ;; *) printf 'height: "%s"\ntxs_results: null\n' "$3"; exit 0 ;; esac
    f="$S/block-$3.json"; [ "$3" -le "$H" ] && [ -r "$f" ] && cat "$f" && exit 0
    [ "$3" -le "$H" ] && echo '{"height":'"$3"',"txs_results":null,"finalize_block_events":[]}' && exit 0
    echo "Error: height $3 must be less than or equal to the current blockchain height $H" >&2; exit 1 ;;
  "query jobs list-job"*)
    [ -e "$S/list-unreadable" ] && { echo "Error: rpc error: code = Unavailable desc = node down" >&2; exit 1; }
    f="$S/list-job"
    case "$*" in *"--page-key k2"*)
      f="$S/list-job-2"
      if [ -e "$S/list-page2-fails-once" ]; then rm "$S/list-page2-fails-once"; echo 'Error: post failed: Post "https://api.example/rpc": read: connection reset by peer' >&2; exit 1; fi ;;
    esac
    [ -r "$f" ] && cat "$f" && exit 0
    echo '{"job":[],"pagination":{}}'; exit 0 ;;
  "query jobs judge-seats"*)
    [ -r "$S/seats-err" ] && { cat "$S/seats-err" >&2; exit 1; }
    [ -r "$S/seats" ] || { echo 'Error: unknown command "judge-seats" for "dendrad query jobs"' >&2; exit 1; }
    f="$S/seats"; prev=""
    for a in "$@"; do [ "$prev" = "--start-after" ] && f="$S/seats-$a"; prev="$a"; done
    [ -r "$f" ] && cat "$f" && exit 0
    echo "Error: rpc error: code = Unknown desc = no page after this key" >&2; exit 1 ;;
  "query jobs get-job"*)
    [ -e "$S/job-err" ] && { echo "Error: rpc error: code = Unavailable desc = node down" >&2; exit 1; }
    set -- $pos; f="$S/job-$1"; [ -r "$f" ] && cat "$f" && exit 0
    echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1 ;;
  "query jobs audit-committee"*)
    set -- $pos
    case "$1" in pruned-*) echo "Error: rpc error: code = NotFound desc = unknown job" >&2; exit 1 ;; esac
    f="$S/jury-$1-$redo"; [ -r "$f" ] || f="$S/jury-$redo"; [ -r "$f" ] && cat "$f" && exit 0
    echo "Error: rpc error: code = NotFound desc = no jury" >&2; exit 1 ;;
  "query jobs get-commit"*)
    set -- $pos; f="$S/commit-$1"; [ -r "$f" ] && cat "$f" && exit 0
    echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1 ;;
  "query tx "*)
    c=0; log=""
    if [ -e "$S/exec-code" ]; then c=$(cat "$S/exec-code"); rm "$S/exec-code"; log="failed to execute message; message index: 0: out of gas"; fi
    printf '{"txhash":"%s","height":"%s","code":%s,"raw_log":"%s"}\n' "$3" "$N" "$c" "$log"; exit 0 ;;
  "tx jobs create-commit"*)
    echo "create-commit$pos" >> "$S/tx.log"
    set -- $pos; [ -e "$S/commit-$1" ] && refuse "index already set"
    printf '{"commit":{"prompt_commit":"%s","result_commit":"%s","kind":"%s"}}\n' "$2" "$3" "$4" > "$S/commit-$1"
    printf '{"txhash":"%s","code":0}\n' "$(hash)"; exit 0 ;;
  "tx jobs adjudicate-dispute"*)
    echo "adjudicate $*" >> "$S/tx.log"
    [ -e "$S/adjudicate-ok" ] || refuse "re-adjudication window has not elapsed"
    printf '{"txhash":"%s","code":0}\n' "$(hash)"; exit 0 ;;
  "tx jobs seal-verdict"*)
    set -- $pos; job=$1; miner=$2; jury=$3; round=$4; seal=$5
    echo "seal $*" >> "$S/tx.log"
    [ "$round" = "$(cat "$S/round")" ] || refuse "round $round is not the current round $(cat "$S/round")"
    [ "$N" -le "$(cat "$S/commit_end")" ] || refuse "the commit phase of this jury is over"
    f="$S/seal-$job-$jury-$miner"
    [ -e "$f" ] && refuse "this seat has already sealed its verdict"
    if [ -e "$S/lose-next-seal" ]; then rm "$S/lose-next-seal"; echo "connection reset by peer" >&2; exit 1; fi
    if [ -e "$S/exec-fail-next-seal" ]; then rm "$S/exec-fail-next-seal"; echo 5 > "$S/exec-code"; printf '{"txhash":"%s","code":0}\n' "$(hash)"; exit 0; fi
    echo "$round $seal" > "$f"
    if [ -e "$S/drop-next-seal" ]; then rm "$S/drop-next-seal"; echo "connection reset by peer" >&2; exit 1; fi
    printf '{"txhash":"%s","code":0}\n' "$(hash)"; exit 0 ;;
  "tx jobs reveal-verdict"*)
    set -- $pos; job=$1; miner=$2; jury=$3; round=$4; vote=$5; salt=$6
    echo "reveal $*" >> "$S/tx.log"
    [ "$H" -gt "$(cat "$S/commit_end")" ] && [ "$N" -le "$(cat "$S/reveal_end")" ] || refuse "outside the reveal phase of this jury"
    f="$S/seal-$job-$jury-$miner"
    [ -e "$f" ] || refuse "this seat has no seal to reveal"
    read sround sseal < "$f"
    [ "$round" = "$sround" ] || refuse "round $round is not the round $sround of this seal"
    [ -e "$S/revealed-$job-$jury-$miner" ] && refuse "this seat has already revealed its verdict"
    case "$jury" in audit) jn=1 ;; redo) jn=2 ;; *) refuse "jury" ;; esac
    case "$vote" in invalid) vn=1 ;; valid) vn=2 ;; abstain) vn=3 ;; abstain-answer) vn=4 ;; *) refuse "vote" ;; esac
    got=$(printf '%s' "dendra/verdict-seal/v1|$FAKE_CID|$job|$miner|$jn|$round|$vn|$salt" | sha256sum | cut -c1-64)
    [ "$got" = "$sseal" ] || refuse "the vote and salt do not open this seal"
    echo "$vote" > "$S/revealed-$job-$jury-$miner"
    if [ -e "$S/drop-next-reveal" ]; then rm "$S/drop-next-reveal"; echo "connection reset by peer" >&2; exit 1; fi
    printf '{"txhash":"%s","code":0}\n' "$(hash)"; exit 0 ;;
esac
echo "unexpected call: $*" >&2; exit 9
`

type sealedFake struct {
	t     *testing.T
	state string
	node  string
}

func newSealedFake(t *testing.T) *sealedFake {
	t.Helper()
	f := &sealedFake{t: t, state: t.TempDir()}
	// The CLI's children get a closed environment (chaincli.ChildEnv): the state is named in the script itself.
	fakeCLI(t, strings.NewReplacer(`"$FAKE_STATE"`, `'`+f.state+`'`, "$FAKE_CID", "dendra-bench").Replace(sealedChain))
	chaincli.Use(nil)
	t.Setenv("DENDRA_JUDGE_STATE_FILE", filepath.Join(f.state, "judge-state.json"))
	f.sealRPC()
	return f
}

// The CLI can read a new height while a bench goroutine advances it.
// Publish one complete value, including when there are concurrent writers.
func (f *sealedFake) publish(name string, v any) error {
	return publishFixture(filepath.Join(f.state, name), v)
}

func publishFixture(path string, v any) error {
	out, err := os.CreateTemp(filepath.Dir(path), ".publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = fmt.Fprint(out, v)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(out.Name(), path)
}

func (f *sealedFake) set(name string, v any) {
	f.t.Helper()
	if err := f.publish(name, v); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sealedFake) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(f.state, name))
	return strings.TrimSpace(string(b))
}

// jury anchors the jury at `anchored` with its clock, and writes the anchoring event the chain emits.
func (f *sealedFake) jury(redo bool, anchored, round, commitEnd, revealEnd int, members ...string) {
	kind, n := "audit_requested", "0"
	extra := fmt.Sprintf(`,{"key":"round","value":"%d"}`, round)
	if redo {
		kind, n, extra = "redo_committee_anchored", "1", ""
	}
	q := make([]string, len(members))
	for i, m := range members {
		q[i] = `"` + m + `"`
	}
	f.set("jury-"+n, fmt.Sprintf(`{"members":[%s],"anchored_height":"%d"}`, strings.Join(q, ","), anchored))
	f.set(fmt.Sprintf("block-%d.json", anchored), fmt.Sprintf(`{"height":%d,"txs_results":null,"finalize_block_events":[
{"type":"audit_requested","attributes":[{"key":"job_id","value":"other"},{"key":"commit_end","value":"999"},{"key":"reveal_end","value":"1999"}]},
{"type":%q,"attributes":[{"key":"job_id","value":"job1"},{"key":"committee","value":"%s"}%s,{"key":"commit_end","value":"%d"},{"key":"reveal_end","value":"%d"},{"key":"mode","value":"EndBlock"}]}]}`,
		anchored, kind, strings.Join(members, ","), extra, commitEnd, revealEnd))
	f.clock(round, commitEnd, revealEnd)
}

func (f *sealedFake) clock(round, commitEnd, revealEnd int) {
	f.set("round", round)
	f.set("commit_end", commitEnd)
	f.set("reveal_end", revealEnd)
}

func (f *sealedFake) worker(dir string) *judgeWorker {
	w := &judgeWorker{chain: chain{chaincli.Chain{ID: "dm1juror", ChainID: "dendra-bench", Backend: "test", Node: f.node}}, dir: dir,
		audits: map[string]*judgeAudit{}, ledger: newJudgeLedger("judge", "test", false)}
	f.t.Cleanup(func() { // a reading of the list may outlive its pass, not the files of the bench
		if r := w.sealed.read; r != nil {
			select {
			case <-r.done:
			case <-time.After(20 * time.Second):
			}
		}
	})
	return w
}

func (f *sealedFake) sealRPC() {
	f.t.Helper()
	f.node = judgeTestHTTP(f.t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/abci_query" { // a stray request of another program of the machine is no fault of the judge
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("path") != `"/store/jobs/key"` || q.Get("height") != f.read("height") {
			f.t.Errorf("unexpected seal query %s", r.URL)
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		key, err := hex.DecodeString(strings.TrimPrefix(q.Get("data"), "0x"))
		if err != nil || !strings.HasPrefix(string(key), string(jobstypes.VerdictSealKey)) {
			f.t.Errorf("unexpected seal key %x: %v", key, err)
			http.Error(w, "bad key", http.StatusBadRequest)
			return
		}
		codec := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
		_, seat, err := codec.Decode(key[len(jobstypes.VerdictSealKey):])
		if err != nil {
			f.t.Errorf("unreadable seat: %v", err)
			http.Error(w, "bad seat", http.StatusBadRequest)
			return
		}
		job, jury := seat.K1(), "audit"
		if base, redo := strings.CutSuffix(job, "__redo"); redo {
			job, jury = base, "redo"
		}
		height := q.Get("height")
		response := object{"height": height, "key": base64.StdEncoding.EncodeToString(key)}
		if fields := strings.Fields(f.read("seal-" + job + "-" + jury + "-" + seat.K2())); len(fields) == 2 {
			round, _ := strconv.ParseUint(fields[0], 10, 64)
			seal := jobstypes.VerdictSeal{JuryKey: seat.K1(), MinerId: seat.K2(), Round: round, Seal: fields[1], ChainId: "dendra-bench"}
			if f.read("seal-read") == "wrong-seat" {
				seal.MinerId = "dm1other"
			}
			b, _ := seal.Marshal()
			response["value"] = base64.StdEncoding.EncodeToString(b)
		}
		switch f.read("seal-read") {
		case "rpc-error":
			response["code"] = 1
		case "stale":
			response["height"] = "1"
		case "bad-value":
			response["value"] = "unreadable"
		case "wrong-key":
			response["key"] = base64.StdEncoding.EncodeToString([]byte("other"))
		case "pruned":
			delete(response, "value")
			response["log"] = "height pruned"
		}
		_ = json.NewEncoder(w).Encode(object{"result": object{"response": response}})
	})
}

func TestAnUnconfirmedSealSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		vote int32
		read string
		want string
	}{
		{"abstain answer", sealbox.VoteAbstainAnswer, "", "abstain-answer"},
		{"invalid", sealbox.VoteInvalid, "", ""},
		{"valid", sealbox.VoteValid, "", "valid"},
		{"rpc error", sealbox.VoteAbstainAnswer, "rpc-error", "abstain-answer"},
		{"stale height", sealbox.VoteAbstainAnswer, "stale", "abstain-answer"},
		{"bad value", sealbox.VoteAbstainAnswer, "bad-value", "abstain-answer"},
		{"wrong key", sealbox.VoteAbstainAnswer, "wrong-key", "abstain-answer"},
		{"pruned height", sealbox.VoteAbstainAnswer, "pruned", "abstain-answer"},
		{"wrong seat", sealbox.VoteAbstainAnswer, "wrong-seat", "abstain-answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSealedFake(t)
			f.set("height", 12)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			f.set("drop-next-seal", 1)
			dir := t.TempDir()
			w := f.armedWorker(dir)
			if _, _, err := w.sendSealedVote(sealedObservation(10, 0), tc.vote, nil); err != nil {
				t.Fatal(err)
			}
			seat := w.seat("job1", sealbox.JuryAudit)
			before, err := w.sealed.box.Load(seat)
			if err != nil || before == nil || before.Confirmed != 0 || f.read("seal-job1-audit-dm1juror") != "1 "+before.Seal(1) {
				t.Fatal("the fixture did not land an unconfirmed seal")
			}
			f.set("height", 15)
			f.set("seal-read", tc.read)
			w = f.worker(dir)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			after, err := w.sealed.box.Load(seat)
			if err != nil || after == nil || after.Vote != before.Vote || after.Salt != before.Salt {
				t.Fatal("the judge lost the vote or salt of the chain's seal")
			}
			if tc.read != "" && after.Confirmed != 0 {
				t.Fatal("the judge confirmed a seal from an unreadable answer")
			}
			if tc.read == "" && after.Confirmed != 1 {
				t.Fatal("the judge did not confirm the matching seal")
			}
			f.set("seal-read", "")
			f.set("height", 29)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != tc.want {
				t.Fatalf("revealed %q, want %q", got, tc.want)
			}
			if log := f.read("tx.log"); strings.Count(log, "seal ") != 1 || (tc.want == "" && strings.Contains(log, "reveal ")) {
				t.Fatalf("unexpected transactions\n%s", log)
			}
		})
	}
}

func TestAConflictingSealIsReportedOnceAndLeftAlone(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(t.TempDir())
	seat := w.seat("job1", sealbox.JuryAudit)
	guardKept(t, w.dir, seat, sealbox.VoteAbstainAnswer, true, false)
	f.set("seal-job1-audit-dm1juror", "1 "+strings.Repeat("a", 64))
	log := abstainLog(t, func() {
		for _, h := range []int{12, 14, 21} {
			f.set("height", h)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if !w.sealedHeld(sealedObservation(10, 0)) {
				t.Fatal("a seat with a conflicting seal was opened for judging")
			}
		}
	})
	if strings.Count(log, "the chain's seal differs from the kept vote and salt") != 1 || f.read("tx.log") != "" {
		t.Fatalf("unexpected recovery log or transactions\n%s\n%s", log, f.read("tx.log"))
	}
}

// armedWorker is worker with the divergence guard armed (DENDRA_JUDGE_DIVERGENCE_SLASH=1), under which an invalid
// vote is sealed and revealed; unarmed, none leaves (judge_invalid_guard_test.go).
func (f *sealedFake) armedWorker(dir string) *judgeWorker {
	w := f.worker(dir)
	w.config.divergenceArmed = true
	return w
}

// sealedObservation is a job whose audit seat is held (anchored at auditAt, 0: the height did not read) and
// whose redo seat is held when redoAt is not 0.
func sealedObservation(auditAt, redoAt int64) judgeObservation {
	return judgeObservation{judgeJob: judgeJob{id: "job1", primary: "dm1primary", disputed: true},
		audit: &judgeAudit{seat: "seated", onAudit: true, onRedo: redoAt != 0, auditAt: auditAt, redoAt: redoAt}}
}

var sealedJobs = []judgeJob{{id: "job1", primary: "dm1primary", disputed: true}}

// The whole life of a seat on a sealed audit jury: the verdict is sealed in the commit phase and never sent
// in the open; the judge restarts; the restarted judge, asked for another verdict, keeps the first one; it
// waits for the reveal phase and opens its seal with the vote and salt it wrote, which the chain accepts.
func TestSealedJudgeSealsRestartsAndRevealsTheSameVote(t *testing.T) {
	f := newSealedFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1a", "dm1juror", "dm1b")

	w := f.armedWorker(dir)
	o := sealedObservation(10, 0)
	w.send(o, judgeFalse, false)
	if !o.audit.done {
		t.Fatal("a sealed verdict did not close the audit for the judging loop")
	}
	if strings.Contains(f.read("tx.log"), "create-commit") {
		t.Fatalf("a verdict went in the open on a sealed jury:\n%s", f.read("tx.log"))
	}
	stored := f.read("seal-job1-audit-dm1juror")
	if !strings.HasPrefix(stored, "1 ") {
		t.Fatalf("no round-1 seal on the chain: %q\n%s", stored, f.read("tx.log"))
	}
	box, _ := sealbox.Open(filepath.Join(dir, "sealed-verdicts"))
	rec, err := box.Load(sealbox.Seat{ChainID: "dendra-bench", JobID: "job1", MinerID: "dm1juror", Jury: sealbox.JuryAudit})
	if err != nil || rec == nil {
		t.Fatalf("no record on disk after the seal: %v", err)
	}
	if want := jobstypes.SealOf("dendra-bench", "job1", "dm1juror", jobstypes.JuryKind_JURY_KIND_AUDIT, 1,
		jobstypes.VerdictVote_VERDICT_VOTE_INVALID, rec.Salt); stored != "1 "+want {
		t.Fatalf("the chain holds %q, the chain's SealOf of the record is %s", stored, want)
	}

	// Still in the commit phase: nothing is revealed early.
	f.set("height", 15)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.read("tx.log"), "reveal") {
		t.Fatal("a reveal was sent in the commit phase")
	}

	// A restart: a new process on the same directory, which judges the answer valid this time.
	w2 := f.armedWorker(dir)
	o2 := sealedObservation(10, 0)
	o2.audit.seat = ""
	if !w2.sealedHeld(o2) {
		t.Fatal("the restarted judge does not see that its verdict is fixed")
	}
	w2.send(o2, judgeTrue, false)
	// At the last height of the commit phase a reveal would land at 21, in the reveal phase, but its simulation runs
	// at 20, where the chain refuses it: none is sent.
	f.set("height", 20)
	if err := w2.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.read("tx.log"), "reveal ") {
		t.Fatalf("a reveal was sent while its simulation still runs in the commit phase\n%s", f.read("tx.log"))
	}
	f.set("height", 21) // simulated at 21, after the commit phase; it lands at 22 at the earliest
	if err := w2.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "invalid" {
		t.Fatalf("revealed %q, sealed invalid\n%s", got, f.read("tx.log"))
	}
	if n := strings.Count(f.read("tx.log"), "seal "); n != 1 {
		t.Fatalf("%d seals sent, one expected\n%s", n, f.read("tx.log"))
	}
	rec, _ = box.Load(rec.Seat)
	if rec == nil || !rec.Revealed {
		t.Fatal("the reveal is not recorded")
	}
	// Revealed: the next passes send nothing; the job leaves the dispute list and the record goes.
	before := f.read("tx.log")
	if err := w2.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if f.read("tx.log") != before {
		t.Fatal("a revealed seat sent again")
	}
	if err := w2.sealedDuties([]judgeJob{{id: "job1", disputed: false}}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := box.Load(rec.Seat); rec != nil {
		t.Fatal("the record of a resolved job was kept")
	}
}

// A seal lost on its way: the judge sends it again while the commit phase lasts. A seal that landed although
// its answer did not come back: the chain's "already sealed" confirms it, and the reveal still opens it.
func TestSealedJudgeResendsALostSealAndConfirmsALandedOne(t *testing.T) {
	for _, flag := range []string{"lose-next-seal", "drop-next-seal"} {
		t.Run(flag, func(t *testing.T) {
			f := newSealedFake(t)
			dir := t.TempDir()
			f.set("height", 10)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			f.set(flag, 1)
			w := f.worker(dir)
			w.send(sealedObservation(10, 0), judgeTrue, false)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
				t.Fatalf("no seal on the chain after a second pass\n%s", f.read("tx.log"))
			}
			f.set("height", 22)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
				t.Fatalf("revealed %q\n%s", got, f.read("tx.log"))
			}
		})
	}
}

// Replacement rounds. A seat whose round-1 seal never landed seals at round 2 and reveals at round 2. A seat
// whose round-1 seal landed unseen is kept by the chain; at round 2 the chain answers "already sealed", and the
// reveal finds the round the seal was made under. No reveal goes before the last round's commit phase is over.
func TestSealedJudgeFollowsAReplacementRound(t *testing.T) {
	for _, flag := range []string{"lose-next-seal", "drop-next-seal"} {
		t.Run(flag, func(t *testing.T) {
			f := newSealedFake(t)
			dir := t.TempDir()
			f.set("height", 10)
			f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1mute")
			f.set(flag, 1)
			w := f.armedWorker(dir)
			w.send(sealedObservation(10, 0), judgeFalse, false)
			// The round closes at 20 with a replacement round 2 (commit_end 40, reveal_end 50).
			f.set("block-20.json", `{"height":20,"finalize_block_events":[{"type":"audit_round_opened","attributes":[
{"key":"job_id","value":"job1"},{"key":"round","value":"2"},{"key":"committee","value":"dm1juror,dm1fresh"},
{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`)
			f.clock(2, 40, 50)
			f.set("height", 25)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(f.read("tx.log"), "reveal") {
				t.Fatalf("a reveal went before the last round's commit phase ended\n%s", f.read("tx.log"))
			}
			wantRound := "2 "
			if flag == "drop-next-seal" {
				wantRound = "1 "
			}
			if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), wantRound) {
				t.Fatalf("the chain holds %q, want a seal of round %s\n%s", f.read("seal-job1-audit-dm1juror"), wantRound, f.read("tx.log"))
			}
			f.set("height", 41)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != "invalid" {
				t.Fatalf("revealed %q\n%s", got, f.read("tx.log"))
			}
		})
	}
}

// A jury anchored in the open keeps the verdict in the open; a seat on a sealed redo jury seals there too, under
// its own jury, with the same vote and its own salt.
func TestOpenAuditJuryAndSealedRedoJury(t *testing.T) {
	f := newSealedFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.set("jury-0", `{"members":["dm1juror"],"anchored_height":"8"}`)
	f.set("block-8.json", `{"height":8,"txs_results":[{"code":0,"events":[{"type":"message","attributes":[{"key":"action","value":"x"}]}]}],
"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"committee","value":"dm1juror"}]}]}`)
	// The redo jury is anchored by the dispute transaction, at 9; a failed transaction's events are not read.
	f.set("jury-1", `{"members":["dm1juror"],"anchored_height":"9"}`)
	f.set("block-9.json", `{"height":9,"txs_results":[
{"code":5,"events":[{"type":"redo_committee_anchored","attributes":[{"key":"job_id","value":"job1"},{"key":"commit_end","value":"11"},{"key":"reveal_end","value":"12"}]}]},
{"code":0,"events":[{"type":"redo_committee_anchored","attributes":[{"key":"job_id","value":"job1"},{"key":"seats","value":"1"},{"key":"commit_end","value":"19"},{"key":"reveal_end","value":"29"}]}]}]}`)
	f.clock(1, 19, 29)
	w := f.worker(dir)
	o := sealedObservation(8, 9)
	w.send(o, judgeTrue, false)
	log := f.read("tx.log")
	if !strings.Contains(log, "create-commit job1__verdict__dm1juror 1 1 verdict") {
		t.Fatalf("the open audit jury did not get its verdict in the open\n%s", log)
	}
	if !strings.Contains(log, "seal job1 dm1juror redo 1 ") || strings.Contains(log, "seal job1 dm1juror audit") {
		t.Fatalf("the seals sent are not the redo jury's alone\n%s", log)
	}
	f.set("height", 19) // the redo jury's commit_end: a reveal simulated now is refused, none is sent
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.read("tx.log"), "reveal ") {
		t.Fatalf("a reveal was sent at commit_end\n%s", f.read("tx.log"))
	}
	f.set("height", 20)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-redo-dm1juror"); got != "valid" {
		t.Fatalf("redo revealed %q\n%s", got, f.read("tx.log"))
	}
}

// A seat the judge cannot place is never sealed: no anchoring event, an unreadable clock.
func TestSealedJudgeDoesNotSealAJuryItCannotPlace(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.set("jury-0", `{"members":["dm1juror"],"anchored_height":"10"}`)
	w := f.armedWorker(t.TempDir())
	o := sealedObservation(10, 0)
	w.send(o, judgeFalse, false)
	if o.audit.done || f.read("tx.log") != "" {
		t.Fatalf("a jury with no anchoring event was voted on: done=%v\n%s", o.audit.done, f.read("tx.log"))
	}
	f.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"commit_end","value":"20"},{"key":"reveal_end","value":"20"}]}]}`)
	w = f.armedWorker(t.TempDir())
	w.send(o, judgeFalse, false)
	if o.audit.done || f.read("tx.log") != "" {
		t.Fatalf("a jury with an unreadable clock was voted on\n%s", f.read("tx.log"))
	}
}

// A seat read without its anchoring height (an unreadable seat, which the judge has always tried) keeps the
// open path, as before sealed juries: the chain, not the judge, refuses a verdict in the open on a sealed jury.
// Nothing is sealed for a jury the judge cannot place, and the seat reader returns the height it reads.
func TestAnUnplacedSeatKeepsTheOpenPath(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(t.TempDir())
	o := sealedObservation(0, 0)
	w.send(o, judgeTrue, false)
	log := f.read("tx.log")
	if !strings.Contains(log, "create-commit job1__verdict__dm1juror 1 1 verdict") || strings.Contains(log, "seal ") {
		t.Fatalf("an unplaced seat did not keep the open path\n%s", log)
	}
	// The seat reader returns the anchoring height it reads. The redo jury is not anchored yet: that answer is not
	// definite, since a dispute may anchor one later with this judge on it (sealed judge review C1).
	a := &judgeAudit{}
	w.watchSeats(judgeObservation{judgeJob: sealedJobs[0], audit: a}, time.Now())
	if a.seat != "seated" || !a.onAudit || a.onRedo || a.auditAt != 10 || a.redoAt != 0 || !a.settled[0] || a.settled[1] {
		t.Fatalf("seats read as %s audit=%v redo=%v at %d/%d settled %v", a.seat, a.onAudit, a.onRedo, a.auditAt, a.redoAt, a.settled)
	}
	f.set("jury-1", `{"members":["dm1juror"],"anchored_height":"12"}`)
	w.watchSeats(judgeObservation{judgeJob: sealedJobs[0], audit: a}, time.Now())
	if !a.onRedo || a.redoAt != 12 || !a.settled[1] {
		t.Fatalf("the redo seat read as %v at %d settled %v", a.onRedo, a.redoAt, a.settled)
	}
	if st, at := w.chain.judgeSeatOn("job1", true); st != "seated" || at != 12 {
		t.Fatalf("judgeSeatOn %s %d", st, at)
	}
	f.set("jury-1", `{"members":["dm1other"],"anchored_height":"12"}`)
	if st, at := w.chain.judgeSeatOn("job1", true); st != "not-seated" || at != 12 {
		t.Fatalf("a jury that does not hold the judge read %s %d: its anchoring height places its clock", st, at)
	}
}

func TestBlockEventsAndClocks(t *testing.T) {
	d, err := parse([]byte(`{"height":7,"txs_results":[{"code":0,"events":[{"type":"redo_committee_anchored","attributes":[{"key":"job_id","value":"j"},{"key":"commit_end","value":"17"},{"key":"reveal_end","value":"27"}]}]}],
"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"j"},{"key":"round","value":"1"},{"key":"commit_end","value":"17"},{"key":"reveal_end","value":"27"}]},
{"type":"audit_round_opened","attributes":[{"key":"job_id","value":"j"},{"key":"round","value":"2"},{"key":"commit_end","value":"37"},{"key":"reveal_end","value":"47"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	evs, err := blockEventsOf(d)
	if err != nil || len(evs) != 3 {
		t.Fatalf("events %v %v", evs, err)
	}
	c, found, err := anchorClock(evs, "j", false)
	if err != nil || !found || c != (juryClock{sealed: true, round: 1, commitEnd: 17, revealEnd: 27}) {
		t.Fatalf("audit clock %+v %v %v", c, found, err)
	}
	c, found, err = anchorClock(evs, "j", true)
	if err != nil || !found || c != (juryClock{sealed: true, round: 1, commitEnd: 17, revealEnd: 27}) {
		t.Fatalf("redo clock %+v %v %v", c, found, err)
	}
	if _, found, _ := anchorClock(evs, "k", false); found {
		t.Fatal("another job's event was read")
	}
	n, found, err := nextRound(evs, "j", juryClock{sealed: true, round: 1, commitEnd: 17, revealEnd: 27})
	if err != nil || !found || n.round != 2 || n.commitEnd != 37 || n.revealEnd != 47 {
		t.Fatalf("next round %+v %v %v", n, found, err)
	}
	if _, _, err := nextRound(evs, "j", juryClock{sealed: true, round: 2, commitEnd: 37}); err == nil {
		t.Fatal("a round that does not follow was accepted")
	}
	// A redo jury has no replacement round: an anchoring event that names another round is not read as a clock.
	redo2 := blockEvent{kind: "redo_committee_anchored", attrs: map[string]string{"job_id": "j", "round": "2", "commit_end": "17", "reveal_end": "27"}}
	if _, _, err := anchorClock([]blockEvent{redo2}, "j", true); err == nil {
		t.Fatal("a redo jury anchored at round 2 was placed")
	}
	for _, bad := range []string{`"0"`, `"-3"`, `"017"`, `"x"`, `""`} {
		e := blockEvent{kind: "audit_requested", attrs: map[string]string{"job_id": "j", "commit_end": strings.Trim(bad, `"`), "reveal_end": "50"}}
		if _, _, err := anchorClock([]blockEvent{e}, "j", false); err == nil {
			t.Errorf("commit_end %s accepted", bad)
		}
	}
	open := blockEvent{kind: "audit_requested", attrs: map[string]string{"job_id": "j", "committee": "a"}}
	if c, found, err := anchorClock([]blockEvent{open}, "j", false); err != nil || !found || c.sealed {
		t.Fatalf("a jury in the open read as %+v %v %v", c, found, err)
	}
	if _, err := blockEventsOf(object{"finalize_block_events": "x"}); err == nil {
		t.Fatal("unreadable events accepted")
	}
}

func TestSealedNext(t *testing.T) {
	c := juryClock{sealed: true, round: 2, commitEnd: 20, revealEnd: 30}
	fresh := sealbox.Record{}
	sent := sealbox.Record{Rounds: []uint64{2}}
	held := sealbox.Record{Rounds: []uint64{2}, Confirmed: 2}
	final := c
	final.final = true
	cases := []struct {
		name  string
		r     sealbox.Record
		c     juryClock
		h     int64
		step  sealedStep
		round uint64
	}{
		{"seal in the commit phase", fresh, c, 10, sealedSeal, 2},
		{"resend an unconfirmed seal", sent, c, 18, sealedSeal, 2},
		{"last height of the commit phase", fresh, c, 19, sealedSeal, 2},
		{"a confirmed seal waits", held, c, 10, sealedWait, 0},
		{"commit phase over, clock not final", held, c, 21, sealedWait, 0},
		{"commit_end: the simulation would run in the commit phase", held, final, 20, sealedWait, 0},
		// A seal sent at commit_end lands at commit_end + 1, which SealVerdict refuses: none is sent or resent there.
		{"commit_end: too late for a first seal", fresh, c, 20, sealedWait, 0},
		{"commit_end: too late to resend a seal", sent, c, 20, sealedWait, 0},
		{"reveal", held, final, 21, sealedReveal, 0},
		{"reveal an unconfirmed seal", sent, final, 25, sealedReveal, 0},
		{"no seal sent: nothing to reveal", fresh, final, 25, sealedWait, 0},
		{"last height of the reveal phase", held, final, 29, sealedReveal, 0},
		{"expired", held, final, 30, sealedExpired, 0},
		{"revealed", sealbox.Record{Rounds: []uint64{2}, Confirmed: 2, Revealed: true}, final, 25, sealedDone, 0},
		{"open jury", fresh, juryClock{}, 10, sealedWait, 0},
		// A reveal phase of one block (refused by validateJudges): no height both simulates and lands in it.
		{"one block: commit_end", held, juryClock{sealed: true, round: 2, commitEnd: 20, revealEnd: 21, final: true}, 20, sealedWait, 0},
		{"one block: after it", held, juryClock{sealed: true, round: 2, commitEnd: 20, revealEnd: 21, final: true}, 21, sealedExpired, 0},
		// Two blocks: one height.
		{"two blocks", held, juryClock{sealed: true, round: 2, commitEnd: 20, revealEnd: 22, final: true}, 21, sealedReveal, 0},
	}
	for _, k := range cases {
		step, round := sealedNext(k.r, k.c, k.h)
		if step != k.step || round != k.round {
			t.Errorf("%s: step %d round %d, want %d %d", k.name, step, round, k.step, k.round)
		}
	}
}

// A job's verdict is fixed only once every seat the judge holds on it holds its record: a seat with none still
// needs the judgement, which sealedHeld would otherwise skip for good (sealed judge review C4).
func TestSealedHeldNeedsARecordOnEverySeat(t *testing.T) {
	f := newSealedFake(t)
	w := f.worker(t.TempDir())
	box, err := w.sealedBox()
	if err != nil {
		t.Fatal(err)
	}
	o := sealedObservation(10, 9)
	if w.sealedHeld(o) {
		t.Fatal("a verdict read as fixed with no record")
	}
	if _, err := box.Create(w.seat("job1", sealbox.JuryAudit), sealbox.VoteValid); err != nil {
		t.Fatal(err)
	}
	if w.sealedHeld(o) {
		t.Fatal("a verdict read as fixed with the redo seat's record missing")
	}
	if _, err := box.Create(w.seat("job1", sealbox.JuryRedo), sealbox.VoteValid); err != nil {
		t.Fatal(err)
	}
	if !w.sealedHeld(o) {
		t.Fatal("a verdict with a record on both seats read as not fixed")
	}
	if w.sealedHeld(judgeObservation{judgeJob: sealedJobs[0], audit: &judgeAudit{}}) {
		t.Fatal("a job with no seat read as fixed")
	}
}

// A seal broadcast but failed in its block (out of gas) is not taken for a seal: it is not confirmed, and the judge
// sends it again while the commit phase lasts (sealed judge review C4).
func TestSealedTxReadsTheExecutionCode(t *testing.T) {
	f := newSealedFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	f.set("exec-fail-next-seal", 1)
	w := f.worker(dir)
	w.send(sealedObservation(10, 0), judgeTrue, false)
	box, _ := sealbox.Open(filepath.Join(dir, "sealed-verdicts"))
	s := w.seat("job1", sealbox.JuryAudit)
	if r, err := box.Load(s); err != nil || r == nil || r.Confirmed != 0 || f.read("seal-job1-audit-dm1juror") != "" {
		t.Fatalf("a seal that failed in its block was confirmed: %+v %v\n%s", r, err, f.read("tx.log"))
	}
	f.set("height", 11)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if r, _ := box.Load(s); r == nil || r.Confirmed != 1 || !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the seal was not sent again: %+v\n%s", r, f.read("tx.log"))
	}
}

// A reveal that landed although its answer was lost: the chain's "already revealed" confirms it, and the judge
// sends it no more (sealed judge review C4).
func TestSealedJudgeConfirmsALandedReveal(t *testing.T) {
	f := newSealedFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(dir)
	w.send(sealedObservation(10, 0), judgeTrue, false)
	box, _ := sealbox.Open(filepath.Join(dir, "sealed-verdicts"))
	s := w.seat("job1", sealbox.JuryAudit)
	f.set("drop-next-reveal", 1)
	f.set("height", 21)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if r, _ := box.Load(s); f.read("revealed-job1-audit-dm1juror") != "valid" || r == nil || r.Revealed {
		t.Fatalf("setup: the reveal landed unseen? %+v\n%s", r, f.read("tx.log"))
	}
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if r, _ := box.Load(s); r == nil || !r.Revealed {
		t.Fatalf("a reveal the chain holds was not confirmed: %+v\n%s", r, f.read("tx.log"))
	}
	before := f.read("tx.log")
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if f.read("tx.log") != before {
		t.Fatalf("a confirmed reveal was sent again\n%s", f.read("tx.log"))
	}
}

// The records of another chain (a network renamed by an export) and of another miner on the same directory are
// neither moved nor forgotten by this judge (sealed judge review C4).
func TestSealedDutiesKeepOtherChainsAndMinersRecords(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1other") // another miner of the same machine holds a seat too
	w := f.worker(t.TempDir())
	box, err := w.sealedBox()
	if err != nil {
		t.Fatal(err)
	}
	others := []sealbox.Seat{
		{ChainID: "dendra-other", JobID: "job1", MinerID: "dm1juror", Jury: sealbox.JuryAudit},
		{ChainID: "dendra-other", JobID: "job9", MinerID: "dm1juror", Jury: sealbox.JuryAudit},
		{ChainID: "dendra-bench", JobID: "job9", MinerID: "dm1other", Jury: sealbox.JuryAudit},
		{ChainID: "dendra-bench", JobID: "job1", MinerID: "dm1other", Jury: sealbox.JuryAudit},
	}
	for _, s := range others {
		if _, err := box.Create(s, sealbox.VoteValid); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	for _, s := range others {
		if r, err := box.Load(s); err != nil || r == nil {
			t.Errorf("the record of %+v was forgotten", s)
		}
	}
	if log := f.read("tx.log"); log != "" {
		t.Fatalf("another chain's or another miner's seat was moved\n%s", log)
	}
}

// A seat the judge no longer holds (its round-1 seal lost, then replaced as mute in round 2) is neither sealed nor
// revealed again: the chain refuses a seat it does not hold (sealed judge review C4).
func TestSealedJudgeSendsNothingForASeatItNoLongerHolds(t *testing.T) {
	f := newSealedFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
	f.set("lose-next-seal", 1)
	w := f.armedWorker(dir)
	w.send(sealedObservation(10, 0), judgeFalse, false)
	f.set("block-20.json", `{"height":20,"finalize_block_events":[{"type":"audit_round_opened","attributes":[
{"key":"job_id","value":"job1"},{"key":"round","value":"2"},{"key":"committee","value":"dm1b,dm1fresh"},
{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`)
	f.set("jury-0", `{"members":["dm1b","dm1fresh"],"anchored_height":"10"}`)
	f.clock(2, 40, 50)
	before := f.read("tx.log")
	for _, h := range []int{25, 41} {
		f.set("height", h)
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
	}
	if f.read("tx.log") != before {
		t.Fatalf("a seat the judge no longer holds was moved\n%s", f.read("tx.log"))
	}
}
