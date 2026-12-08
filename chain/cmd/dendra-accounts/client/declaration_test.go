package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func TestDetachedDeclarations(t *testing.T) {
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("later_day_%t", later), func(t *testing.T) {
			w, g, dir := stepSetup(t, "1000000", `{"status":"waiting for primary answer"}`, http.StatusAccepted)
			const count, fee, openGas, gas = 500, 100, 1, 5
			const journal = "0123456789abcdef0123456789abcdef"
			w.cfg.gas, w.cfg.jobMax = gas, fee+gas*(1+workloadbudget.PricedSettlements)
			w.cfg.total, w.cfg.dayBudget, w.cfg.concurrency = 1000000, 1000000, 0
			w.cfg.declareBlocks = 120
			path := dir + "/state.json"
			at, now := w.now(), w.now()
			w.now = func() time.Time { return now }
			s := state{Version: 5, Address: testAddress, Day: at.Format(time.DateOnly),
				Detached: map[string]*workloadobs.Job{}, Use: map[string]usage{"m": {Reserved: count * (fee + openGas)}}}
			jobID := func(i int) string { return fmt.Sprintf("w%032x", (i+3)%count) }
			committed, refused, accepted := jobID(count-1), jobID(count-2), jobID(count-3)
			var rows []json.RawMessage
			addDebit := func(id, msg string, height, amount int64, code int) {
				t.Helper()
				raw, err := json.Marshal(map[string]any{
					"txhash": fmt.Sprintf("%064X", len(rows)+1), "height": strconv.FormatInt(height, 10), "timestamp": now, "code": code,
					"events": []any{map[string]any{"type": "coin_spent", "attributes": []map[string]string{
						{"key": "spender", "value": testAddress}, {"key": "amount", "value": fmt.Sprintf("%dudndr", amount)},
					}}},
					"tx": map[string]any{
						"auth_info": map[string]any{"signer_infos": []any{map[string]any{"public_key": fixtureKey, "sequence": strconv.Itoa(len(rows))}}},
						"body":      map[string]any{"messages": []any{map[string]any{"@type": msg, "creator": testAddress, "job_id": id, "fee": "100"}}},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				rows = append(rows, raw)
			}
			for i := range count {
				id, height := jobID(count-1-i), int64(40+i)
				addDebit(id, "/dendra.jobs.v1.MsgOpenJob", height, fee+openGas, 0)
				s.Detached[id] = &workloadobs.Job{JobID: id, Fee: fee, Model: "m", Journal: journal, Time: at,
					Stages: map[string]workloadobs.Stage{"open": {Height: height}, "unserved_observed": {Height: height + 120}},
					Debits: []workloadobs.Debit{{Amount: fee + openGas}},
				}
			}
			if err := saveState(path, s); err != nil {
				t.Fatal(err)
			}
			var asked []string
			var observation *workloadobs.Job
			var driver *workload
			w.put = func(_ context.Context, j *workloadobs.Job) error {
				if j.JobID == accepted {
					observation = j
				}
				return nil
			}
			head, early, refunded := int64(1000), "0", false
			missingAnchors := map[string]bool{}
			var jobReads, anchors int
			base := w.http.Transport
			w.cfg.rpc = w.cfg.rest
			w.http = workloadHTTP(roundTrip(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
				id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
				switch {
				case id == "params":
					fmt.Fprintf(out, `{"params":{"job_early_expiry_blocks":%q}}`, early)
				case id == "latest":
					fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":%q}}}`, head, now.Format(time.RFC3339))
				case strings.Contains(r.URL.Path, "/account_info/"):
					json.NewEncoder(out).Encode(map[string]any{"info": map[string]any{"address": testAddress, "sequence": strconv.Itoa(len(rows)), "pub_key": fixtureKey}})
				case id == "txs" && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):
					var first, last int64
					if _, err := fmt.Sscanf(r.URL.Query().Get("query"), "coin_spent.spender='"+testAddress+"' AND tx.height >= %d AND tx.height <= %d", &first, &last); err != nil {
						t.Fatal("unbound history query", err)
					}
					found := []json.RawMessage{}
					for _, raw := range rows {
						var row struct{ Height json.Number }
						if err := json.Unmarshal(raw, &row); err != nil {
							t.Fatal(err)
						}
						if height, _ := row.Height.Int64(); height >= first && height <= last {
							found = append(found, raw)
						}
					}
					json.NewEncoder(out).Encode(map[string]any{"total": strconv.Itoa(len(found)), "tx_responses": found[:min(100, len(found))]})
				case strings.Contains(r.URL.Path, "/job/"):
					jobReads++
					status := "open"
					if id == accepted && refunded {
						status += "+expired+refunded"
					}
					fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":%q}}`, id, testAddress, status)
				case id == "abci_query":
					anchors++
					key, _ := hex.DecodeString(strings.TrimPrefix(r.URL.Query().Get("data"), "0x"))
					job := strings.TrimPrefix(string(key), "job_answer_anchor/value/")
					if missingAnchors[job] {
						fmt.Fprint(out, `{"result":{"response":{}}}`)
						break
					}
					var value [8]byte
					binary.BigEndian.PutUint64(value[:], uint64(s.Detached[job].Stages["open"].Height-1))
					fmt.Fprintf(out, `{"result":{"response":{"height":"%d","key":%q,"value":%q}}}`, head, base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(value[:]))
				case strings.Contains(r.URL.Path, "/assigned_committee/"):
					fmt.Fprint(out, `{"members":["primary","other"]}`)
				case id == "commit":
					key, _ := base64.StdEncoding.DecodeString(r.URL.Query().Get("pagination.key"))
					if string(key) == committed+"__other" {
						fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, key)
					} else {
						fmt.Fprint(out, `{"pagination":{},"commit":[]}`)
					}
				case id == "declare":
					if r.Header.Get("X-Dendra-Gas") != strconv.Itoa(gas) || r.Header.Get("X-Dendra-Height") != strconv.FormatInt(head, 10) || r.Header.Get("X-Dendra-Journal") != journal {
						t.Fatal("detached declaration lacks a bounded authorization", r.Header)
					}
					id := r.Header.Get("X-Dendra-Job")
					if !driver.mu.TryLock() {
						t.Error("the gateway is blocking other workers from admission")
					} else {
						driver.mu.Unlock()
					}
					before, err := loadState(path)
					if err != nil || before.DetachedGas != gas || before.DetachedDeclarations[id].Height != head {
						t.Error("the declaration was sent before holding its gas durably", err)
					}
					before.debitHead = head
					if w.fundsAvailable(&before, 2000000, w.cfg.dayBudget-before.DaySpent) == "" {
						t.Error("an opening could spend the held declaration gas")
					}
					asked = append(asked, id)
					if id == refused {
						out.WriteHeader(http.StatusUnprocessableEntity)
					} else if later && id == accepted {
						return nil, errors.New("declaration response lost")
					} else {
						out.WriteHeader(http.StatusOK)
					}
				default:
					return base.RoundTrip(r)
				}
				return out.Result(), nil
			}))
			turn := func(sent bool, want ...string) state {
				t.Helper()
				jobReads, anchors = 0, 0
				driver = restartDriver(w)
				if got, err := driver.step(t.Context()); err != nil || sent != got || !slices.Equal(asked, want) {
					t.Fatalf("height %d: sent = %t, declarations = %v, want %t and %v, error = %v", head, got, asked, sent, want, err)
				}
				if jobReads > 16 || anchors > 8 {
					t.Fatalf("height %d read %d jobs and %d anchors in one turn", head, jobReads, anchors)
				}
				s, err := loadState(path)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			turn(false)
			early = "unreadable"
			turn(false)
			early = "80"
			w.cfg.concurrency = 1
			turn(true)
			if g.calls.Load() != 1 {
				t.Fatal("the opening must go first")
			}
			w.cfg.dayBudget = count * (fee + openGas)
			turn(false)
			w.cfg.dayBudget = 1000000
			w.cfg.total = count * (fee + openGas)
			turn(false)
			w.cfg.total = 1000000
			turn(false, refused)
			addDebit(refused, workloadbudget.DeclareUnserved, head+1, 3, 5)
			head += workloadbudget.DeclarationWindow
			turn(false, refused)
			head++
			if later {
				now = at.AddDate(0, 0, 1)
			}
			turn(false, refused, accepted)
			addDebit(accepted, workloadbudget.DeclareUnserved, head+1, 2, 0)
			head++
			turn(false, refused, accepted)
			refunded, early = true, "0"
			head += 20
			wantDay := int64(count*(fee+openGas) + 3 + 2 - fee)
			if later {
				wantDay = 2
			}
			for range 2 {
				got := turn(false, refused, accepted)
				if got.Spent != count*(fee+openGas)+3+2-fee || got.DaySpent != wantDay || got.Gross != count*(fee+openGas)+3+2 ||
					len(got.Refunds) != 1 || got.Detached[accepted] != nil || got.Detached[refused] == nil || got.Detached[committed] == nil {
					t.Fatalf("incorrect refund or outstanding escrow: spent = %d, day = %d, gross = %d, refunds = %v, detached = %d", got.Spent, got.DaySpent, got.Gross, got.Refunds, len(got.Detached))
				}
				if observation == nil || observation.Cost == nil || *observation.Cost != openGas+2 || len(observation.Debits) != 2 {
					t.Fatalf("refund observation is missing the declaration fee: %+v", observation)
				}
			}
			early = "80"
			for i := count - 4; i > count-12; i-- {
				missingAnchors[jobID(i)] = true
			}
			head++
			turn(false, refused, accepted)
			head++
			turn(false, refused, accepted, jobID(count-12))
		})
	}
}

