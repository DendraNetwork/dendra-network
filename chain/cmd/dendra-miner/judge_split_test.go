package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

func TestJudgeResumesSplit(t *testing.T) {
	const question, answer = "Give a prime number.", "13"
	for _, tc := range []struct {
		name, step, stage string
		failure           error
		failures          int
	}{
		{"first comparison", "13|13", "judge-error", errors.New("comparison failed"), 1},
		{"second comparison", "7|13", "context-unreadable", errJudgeContextUnreadable, 1},
		{"third draw memory hold", "draw 3", "memory-guard", judgeHold{"memory-guard", "tasks are stalled on memory"}, 1},
		{"third draw context unreadable", "draw 3", "context-unreadable", errJudgeContextUnreadable, 1},
		{"third comparison engine unreadable", "17|13", "judge-engine-unread", judgeHold{"judge-engine-unread", "loaded models could not be read"}, 1},
		{"third comparison out of memory", "17|13", "judge-error", errors.New("cudaMalloc failed: out of memory"), 1},
		{"comparison retries exhausted", "7|13", "judge-error", errors.New("comparison failed"), 3},
		{"third draw retries exhausted", "draw 3", "context-unreadable", errJudgeContextUnreadable, 3},
		{"third draw context full", "draw 3", "context-full", errJudgeContextFull, 1},
		{"comparison context full", "7|13", "context-full", errJudgeContextFull, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := []string{"13", "7", "17"}
			f := harnessFake(harnessCase{question: question, answer: answer, coherent: true}, nil)
			f.fields = func(string) (object, error) {
				pc := digest([]byte(harnessSalt+"|"+question)) + ":" + answerCommitment(harnessSalt, answer)
				return object{"prompt": pc, "result": "1,0"}, nil
			}
			f.root = func(string) (string, error) { return "1,0", nil }
			f.embed = f.root
			left := tc.failures
			var calls []string
			step := func(name string) error {
				calls = append(calls, name)
				if name == tc.step && left > 0 {
					left--
					return tc.failure
				}
				return nil
			}
			draws := 0
			f.generate = func(_ string, _ *int, _ float64) (string, error) {
				if draws >= len(refs) {
					t.Fatal("references were redrawn")
				}
				if err := step([]string{"draw 1", "draw 2", "draw 3"}[draws]); err != nil {
					return "", err
				}
				draws++
				return refs[draws-1], nil
			}
			f.compare = func(_, ref, candidate string) (judgeTruth, error) {
				if err := step(ref + "|" + candidate); err != nil {
					return judgeUnknown, err
				}
				return truthOf(candidate == answer && ref != "7"), nil
			}
			cfg := defaultJudgeConfig()
			cfg.genDelay = 0
			cfg.divergenceArmed = true
			cap := 96
			var memo judgeMemo
			rev := object{"prompt": question, "answer": answer, "psalt": harnessSalt}
			wantCalls := []string{"draw 1", "draw 2", "13|7", "13|13", "7|13", "draw 3", "17|13"}
			at := slices.Index(wantCalls, tc.step)
			wantCalls = slices.Insert(wantCalls, at, slices.Repeat([]string{tc.step}, tc.failures)...)
			if tc.stage == "context-full" || tc.failures == cfg.genRetries {
				wantCalls = wantCalls[:at+tc.failures]
			}
			for attempt := 1; ; attempt++ {
				r, err := memo.revealed("job", "primary", "judge", rev, &cap, cfg, f)
				stage := r.Stage
				if err != nil {
					stage = judgeErrorStage(err)
				}
				if attempt <= tc.failures && tc.stage != "context-full" && attempt < cfg.genRetries {
					if stage != tc.stage || !judgeRetry(stage) || r.Verdict != judgeUnknown {
						t.Fatalf("attempt %d gave %v at %s, want a retry at %s", attempt, r.Verdict, stage, tc.stage)
					}
					continue
				}
				wantVerdict, wantStage := judgeTrue, "sc-diverge"
				if tc.stage == "context-full" {
					wantVerdict, wantStage = judgeUnknown, tc.stage
				} else if tc.failures == cfg.genRetries {
					wantVerdict, wantStage = judgeUnknown, "sc-diverge-unmatched"
				}
				if stage != wantStage || r.Verdict != wantVerdict || judgeRetry(stage) ||
					(wantVerdict == judgeUnknown && judgeAbstainVote(stage, r.Bound, true) != sealbox.VoteAbstain) {
					t.Fatalf("attempt %d gave %v at %s, want %v at %s", attempt, r.Verdict, stage, wantVerdict, wantStage)
				}
				break
			}
			if !slices.Equal(calls, wantCalls) {
				t.Errorf("calls %v, want %v", calls, wantCalls)
			}
		})
	}
}

