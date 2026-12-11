package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

// rotate draws n jobs; the model named stuck is refused at every opening, the others are served.
func rotate(t *testing.T, models []candidate, stuck string, n int) map[string]int {
	s := state{Day: "2026-12-03", Use: map[string]usage{}}
	picked := map[string]int{}
	for i := 0; i < n; i++ {
		now := time.Date(2026, 12, 3, 22, 0, i*10, 0, time.UTC)
		m, _ := choose(models, map[string]int{"text-24gb": 4}, &s, 168, now)
		if m == nil {
			t.Fatalf("no model chosen at draw %d: %v", i, picked)
		}
		picked[m.ID]++
		u := s.Use[m.ID]
		u.Reserved += m.Fee
		s.Use[m.ID] = u
		s.Active = &workloadobs.Job{BudgetDay: s.Day, Model: m.ID, JobID: fmt.Sprintf("p%d", i)}
		s.Pending, s.QuotaHeld, s.Reservation = s.Active.JobID, true, m.Fee
		if m.ID == stuck {
			s.finishSlot(0, true)
			s.coolModel(m.ID, now)
		} else {
			s.countQuestion()
			s.finishSlot(m.Fee, false)
			s.creditPayment(s.Day, m.Class)
		}
	}
	return picked
}

// Within one class, the model refused at every opening must not win every draw of its class either.
func TestRefusedModelRotatesWithinItsClass(t *testing.T) {
	models := []candidate{
		{ID: "a-stuck", Class: "text-24gb", Kind: "text", Fee: 2, Miners: []string{"1", "2"}},
		{ID: "b-ok", Class: "text-24gb", Kind: "text", Fee: 2, Miners: []string{"3", "4"}},
	}
	if picked := rotate(t, models, "a-stuck", 20); picked["b-ok"] < 8 {
		t.Fatalf("the served model of the class was starved: %v", picked)
	}
}

// A question counted, then refused, moves from the turns to the refusals; a refusal admitted yesterday counts nothing today.
func TestCountedThenRefusedMovesTheAttempt(t *testing.T) {
	s := state{Day: "2026-12-03", Use: map[string]usage{"m": {Reserved: 9}}}
	s.Active = &workloadobs.Job{BudgetDay: s.Day, Model: "m", JobID: "x"}
	s.Pending, s.QuotaHeld, s.Reservation = "x", true, 9
	s.countQuestion()
	if s.Questions != 1 || s.Use["m"].Turns != 1 {
		t.Fatalf("the question was not counted: %+v", s)
	}
	s.finishSlot(0, true)
	if s.Questions != 0 || s.Use["m"] != (usage{Refused: 1}) {
		t.Fatalf("the refusal did not move the attempt: questions=%d %+v", s.Questions, s.Use["m"])
	}
	s.Active = &workloadobs.Job{BudgetDay: "2026-12-02", Model: "m", JobID: "y"}
	s.Pending, s.QuotaHeld, s.Reservation = "y", true, 9
	s.finishSlot(0, true)
	if s.Use["m"] != (usage{Refused: 1}) {
		t.Fatalf("a refusal of yesterday was counted today: %+v", s.Use["m"])
	}
}

// The refusals survive a checkpoint, an older checkpoint without them reads as zero, and the bound is enforced.
func TestCheckpointCarriesRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := state{Use: map[string]usage{"m": {Turns: 2, Refused: 3}, "z": {Turns: 1}}}
	s.Day, s.Address, s.Version = "2026-12-03", "dendra1x", 5
	s.Slots = map[int]jobSlot{}
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), `"refused":3`) || strings.Contains(string(raw), `"refused":0`) {
		t.Fatalf("encoding: %s %v", raw, err)
	}
	got, err := reloadState(t, raw)
	if err != nil || got.Use["m"] != (usage{Turns: 2, Refused: 3}) {
		t.Fatalf("round trip: %v %+v", err, got.Use)
	}
	old := strings.Replace(string(raw), `,"refused":3`, "", 1)
	if got, err = reloadState(t, []byte(old)); err != nil || got.Use["m"] != (usage{Turns: 2}) {
		t.Fatalf("checkpoint written before the refusals: %v %+v", err, got.Use)
	}
	for _, bad := range []string{`,"refused":-1`, fmt.Sprintf(`,"refused":%d`, hardQuestionsPerDay+1)} {
		if _, err = reloadState(t, []byte(strings.Replace(string(raw), `,"refused":3`, bad, 1))); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

// reloadState reads a checkpoint through the same path the worker uses at start.
func reloadState(t *testing.T, raw []byte) (state, error) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return loadState(path)
}
