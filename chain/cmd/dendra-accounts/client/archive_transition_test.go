package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditFallbackSettlement(t *testing.T) {
	w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	ctx := context.Background()
	path := filepath.Join(dir, "state.json")
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	if err := os.WriteFile(archive, nil, 0600); err != nil {
		t.Fatal(err)
	}
	handler := gw.srv.handler
	var receipt []byte
	// Keep the pre-dispatch reservation and make its path unavailable after the paid reply.
	gw.srv.handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/workload/chat/completions" {
			handler.ServeHTTP(rw, r)
			return
		}
		recorded := httptest.NewRecorder()
		handler.ServeHTTP(recorded, r)
		receipt = recorded.Body.Bytes()
		if err := os.Rename(path, path+".reserved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		rw.WriteHeader(recorded.Code)
		rw.Write(receipt)
	})
	if sent, err := w.step(ctx); !sent || err == nil {
		t.Fatal("expected failure after one reply", err)
	}
	gw.srv.handler = handler
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".reserved", path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(archive)
	var line answerLine
	if err != nil || json.Unmarshal(raw, &line) != nil || line.JobID == "" || line.JobID != gw.jobID.Load() || line.Occurrence != line.JobID {
		t.Fatal("missing fallback reply", err)
	}
	if line.Answer != "The capital is paris." || line.CostUdnr == nil || *line.CostUdnr != 1234 {
		t.Fatal("fallback lost the answer or the gateway-reported cost", line)
	}
	reserved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := loadState(path)
	// The question is held against the daily quota until its outcome is checkpointed, then counted once.
	if err != nil || before.Pending != line.Occurrence || before.Questions != 0 || !before.QuotaHeld || !before.AwaitingReply || before.Reservation != 100 {
		t.Fatal("the occurrence and funds were not reserved before the gateway replied", before, err)
	}
	if err := recoverArchive(dir, nil); err != nil {
		t.Fatalf("fallback job was not attached to its reservation: %v", err)
	}
	s, err := loadState(path)
	// The archive cannot tell a refused opening, so the quota stays held until the private outcome is known.
	if err != nil || s.Pending != line.JobID || s.Questions != 0 || !s.QuotaHeld || s.Next != before.Next || s.Spent != 0 || s.Reservation != before.Reservation {
		t.Fatalf("fallback job was not attached to its reservation: %+v, %v", s, err)
	}
	if s.AwaitingReply || s.Active == nil || s.Active.Answer == nil || *s.Active.Answer != line.Answer || s.Active.GatewayReceipt {
		t.Fatal("local recovery must restore the answer and still require the private receipt", s.Active)
	}
	if err := recoverArchive(dir, nil); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(ctx); sent || err != nil {
		t.Fatal("unindexed job was released", err)
	}
	foreign := false
	installSettlementHistory(t, w, &foreign)
	w.cfg.dayBudget = 100
	if sent, err := w.step(ctx); sent || err != nil {
		t.Fatal("unexpected question or invalid receipt", err)
	}
	s, err = loadState(path)
	if err != nil || s.Pending != line.JobID || s.Reservation != before.Reservation || gw.calls.Load() != 1 {
		t.Fatal("released the reservation without the private journal receipt", s, err)
	}
	gw.srv.handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/workload/reconcile" && r.Header.Get("X-Dendra-Job") == line.JobID && r.Header.Get("X-Dendra-Journal") == before.Journal {
			rw.Write(receipt)
			return
		}
		handler.ServeHTTP(rw, r)
	})
	if sent, err := w.step(ctx); sent || err != nil {
		t.Fatal("unexpected question or invalid receipt", err)
	}
	s, err = loadState(path)
	if err != nil || s.Pending != "" || s.Spent != 100 || s.DaySpent != 100 || s.Questions != 1 || gw.calls.Load() != 1 {
		t.Fatal("indexed payment did not reconcile exactly once", s, err)
	}
	if after, err := os.ReadFile(archive); err != nil || !bytes.Equal(raw, after) {
		t.Fatal("fallback reply changed", err)
	}
	checkAmbiguousArchive(t, dir, archive, line, raw, reserved)
}