// The chain allows the declaration from block 121 (anchor 40, early expiry 80), but a miner may still be
// working: the driver leaves it the time a job may keep its worker (opening at 40, 120 blocks).
func TestSlowMinerKeepsItsJobUntilTheWorkerGivesUp(t *testing.T) {
	f := setupUnservedWorker(t)
	f.early = "80"
	f.reply = func(int) int { return http.StatusServiceUnavailable }
	for _, height := range []int64{121, 130, 159, 160} {
		f.height = height
		f.turn(t, 0)
	}
	f.height = 161
	f.turn(t, 1)
}

func TestDetachedJournalWaitsForClosure(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	base := f.w.http.Transport
	var acks int
	var replaceJournal bool
	f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if replaceJournal && strings.HasSuffix(r.URL.Path, "/identity") {
			out := httptest.NewRecorder()
			fmt.Fprint(out, `{"generation":"ffffffffffffffffffffffffffffffff"}`)
			return out.Result(), nil
		}
		if strings.HasSuffix(r.URL.Path, "/ack") {
			acks++
			return httptest.NewRecorder().Result(), nil
		}
		return base.RoundTrip(r)
	})
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || acks != 0 {
		t.Fatalf("detachment acknowledged the live journal: acks=%d, error=%v", acks, err)
	}
	f.refunded, f.height, replaceJournal = true, 100100, true
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || acks != 0 {
		t.Fatalf("cleanup reached a replacement journal: acks=%d, error=%v", acks, err)
	}
	replaceJournal = false
	for range 2 {
		if _, err := restartDriver(f.w).step(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if acks != 1 {
		t.Fatalf("refund must acknowledge exactly once, got %d", acks)
	}
}

func TestOldDetachedJobWaitsForDeclarationAge(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.early = "80"
	f.reply = func(int) int { return http.StatusAccepted }
	f.w.cfg.declareBlocks = 4320
	base := f.w.http.Transport
	anchorReads := 0
	f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/abci_query" {
			anchorReads++
		}
		return base.RoundTrip(r)
	})
	f.height = 4359
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 0 || anchorReads != 0 {
		t.Fatalf("looked up the answer anchor before the opening was old enough: reads=%d, declarations=%d, error=%v", anchorReads, f.declarations, err)
	}
	f.height++
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 0 {
		t.Fatalf("declared an old detached job too early: calls=%d, error=%v", f.declarations, err)
	}
	f.height++
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 1 {
		t.Fatalf("job did not become eligible: calls=%d, error=%v", f.declarations, err)
	}
}