func TestJudgeSplitResetsBudgetBetweenComparisons(t *testing.T) {
	cfg := defaultJudgeConfig()
	cfg.genRetries = 3
	split := judgeSplit{refs: []string{"13", "7"}}
	transient := errors.New("comparison failed")
	counts := map[string]int{}
	f := judgeCalls{split: &split, compare: func(_, ref, _ string) (judgeTruth, error) {
		counts[ref]++
		if counts[ref] < cfg.genRetries {
			return judgeUnknown, transient
		}
		return judgeTrue, nil
	}}
	for attempt := 1; attempt <= 4; attempt++ {
		if _, err := split.resume("13", "Give a prime number.", nil, cfg, f); !errors.Is(err, transient) || judgeErrorStage(err) != "judge-error" {
			t.Fatalf("attempt %d: want a retry, got %v", attempt, err)
		}
	}
	r, err := split.resume("13", "Give a prime number.", nil, cfg, f)
	if err != nil || r.Stage != "sc-diverge" || counts["13"] != 3 || counts["7"] != 3 {
		t.Fatalf("got %s, %v after %v, want sc-diverge after three calls per reference", r.Stage, err, counts)
	}
}

func TestJudgeSplitUnreadableThirdComparisonAbstains(t *testing.T) {
	split := judgeSplit{refs: []string{"13", "7", "17"}, readings: []judgeTruth{judgeTrue, judgeFalse}}
	f := judgeCalls{split: &split, compare: func(_, _, _ string) (judgeTruth, error) {
		return judgeUnknown, nil
	}}
	r, err := split.resume("13", "Give a prime number.", nil, defaultJudgeConfig(), f)
	if err != nil || r.Verdict != judgeUnknown || r.Stage != "sc-diverge-unmatched" {
		t.Fatalf("got %v at %s, %v, want a final unmatched abstention", r.Verdict, r.Stage, err)
	}
}

func TestJudgeSplitMemoBoundsEntries(t *testing.T) {
	var memo judgeMemo
	for i := 0; i <= judgeSplitMemoEntries; i++ {
		memo.keepSplit([2]string{fmt.Sprint(i), "primary"}, &judgeSplit{refs: []string{"13", "7"}}, nil)
	}
	if len(memo.splits) != judgeSplitMemoEntries || len(memo.splitOrder) != judgeSplitMemoEntries ||
		memo.splits[[2]string{"0", "primary"}] != nil {
		t.Fatalf("memo holds %d splits and %d order entries, want %d with the oldest evicted",
			len(memo.splits), len(memo.splitOrder), judgeSplitMemoEntries)
	}
}