func checkAmbiguousArchive(t *testing.T, dir, archive string, line answerLine, raw, reserved []byte) {
	t.Helper()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, reserved, 0600); err != nil {
		t.Fatal(err)
	}
	foreignJob := bytes.Replace(raw, []byte(`"job_id":"`+line.JobID+`"`), []byte(`"job_id":"another-job"`), 1)
	for _, evidence := range [][]byte{
		nil, raw[:len(raw)/2], bytes.Replace(raw, []byte(line.Occurrence), []byte("different"), 1),
		bytes.Repeat(raw, 2), bytes.Join([][]byte{raw, foreignJob}, nil),
	} {
		if err := os.WriteFile(archive, evidence, 0600); err != nil {
			t.Fatal(err)
		}
		if err := recoverArchive(dir, nil); err == nil {
			t.Fatal("missing or ambiguous evidence attached a job")
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, reserved) {
			t.Fatal("inconclusive recovery changed the reservation", err)
		}
	}
	detached := bytes.Replace(reserved, []byte(`"pending":"`+line.JobID+`"`), []byte(`"pending":""`), 1)
	if err := os.WriteFile(path, detached, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(path); err == nil {
		t.Fatal("orphaned reservation occurrence accepted as an idle budget")
	}
}

func TestAuditOriginalOnLegacyVolume(t *testing.T) {
	w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	// Bytes from the historical saveState and record writers at 47c4e19.
	stateBytes := []byte(`{"day":"2026-12-01","day_start_udndr":10000,"day_carried_udndr":0,"spent_udndr":1000,"last_udndr":9000,"questions":1,"next":1}`)
	original := []byte(`{"time":"2026-12-01T01:00:00Z","id":"p1","answer":"yes","expect":"yes","match":true,"job_id":"job-1"}` + "\n")
	backup := filepath.Join(dir, "original.json")
	if err := os.WriteFile(backup, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, stateBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverArchive(dir, nil); err == nil {
		t.Fatal("historical state requires an explicit original")
	}
	for i := 0; i < 2; i++ {
		if err := recoverArchive(dir, []string{backup}); err != nil {
			t.Fatalf("historical original import failed: %v", err)
		}
	}
	if sent, err := w.step(context.Background()); err == nil || sent || gw.calls.Load() != 0 {
		t.Fatal("legacy budget permitted a paying step", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(stateBytes, after) {
		t.Fatal("historical budget changed", err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "answers-2026-12-01.jsonl")); err != nil || !bytes.Equal(raw, original) {
		t.Fatal("expected one original reply", err)
	}
	for _, malformed := range [][]byte{
		bytes.Replace(stateBytes, []byte(`"last_udndr":9000`), []byte(`"last_udndr":null`), 1),
		bytes.Replace(stateBytes, []byte("9000"), []byte("-1"), 1),
		bytes.Replace(stateBytes, []byte(`"day"`), []byte(`"version":2,"day"`), 1),
		[]byte(`{"day":"2026-12-01"}`),
	} {
		if err := os.WriteFile(path, malformed, 0600); err != nil {
			t.Fatal(err)
		}
		if err := recoverArchive(dir, []string{backup}); err == nil {
			t.Fatal("malformed budget accepted for historical import")
		}
	}
}

func TestAuditMidnightArchiveFragment(t *testing.T) {
	line := answerLine{Time: "2026-11-30T23:59:59Z", ID: "p", Answer: "yes", Expect: "yes", Match: true, JobID: "j-old", MinerID: "m"}
	raw, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	full := append(raw, '\n')
	identified := raw[:bytes.Index(raw, []byte(`,"miner_id"`))]
	for _, tc := range []struct {
		name           string
		tail, previous []byte
		repair         bool
	}{
		{"identified", identified, nil, true},
		{"missing newline", raw, nil, true},
		{"half row", raw[:len(raw)/2], nil, false},
		{"foreign", []byte(`{"time":"2025`), nil, false},
		{"two candidates", identified, identified, false},
		{"already complete", identified, full, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
			backup := filepath.Join(dir, "original.json")
			old := filepath.Join(dir, "answers-2026-11-30.jsonl")
			next := filepath.Join(dir, "answers-2026-12-01.jsonl")
			if err := os.WriteFile(backup, full, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.previous != nil {
				if err := os.WriteFile(old, tc.previous, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(next, tc.tail, 0600); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				err := recoverArchive(dir, []string{backup})
				if tc.repair && err != nil {
					t.Fatal(err)
				}
				if !tc.repair && (err == nil || !strings.Contains(err.Error(), filepath.Base(next))) {
					t.Fatalf("ambiguous tail was not reported with its filename: %v", err)
				}
			}
			want := tc.tail
			if tc.repair {
				want = full
			}
			if got, err := os.ReadFile(next); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("next day's archive still torn or changed: %q, %v", got, err)
			}
			got, err := os.ReadFile(old)
			if tc.previous == nil && !os.IsNotExist(err) || tc.previous != nil && (err != nil || !bytes.Equal(got, tc.previous)) {
				t.Fatal("import changed the previous day's archive")
			}
			if tc.repair {
				if sent, err := w.step(context.Background()); !sent || err != nil || gw.calls.Load() != 1 {
					t.Fatal("next answer could not be archived", err)
				}
			}
		})
	}
}

func TestAuditPaidReplyBehindFragment(t *testing.T) {
	w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	ctx := context.Background()
	path := filepath.Join(dir, "state.json")
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	backup := filepath.Join(dir, "original.json")
	raw := []byte(`{"time":"2026-11-30T23:59:59Z","id":"p","answer":"yes","expect":"yes","match":true,"job_id":"j-1","miner_id":"m"}`)
	tail := raw[:bytes.Index(raw, []byte(`,"miner_id"`))]
	if err := os.WriteFile(archive, tail, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Day, s.Pending, s.Questions = "2026-11-30", "j-1", 1
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(ctx); sent || err != nil || gw.calls.Load() != 0 {
		t.Fatal("unindexed payment allowed a POST", err)
	}
	foreign := false
	installSettlementHistory(t, w, &foreign)
	if sent, err := w.step(ctx); !sent || err == nil || gw.calls.Load() != 1 {
		t.Fatal("expected one paid reply behind the fragment", err)
	}
	s, err = loadState(path)
	if err != nil || s.Unarchived == nil || s.Pending == "" || s.Pending == "j-1" || s.Pending != gw.jobID.Load() || s.Reservation != 100 || s.Spent != 100 {
		t.Fatal("missing paid reply or reservation", s, err)
	}
	pending, err := json.Marshal(s.Unarchived)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, bytes.Replace(raw, []byte(`"yes"`), []byte(`"no"`), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverArchive(dir, []string{backup}); err == nil {
		t.Fatal("conflicting prefix was accepted")
	}
	if got, err := os.ReadFile(archive); err != nil || !bytes.Equal(got, tail) {
		t.Fatal("conflicting original changed the fragment", err)
	}
	if err := os.WriteFile(backup, raw, 0600); err != nil {
		t.Fatal(err)
	}
	want := bytes.Join([][]byte{raw, pending, nil}, []byte{'\n'})
	for i := 0; i < 2; i++ {
		if err := recoverArchive(dir, []string{backup}); err != nil {
			t.Fatalf("original could not unblock the paid reply: %v", err)
		}
		if got, err := os.ReadFile(archive); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("unexpected archived replies: %s, %v", got, err)
		}
		s, err = loadState(path)
		if err != nil || s.Unarchived != nil || s.Pending == "" || s.Pending == "j-1" || s.Pending != gw.jobID.Load() || s.Reservation != 100 || s.Spent != 100 || s.DaySpent != 100 || s.Questions != 1 {
			t.Fatal("recovery changed the payment or question count", s, err)
		}
	}
	if sent, err := w.step(ctx); sent || err != nil || gw.calls.Load() != 1 {
		t.Fatal("unexpected POST or error after repair", err)
	}
}
