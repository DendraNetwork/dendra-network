package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestAuditAnswerWriteFailure(t *testing.T) {
	w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	if err := os.Mkdir(filepath.Join(dir, "answers-2026-12-01.jsonl"), 0700); err != nil {
		t.Fatal(err)
	}
	sent, err := w.step(context.Background())
	if gw.calls.Load() != 1 {
		t.Fatal("expected exactly one fixture response")
	}
	if !sent || err == nil {
		t.Fatalf("answer archive failed but step returned sent=%v err=%v", sent, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Workers map[int]struct {
			Unarchived *answerLine `json:"unarchived_answer"`
		} `json:"workers"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil || saved.Workers[0].Unarchived == nil || saved.Workers[0].Unarchived.Answer != "The capital is paris." {
		t.Fatal("the completed answer is missing from the recovery checkpoint")
	}
	if sent, _ := w.step(context.Background()); sent || gw.calls.Load() != 1 {
		t.Fatal("retried a question whose answer already exists")
	}
}

func TestArchiveRecoveryAfterRestart(t *testing.T) {
	w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	statePath := filepath.Join(dir, "state.json")
	if err := os.Mkdir(archive, 0700); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(context.Background()); !sent || err == nil {
		t.Fatal("expected an archive failure", err)
	}
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(statePath)
	if err != nil || s.Unarchived == nil || s.Unarchived.Occurrence == "" {
		t.Fatal("missing reply and occurrence", err)
	}
	raw, err := json.Marshal(s.Unarchived)
	if err != nil {
		t.Fatal(err)
	}
	// A crash can leave none, some, or all of the line on disk before the checkpoint clears.
	want := s
	want.Unarchived = nil
	if want.Pending == "" || want.Pending != gw.jobID.Load() || want.Questions != 1 || s.Unarchived.Occurrence != want.Pending {
		t.Fatal("reply does not identify the paid reservation", s)
	}
	for _, length := range []int{0, len(raw) / 2, len(raw), len(raw) + 1} {
		full := append(raw, '\n')
		if err := os.WriteFile(archive, full[:length], 0600); err != nil {
			t.Fatal(err)
		}
		if err := saveState(statePath, s); err != nil {
			t.Fatal(err)
		}
		w.now = func() time.Time { return time.Date(2026, 12, 2, 0, 0, 1, 0, time.UTC) }
		if sent, err := w.step(context.Background()); sent || err != nil || gw.calls.Load() != 1 {
			t.Fatal("recovery sent another question or failed", err)
		}
		if err := recoverArchive(dir, nil); err != nil {
			t.Fatal(err)
		}
		actual, err := os.ReadFile(archive)
		if err != nil || !bytes.Equal(actual, full) {
			t.Fatal("expected one complete line in the original day's archive", err)
		}
		next, err := loadState(statePath)
		if err != nil || !reflect.DeepEqual(next, want) {
			t.Fatal("recovery changed the reservation or left the reply pending", err)
		}
	}
}

func TestRestoreOriginalLegacyReply(t *testing.T) {
	_, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "original.json")
	line := []byte(`{"time":"2026-11-30T23:59:59Z","id":"p","expect":"yes","answer":"yes","match":true,"job_id":"j-old"}`)
	if err := os.WriteFile(path, line, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := recoverArchive(dir, []string{path}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "answers-2026-11-30.jsonl"))
	if err != nil || bytes.Count(raw, []byte("\n")) != 1 || !bytes.Contains(raw, []byte("j-old")) || gw.calls.Load() != 0 {
		t.Fatal("legacy recovery did not restore exactly one local answer", err)
	}
	// Older clients dated the file when the gateway returned. The line itself
	// can belong to the previous day when the request crossed midnight.
	oldDay := filepath.Join(dir, "answers-2026-11-30.jsonl")
	if err := os.Rename(oldDay, filepath.Join(dir, "answers-2026-12-01.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := recoverArchive(dir, []string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldDay); !os.IsNotExist(err) {
		t.Fatal("restored a job already archived the next day", err)
	}

}

func TestMissingLegacyAnswerNeedsOriginal(t *testing.T) {
	_, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Pending = "lost-job"
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	if err := recoverArchive(dir, nil); err == nil {
		t.Fatal("missing original was reported as archived")
	}
	after, err := loadState(path)
	if err != nil || after.Pending != s.Pending || gw.calls.Load() != 0 {
		t.Fatal("restoration changed the pending job", err)
	}
}

func TestPaidPromptIsNotReplayedOnRedirect(t *testing.T) {
	w, gw, dir := stepSetup(t, "10000", goodAnswer, 200)
	handler := gw.srv.handler
	var submitted string
	gw.srv.handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/workload/identity":
			handler.ServeHTTP(rw, r)
		case "/internal/workload/chat/completions":
			submitted = r.Header.Get("X-Dendra-Job")
			gw.calls.Add(1)
			http.Redirect(rw, r, "/again", http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected request after redirect: %s", r.URL.Path)
		}
	})
	if sent, err := w.step(context.Background()); !sent || err != nil || gw.calls.Load() != 1 {
		t.Fatal("expected exactly one paid submission", err)
	}
	s, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil || submitted == "" || s.Pending != submitted || s.Questions != 1 || s.Reservation != 100 || !s.AwaitingReply || s.Active == nil || s.Active.GatewayReceipt {
		t.Fatal("redirect lost its reservation", err)
	}
}
