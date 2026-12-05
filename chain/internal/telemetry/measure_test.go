package telemetry

import (
	"math"
	"testing"
	"time"
)

func TestInferenceWindows(t *testing.T) {
	var miner, judge Samples
	miner.Add("generation", time.Second, 8, 2*time.Second)
	miner.Add("generation", 3*time.Second, 6, time.Second)
	miner.Add("generation", 2*time.Second, 100, 0)
	judge.Add("generation", time.Second, 1, time.Second)
	m := miner.Window()
	if len(m) != 9 || math.Abs(*m[2].Value-14.0/3) > .001 || m[2].Samples != 2 || *m[1].Value != 3000 {
		t.Fatalf("miner window: %+v", m)
	}
	j := judge.Window()
	if *j[2].Value != 1 || j[2].Samples != 1 || miner.Window()[2].State != "unavailable" {
		t.Fatal("samples crossed role boundaries or survived a window")
	}
}

func TestResidentModelRates(t *testing.T) {
	var s Samples
	now := time.Now()
	s.NoteRate("one", 30, 3*time.Second, now)
	s.NoteRate("two", 80, 2*time.Second, now)
	names := []string{"one", "two", "idle"}
	rates := s.ResidentRates(names, now)
	if rates["one"] != 10 || rates["two"] != 40 || len(rates) != 2 {
		t.Fatal(rates)
	}
	if len(s.ResidentRates(names, now.Add(7*time.Hour))) != 0 {
		t.Fatal("expired rates reused")
	}
}
