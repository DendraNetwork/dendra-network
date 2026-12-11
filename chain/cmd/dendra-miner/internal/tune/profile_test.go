package tune

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func machine() Machine {
	return Machine{Cores: 16, RAMMB: 64000, Cards: []string{"GPU-a:24564", "GPU-b:24564"}, Engine: "0.34.4", Model: "text-24gb", ContextTokens: 4096}
}

func profile() Profile {
	return NewProfile(machine(), Outcome{Best: Settings{NumThread: 8}, BaselineRate: 10, BestRate: 13, BestWordsPerS: 8, PeakMB: 18000}, t0)
}

func TestMachineKeyFollowsEveryFieldAndNotTheCardOrder(t *testing.T) {
	base := machine().Key()
	swapped := machine()
	swapped.Cards = []string{"GPU-b:24564", "GPU-a:24564"}
	if swapped.Key() != base {
		t.Fatal("the order the cards were read in changed the key")
	}
	for name, m := range map[string]Machine{
		"cores":   {Cores: 12, RAMMB: 64000, Cards: machine().Cards, Engine: "0.34.4", Model: "text-24gb", ContextTokens: 4096},
		"ram":     {Cores: 16, RAMMB: 32000, Cards: machine().Cards, Engine: "0.34.4", Model: "text-24gb", ContextTokens: 4096},
		"cards":   {Cores: 16, RAMMB: 64000, Cards: []string{"GPU-a:24564"}, Engine: "0.34.4", Model: "text-24gb", ContextTokens: 4096},
		"a card":  {Cores: 16, RAMMB: 64000, Cards: []string{"GPU-a:24564", "GPU-c:24564"}, Engine: "0.34.4", Model: "text-24gb", ContextTokens: 4096},
		"engine":  {Cores: 16, RAMMB: 64000, Cards: machine().Cards, Engine: "0.34.5", Model: "text-24gb", ContextTokens: 4096},
		"model":   {Cores: 16, RAMMB: 64000, Cards: machine().Cards, Engine: "0.34.4", Model: "text-32gb", ContextTokens: 4096},
		"context": {Cores: 16, RAMMB: 64000, Cards: machine().Cards, Engine: "0.34.4", Model: "text-24gb", ContextTokens: 8192},
	} {
		if m.Key() == base {
			t.Errorf("a change of the %s kept the key", name)
		}
	}
}

func TestCheckAppliesTheProfileOnlyOnTheMachineItWasMeasuredOn(t *testing.T) {
	p := profile()
	if s, why := Check(p, machine(), t0.Add(time.Hour)); why != "" || !s.Equal(p.Settings) {
		t.Fatalf("a fresh profile on its machine: %s %q", s, why)
	}
	// Each of these gives the engine's defaults and a reason.
	moved := machine()
	moved.Engine = "0.35.0"
	bad := profile()
	bad.Version = 2
	oob := profile()
	oob.Settings.NumThread = MaxThreads + 1
	noSpeed := profile()
	noSpeed.TunedRate = 0
	for name, c := range map[string]struct {
		p  Profile
		m  Machine
		at time.Time
	}{
		"another engine":  {p, moved, t0},
		"another format":  {bad, machine(), t0},
		"a setting out":   {oob, machine(), t0},
		"no speed":        {noSpeed, machine(), t0},
		"too old":         {p, machine(), t0.Add(MaxAge + time.Second)},
		"dated in future": {p, machine(), t0.Add(-time.Second)},
	} {
		if s, why := Check(c.p, c.m, c.at); !s.IsZero() || why == "" {
			t.Errorf("%s: applied %s (%q)", name, s, why)
		}
	}
	// The age is a limit, not a point: the last second inside it still applies.
	if s, why := Check(p, machine(), t0.Add(MaxAge)); why != "" || s.IsZero() {
		t.Errorf("a profile of exactly the age limit: %s %q", s, why)
	}
}

func TestDriftIsAQuarterUnderTheMeasuredSpeed(t *testing.T) {
	p := profile() // 8 words per second
	for _, c := range []struct {
		observed float64
		drifted  bool
	}{{8, false}, {6.01, false}, {6, false}, {5.99, true}, {0, false}, {-1, false}, {20, false}} {
		if got := Drifted(p, c.observed); got != c.drifted {
			t.Errorf("observed %.2f: drifted %v", c.observed, got)
		}
	}
	p.WordsPerS = 0
	if Drifted(p, 1) {
		t.Error("a profile with no speed drifted")
	}
}

func TestStoreRoundTripAndStrictRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tuning")
	s := Store{Dir: dir}
	if _, err := s.Load("text-24gb"); !errors.Is(err, ErrNoProfile) {
		t.Fatalf("an empty store: %v", err)
	}
	p := profile()
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load("text-24gb")
	if err != nil || got.Key != p.Key || !got.Settings.Equal(p.Settings) || got.MeasuredAt != p.MeasuredAt || got.WordsPerS != p.WordsPerS {
		t.Fatalf("%+v %v", got, err)
	}
	// Another model has its own file.
	if _, err := s.Load("text-32gb"); !errors.Is(err, ErrNoProfile) {
		t.Fatalf("another model: %v", err)
	}
	// Nothing but the profile is left in the directory, and only its owner reads it.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || strings.HasPrefix(entries[0].Name(), ".") {
		t.Fatalf("the directory holds %v", entries)
	}
	if runtime.GOOS != "windows" {
		if info, _ := entries[0].Info(); info.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", info.Mode())
		}
	}
	// A profile is replaced whole.
	p.Settings = Settings{NumThread: 12}
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Load("text-24gb"); got.Settings.NumThread != 12 {
		t.Fatalf("%+v", got)
	}
	// The file is read strictly.
	path := s.path("text-24gb")
	good, _ := os.ReadFile(path)
	for name, content := range map[string]string{
		"an unknown key": strings.Replace(string(good), `"version": 1`, `"version": 1, "extra": 1`, 1),
		"a prompt batch": strings.Replace(string(good), `"num_thread"`, `"num_batch": 1024, "num_thread"`, 1),
		"trailing data":  string(good) + "{}",
		"not json":       "num_thread=8",
		"another model":  strings.Replace(string(good), `"text-24gb"`, `"text-32gb"`, 1),
		"a list":         "[]",
		"a wrong type":   strings.Replace(string(good), `"context_tokens": 4096`, `"context_tokens": "4096"`, 1),
		"truncated":      string(good[:len(good)/2]),
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Load("text-24gb"); err == nil || errors.Is(err, ErrNoProfile) {
			t.Errorf("%s was read (%v)", name, err)
		}
	}
	// A profile that is not worth keeping is not written.
	if err := s.Save(Profile{Model: "m", Settings: Settings{NumThread: -1}}); err == nil {
		t.Error("a setting out of bounds was stored")
	}
	if err := s.Save(Profile{Settings: Settings{}}); err == nil {
		t.Error("a profile with no model was stored")
	}
}

func TestProfileJSONOmitsWhatIsNotSet(t *testing.T) {
	b, _ := json.Marshal(Settings{NumThread: 8})
	if string(b) != `{"num_thread":8}` {
		t.Fatalf("%s", b)
	}
	z := 0
	b, _ = json.Marshal(Settings{NumGPU: &z})
	if string(b) != `{"num_gpu":0}` {
		t.Fatalf("%s", b)
	}
}