func TestJudgeSplitMemoBoundsReferenceBytes(t *testing.T) {
	for _, extra := range []int{0, 1} {
		var memo judgeMemo
		key := [2]string{"job", "primary"}
		split := &judgeSplit{refs: []string{strings.Repeat("x", judgeSplitMemoBytes/2),
			strings.Repeat("y", judgeSplitMemoBytes/2+extra)}}
		transient := errors.New("comparison failed")
		err := memo.keepSplit(key, split, transient)
		if extra == 0 {
			if err != transient || split.stage != "" || len(split.refs) != 2 {
				t.Fatalf("at the cap: got %q with %d references, %v", split.stage, len(split.refs), err)
			}
		} else if split.stage != "sc-diverge-unmatched" || len(split.refs) != 0 || !errors.Is(err, transient) ||
			judgeErrorStage(err) != split.stage || memo.splits[key] != split {
			t.Fatalf("above the cap: got %q with %d references, %v, want a final abstention with no references",
				split.stage, len(split.refs), err)
		}
	}
}

func TestJudgeSplitMemoEvictsFinishedFirst(t *testing.T) {
	var memo judgeMemo
	for i := 0; i <= judgeSplitMemoEntries; i++ {
		split := &judgeSplit{refs: []string{"13", "7"}}
		if i == 1 || i == 2 {
			split.stage = "sc-diverge"
		}
		memo.keepSplit([2]string{fmt.Sprint(i), "primary"}, split, nil)
	}
	if memo.splits[[2]string{"0", "primary"}] == nil || memo.splits[[2]string{"1", "primary"}] != nil ||
		memo.splits[[2]string{"2", "primary"}] == nil {
		t.Fatal("want the oldest finished split evicted and the older active split kept")
	}
}

func TestJudgeSplitMemoDropsFinishedArrivalBeforeActive(t *testing.T) {
	var memo judgeMemo
	for i := 0; i < judgeSplitMemoEntries; i++ {
		memo.keepSplit([2]string{fmt.Sprint(i), "primary"}, &judgeSplit{refs: []string{"13", "7"}}, nil)
	}
	const question, answer = "Give a prime number.", "13"
	f := harnessFake(harnessCase{question: question, answer: answer, coherent: true, refs: []string{"13", "7", "13"}}, nil)
	f.fields = func(string) (object, error) {
		pc := digest([]byte(harnessSalt+"|"+question)) + ":" + answerCommitment(harnessSalt, answer)
		return object{"prompt": pc, "result": "1,0"}, nil
	}
	f.root = func(string) (string, error) { return "1,0", nil }
	f.embed = f.root
	cap := 96
	rev := object{"prompt": question, "answer": answer, "psalt": harnessSalt}
	r, err := memo.revealed("finished", "primary", "judge", rev, &cap, defaultJudgeConfig(), f)
	if err != nil || r.Verdict != judgeTrue || r.Stage != "sc-diverge" {
		t.Fatalf("got %v at %s, %v, want a valid vote after the split", r.Verdict, r.Stage, err)
	}
	if memo.splits[[2]string{"finished", "primary"}] != nil || memo.splits[[2]string{"0", "primary"}] == nil {
		t.Fatal("an arriving finished split displaced a split in progress")
	}
	if !r.Split {
		t.Fatal("the result lost the split when the memo did not retain it")
	}
}

func TestJudgeSplitRejectsChangedInput(t *testing.T) {
	const question, answer = "Give a prime number.", "13"
	key := [2]string{"job", "primary"}
	cap := 96
	split := &judgeSplit{refs: []string{"13", "7"}, input: judgeSplitInput{
		digest([]byte(question)), digest([]byte(answer)), "judge", cap,
	}}
	memo := judgeMemo{splits: map[[2]string]*judgeSplit{key: split}}
	f := judgeCalls{
		fields: func(string) (object, error) {
			pc := digest([]byte(harnessSalt+"|"+question)) + ":" + answerCommitment(harnessSalt, answer)
			return object{"prompt": pc, "result": "1,0"}, nil
		},
		root:  func(string) (string, error) { return "1,0", nil },
		embed: func(string) (string, error) { return "1,0", nil },
		compare: func(_, _, _ string) (judgeTruth, error) {
			t.Fatal("the changed cap was used to resume a comparison")
			return judgeUnknown, nil
		},
	}
	rev := object{"prompt": question, "answer": answer, "psalt": harnessSalt}
	cap++
	r, err := memo.revealed(key[0], key[1], "judge", rev, &cap, defaultJudgeConfig(), f)
	if err != nil || r.Verdict != judgeUnknown || r.Stage != "sc-diverge-unmatched" {
		t.Fatalf("got %v at %s, %v, want a final unmatched abstention", r.Verdict, r.Stage, err)
	}
}