func TestDetachedDeclarationReloadsAndRespectsOtherWindows(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.w.cfg.declareBlocks = 4320
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.early, f.height = "80", 4364
	s, err := loadState(f.path)
	if err != nil {
		t.Fatal(err)
	}
	j := s.Detached[f.id]
	j.DebitUntil = f.height - 1
	attempt := (workloadbudget.DeclarationAttempt{}).Start(f.height)
	other := *j
	other.JobID = "wbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	s.Slots[1] = jobSlot{Active: &other, Pending: other.JobID, Reservation: other.Fee, Declaration: &attempt, DeclarationGas: 1}
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	f.reply = func(int) int {
		latest, err := loadState(f.path)
		if err != nil {
			t.Fatal(err)
		}
		latest.creditPayment(latest.Day, "concurrent")
		if err := saveState(f.path, latest); err != nil {
			t.Fatal(err)
		}
		return http.StatusAccepted
	}
	turn := func(want int) state {
		t.Helper()
		if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != want {
			t.Fatalf("height %d: declarations=%d, want %d, error=%v", f.height, f.declarations, want, err)
		}
		s, err := loadState(f.path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s = turn(0)
	delete(s.Slots, 1)
	s.Detached[f.id].DebitUntil = f.height
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	turn(0)
	s.Detached[f.id].DebitUntil = f.height - 1
	s.Late = map[string]lateAttempt{f.id: {Attempts: 1, Gas: 1, Until: f.height, Next: f.height + 2}}
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	turn(0)
	f.height++
	s = turn(1)
	if s.Paid["concurrent"] != 1 || s.DetachedDeclarations[f.id].Attempts != 0 || s.DetachedGas != 0 {
		t.Fatalf("lost the concurrent checkpoint or kept a deferred attempt: %+v", s)
	}
}

func TestDetachedDeclarationSkipsClosedJob(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.w.cfg.declareBlocks = 4320
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.early, f.height, f.jobState = "80", 4364, "open+finalized"
	f.reply = func(int) int { return http.StatusAccepted }
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 0 {
		t.Fatalf("declared a non-open job: calls=%d, error=%v", f.declarations, err)
	}
}