func TestJudgeAuditAbstainsAfterSplitEviction(t *testing.T) {
	fakeCLI(t, "exit 1")
	chaincli.Use(nil)
	w := judgeWorker{dir: t.TempDir(), ledger: newJudgeLedger("judge", "test", false)}
	w.config.divergenceArmed = true
	o := sealedObservation(0, 0)
	o.audit.split = true
	log := abstainLog(t, func() { w.judgeAudit(o) })
	if !o.audit.done || !o.audit.abstainFinal || o.audit.abstainVote != sealbox.VoteAbstain ||
		!strings.Contains(log, "stage sc-diverge-unmatched") {
		t.Fatalf("want a final unmatched abstention after eviction, got %s", log)
	}
}

func TestJudgeAuditRemembersFinishedSplitWithoutMemo(t *testing.T) {
	const question, answer = "Give a prime number.", "13"
	for _, name := range []string{"evicted between audits", "full of active splits"} {
		t.Run(name, func(t *testing.T) {
			judgeRoom(t)
			pc := digest([]byte(harnessSalt+"|"+question)) + ":" + answerCommitment(harnessSalt, answer)
			commit := fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q}}`, pc, featureEmbed(answer))
			fakeCLI(t, `case "$*" in *" -- job1__dm1primary") printf '%s' '`+commit+`';; *) exit 1;; esac`)
			chaincli.Use(nil)

			// The first three draws split. A fresh judgement would draw three matching references against the answer.
			refs := []string{"13", "7", "17", "7", "7", "7"}
			readings := []string{"NO", "YES", "NO", "NO", "YES", "NO", "YES"}
			calls, draws, comparisons := 0, 0, 0
			handler := func(w http.ResponseWriter, r *http.Request) {
				calls++
				switch r.URL.Path {
				case "/api/ps":
					fmt.Fprint(w, `{"models":[{"name":"judge:latest","context_length":4096}]}`)
				case "/api/show":
					http.NotFound(w, r)
				case "/req/job1__dm1primary":
					fmt.Fprint(w, `{"max_out":96}`)
				case "/api/generate":
					var body object
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if body["raw"] == true {
						fmt.Fprint(w, `{"prompt_eval_count":1}`)
						return
					}
					fmt.Fprintf(w, `{"response":%q,"prompt_eval_count":8,"eval_count":1}`, refs[draws])
					draws++
				case "/api/chat":
					fmt.Fprintf(w, `{"message":{"content":%q},"prompt_eval_count":8}`, readings[comparisons])
					comparisons++
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			http.DefaultTransport = &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
					client, server := net.Pipe()
					go func() {
						defer server.Close()
						r, err := http.ReadRequest(bufio.NewReader(server))
						if err != nil {
							t.Error(err)
							return
						}
						reply := httptest.NewRecorder()
						handler(reply, r)
						if err := reply.Result().Write(server); err != nil {
							t.Error(err)
						}
					}()
					return client, nil
				},
			}

			const endpoint = "http://127.0.0.1"
			w := judgeWorker{dir: t.TempDir(), ledger: newJudgeLedger("judge", "test", false),
				relay: endpoint, model: "judge", chain: chain{chaincli.Chain{ID: "dm1juror", ChainID: "dendra-bench", Backend: "test"}}}
			w.config = defaultJudgeConfig()
			w.config.divergenceArmed = true
			w.config.twoStage, w.config.relevance, w.config.multiOK = false, false, false
			w.engine = judgeEngine{model: w.model, endpoint: endpoint, timeout: time.Second,
				reference: engine{Model: w.model, Endpoint: endpoint, EmbedMode: "hash"}}
			o := sealedObservation(0, 0)
			o.reveal = object{"prompt": question, "answer": answer, "psalt": harnessSalt}
			key := [2]string{o.id, o.primary}
			fillMemo := func() {
				for i := 0; i < judgeSplitMemoEntries; i++ {
					w.memo.keepSplit([2]string{fmt.Sprint(i), o.primary}, &judgeSplit{refs: []string{"13", "7"}}, nil)
				}
			}
			if name == "full of active splits" {
				fillMemo()
			}
			w.judgeAudit(o)
			if !o.audit.done || !o.audit.abstainFinal || o.audit.vote != judgeUnknown ||
				w.ledger.abstentions[judgeSplitUnmatched] != 1 || draws != 3 || comparisons != 4 {
				t.Fatalf("first audit: vote=%v, abstentions=%v, draws=%d, comparisons=%d",
					o.audit.vote, w.ledger.abstentions, draws, comparisons)
			}
			if name == "evicted between audits" {
				if w.memo.splits[key] == nil {
					t.Fatal("the first audit did not leave its finished split in the memo")
				}
				fillMemo()
			}
			if w.memo.splits[key] != nil {
				t.Fatal("the finished split is still in the memo")
			}

			// A later pass may revisit an open audit while it waits for the redo jury.
			o.audit.done = false
			before := calls
			w.judgeAudit(o)
			if !o.audit.done || !o.audit.abstainFinal || o.audit.abstainVote != sealbox.VoteAbstain ||
				o.audit.vote != judgeUnknown || w.ledger.abstentions[judgeSplitUnmatched] != 2 || calls != before {
				t.Fatalf("second audit: vote=%v, abstentions=%v, new requests=%d",
					o.audit.vote, w.ledger.abstentions, calls-before)
			}
		})
	}
}

func TestJudgeMissingAfterSplitKeepsAbstentionPending(t *testing.T) {
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
	t.Setenv("DENDRA_JUDGE_TWOSTAGE_NOREVEAL", "0")
	fakeCLI(t, "exit 1")
	chaincli.Use(nil)
	w := judgeWorker{dir: t.TempDir(), ledger: newJudgeLedger("judge", "test", false)}
	w.config.divergenceArmed = true
	o := sealedObservation(0, 0)
	o.audit.split = true
	w.missing(o, false, nil, nil)
	if o.audit.done || !o.audit.abstainPending || o.audit.abstainFinal || o.audit.abstainVote != sealbox.VoteAbstain {
		t.Fatalf("want a pending plain abstention, got done=%v pending=%v final=%v vote=%d",
			o.audit.done, o.audit.abstainPending, o.audit.abstainFinal, o.audit.abstainVote)
	}
}

func TestJudgeMissingSplitRetriesBeforeLateSeal(t *testing.T) {
	w := judgeWorker{options: judgeOptions{pause: time.Minute}, ledger: newJudgeLedger("judge", "test", false)}
	o := sealedObservation(0, 0)
	o.audit.split = true
	var elapsed time.Duration
	for attempt := 0; attempt < 6; attempt++ {
		before := time.Now()
		if attempt == 0 {
			w.retry(o.audit)
		} else {
			w.missing(o, false, nil, nil)
		}
		delay := time.Until(o.audit.next)
		if delay <= 0 || delay > time.Minute || o.audit.next.Before(before.Add(time.Minute)) {
			t.Fatalf("attempt %d: delay %s, want one minute", attempt+1, delay)
		}
		elapsed += delay
	}
	// Use the mainnet genesis commit window with a five-second block interval.
	clock := juryClock{sealed: true, commitEnd: 130, commitBlocks: 120}
	if latest := 10 + int64(elapsed/(5*time.Second)); sealedAbstainDue(clock, latest) {
		t.Fatalf("the resume is already due a late abstention at height %d", latest)
	}
}
