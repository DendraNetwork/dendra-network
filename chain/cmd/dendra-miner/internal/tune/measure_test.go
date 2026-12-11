package tune

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakeEngine is the bench's engine: the speed, the memory and the answer are functions of the setting, so a case can
// make any setting faster, bigger or wrong.
type fakeEngine struct {
	rate   func(Settings) float64 // generated tokens per second
	peak   func(Settings) uint64
	answer func(Settings, string) string
	fail   func(Settings) error
	silent bool // the engine reports no generation time
	calls  []Settings
	runs   int
}

func (f *fakeEngine) Run(s Settings, prompt string) (Sample, error) {
	f.calls = append(f.calls, s)
	f.runs++
	if f.fail != nil {
		if err := f.fail(s); err != nil {
			return Sample{}, err
		}
	}
	out := "answer to " + prompt
	if f.answer != nil {
		out = f.answer(s, prompt)
	}
	if f.silent {
		return Sample{Output: out, Tokens: 100, Words: 60, PeakMB: 8000}, nil
	}
	rate := 10.0
	if f.rate != nil {
		rate = f.rate(s)
	}
	peak := uint64(8000)
	if f.peak != nil {
		peak = f.peak(s)
	}
	return Sample{Output: out, Tokens: 100, Words: 60, Duration: time.Duration(100 / rate * float64(time.Second)), PeakMB: peak}, nil
}

func lim() Limits { return Limits{MemoryMB: 10000, Prompts: []string{"p1", "p2"}, Repeats: 2} }

func axes() Axes { return Axes{Threads: []int{4, 8, 16}, GPULayers: []int{10, 20}} }

// curve gives a generation speed that rises with the threads up to 8, the engine's defaults being 4 threads.
func curve(s Settings) float64 {
	t := s.NumThread
	if t == 0 {
		t = 4
	}
	r := 10.0
	switch {
	case t >= 16:
		r *= 1.2 // more threads than cores: a loss against 8
	case t >= 8:
		r *= 1.5
	}
	return r
}

func gpuOf(n int) *int { return &n }

func TestTuneKeepsTheBestMeasured(t *testing.T) {
	out := Tune(&fakeEngine{rate: func(s Settings) float64 {
		if s.NumThread == 16 {
			return 11 // slower than 8, so a search that keeps the last value instead of the best fails here
		}
		return curve(s)
	}}, axes(), lim())
	if out.Reason != "" {
		t.Fatalf("reason %q", out.Reason)
	}
	want := Settings{NumThread: 8}
	if !out.Best.Equal(want) {
		t.Fatalf("kept %s, want %s", out.Best, want)
	}
	if out.BaselineRate != 10 || out.BestRate < 14.9 || out.BestRate > 15.1 || out.Gain() < 49 || out.Gain() > 51 {
		t.Fatalf("baseline %.2f best %.2f gain %.1f", out.BaselineRate, out.BestRate, out.Gain())
	}
	if out.Trials[0].Verdict != VerdictBaseline || len(out.Trials) != 1+3+2 {
		t.Fatalf("trials %+v", out.Trials)
	}
	// The layers were tried with the best threads, not with the engine's own: coordinate descent keeps the best of an axis.
	last := out.Trials[len(out.Trials)-1].Settings
	if last.NumThread != 8 || last.NumGPU == nil || *last.NumGPU != 20 {
		t.Fatalf("the last trial is %s", last)
	}
}

func TestTuneRefusesASettingThatChangesAnAnswer(t *testing.T) {
	// 8 threads is the fastest and answers differently on the second prompt: it must not be kept; 4 threads is the
	// defaults' own, so the layers are searched from the defaults and the answer is the baseline's.
	f := &fakeEngine{rate: curve, answer: func(s Settings, p string) string {
		if s.NumThread == 8 && p == "p2" {
			return "a different answer"
		}
		return "answer to " + p
	}}
	out := Tune(f, axes(), lim())
	if out.Best.NumThread == 8 {
		t.Fatalf("kept a setting that changes an answer: %s", out.Best)
	}
	var seen bool
	for _, tr := range out.Trials {
		if tr.Settings.NumThread == 8 && tr.Settings.NumGPU == nil {
			seen = true
			if tr.Verdict != VerdictQuality {
				t.Fatalf("8 threads: verdict %q", tr.Verdict)
			}
		}
	}
	if !seen {
		t.Fatal("8 threads was not tried")
	}
	// 16 threads, with the same answers as the defaults, is faster than 4 and is kept.
	if out.Best.NumThread != 16 {
		t.Fatalf("kept %s", out.Best)
	}
}

func TestTuneRefusesASettingOverTheMemoryCeiling(t *testing.T) {
	f := &fakeEngine{rate: curve, peak: func(s Settings) uint64 {
		if s.NumThread == 8 {
			return 10001 // one MB over the ceiling
		}
		return 9000
	}}
	out := Tune(f, axes(), lim())
	if out.Best.NumThread != 16 {
		t.Fatalf("kept %s", out.Best)
	}
	for _, tr := range out.Trials {
		if tr.Settings.NumThread == 8 && tr.Verdict != VerdictMemory {
			t.Fatalf("8 threads: verdict %q", tr.Verdict)
		}
	}
	// A peak exactly at the ceiling is allowed.
	f = &fakeEngine{rate: curve, peak: func(Settings) uint64 { return 10000 }}
	if out := Tune(f, axes(), lim()); out.Best.NumThread != 8 {
		t.Fatalf("a peak at the ceiling was refused: %s", out.Best)
	}
}

func TestTuneDoesNotKeepNoise(t *testing.T) {
	// 2 percent is under the margin of 3: the defaults stay.
	f := &fakeEngine{rate: func(s Settings) float64 {
		if s.IsZero() {
			return 10
		}
		return 10.2
	}}
	if out := Tune(f, axes(), lim()); !out.Best.IsZero() || out.BestRate != out.BaselineRate {
		t.Fatalf("kept %s at %.2f over %.2f", out.Best, out.BestRate, out.BaselineRate)
	}
	// 3 percent is the margin: it is kept.
	f = &fakeEngine{rate: func(s Settings) float64 {
		if s.IsZero() {
			return 10
		}
		return 10.31
	}}
	if out := Tune(f, Axes{Threads: []int{8}}, lim()); out.Best.NumThread != 8 {
		t.Fatalf("a gain over the margin was dropped: %s", out.Best)
	}
	// Each step must beat the best so far by the margin, not the baseline: a second candidate 1 percent over the
	// first is noise.
	f = &fakeEngine{rate: func(s Settings) float64 {
		switch s.NumThread {
		case 8:
			return 15
		case 16:
			return 15.1
		}
		return 10
	}}
	if out := Tune(f, Axes{Threads: []int{8, 16}}, lim()); out.Best.NumThread != 8 {
		t.Fatalf("kept %s", out.Best)
	}
}

func TestTuneFallsBackToTheDefaultsOnAnyFailure(t *testing.T) {
	boom := errors.New("engine down")
	out := Tune(&fakeEngine{fail: func(Settings) error { return boom }}, axes(), lim())
	if !out.Best.IsZero() || out.Reason == "" || out.BaselineRate != 0 || len(out.Trials) != 1 {
		t.Fatalf("%+v", out)
	}
	// A candidate that fails is refused and the search goes on.
	f := &fakeEngine{rate: curve, fail: func(s Settings) error {
		if s.NumThread == 8 {
			return boom
		}
		return nil
	}}
	out = Tune(f, axes(), lim())
	if out.Best.NumThread != 16 {
		t.Fatalf("kept %s", out.Best)
	}
	// A baseline over the ceiling cannot be tuned: the card is already full.
	out = Tune(&fakeEngine{peak: func(Settings) uint64 { return 10001 }}, axes(), lim())
	if !out.Best.IsZero() || !strings.Contains(out.Reason, "ceiling") || len(out.Trials) != 1 {
		t.Fatalf("%+v", out)
	}
	// An engine that reports no speed gives no measurement.
	out = Tune(&fakeEngine{silent: true}, axes(), Limits{MemoryMB: 1, Prompts: []string{"p"}})
	if out.BaselineRate != 0 || !out.Best.IsZero() {
		t.Fatalf("%+v", out)
	}
}

func TestTuneNeedsACeilingAndPrompts(t *testing.T) {
	f := &fakeEngine{rate: curve}
	if out := Tune(f, axes(), Limits{Prompts: []string{"p"}}); !out.Best.IsZero() || out.Reason == "" || f.runs != 0 {
		t.Fatalf("a search with no ceiling ran: %+v", out)
	}
	if out := Tune(f, axes(), Limits{MemoryMB: 1}); !out.Best.IsZero() || out.Reason == "" || f.runs != 0 {
		t.Fatalf("a search with no prompt ran: %+v", out)
	}
}

func TestTuneRefusesAnEngineThatDoesNotRepeatItself(t *testing.T) {
	n := 0
	f := &fakeEngine{rate: curve, answer: func(Settings, string) string { n++; return fmt.Sprint("answer ", n) }}
	out := Tune(f, axes(), lim())
	if !out.Best.IsZero() || out.BaselineRate != 0 || !strings.Contains(out.Reason, "repeatable") {
		t.Fatalf("%+v", out)
	}
}

func TestTuneStopsAtTheTrialLimit(t *testing.T) {
	f := &fakeEngine{rate: curve}
	l := lim()
	l.MaxTrials = 3
	out := Tune(f, axes(), l)
	if len(out.Trials) != 3 || !strings.Contains(out.Reason, "limit") {
		t.Fatalf("%d trials, reason %q", len(out.Trials), out.Reason)
	}
}

func TestTuneSearchesTheOffloadAxis(t *testing.T) {
	// 20 layers on the card is the fastest and fits; 40 is faster still and over the ceiling.
	f := &fakeEngine{
		rate: func(s Settings) float64 {
			switch {
			case s.NumGPU == nil:
				return 10
			case *s.NumGPU == 20:
				return 14
			case *s.NumGPU == 40:
				return 20
			}
			return 5
		},
		peak: func(s Settings) uint64 {
			if s.NumGPU != nil && *s.NumGPU == 40 {
				return 12000
			}
			return 8000
		},
	}
	out := Tune(f, Axes{GPULayers: []int{0, 20, 40}}, lim())
	if out.Best.NumGPU == nil || *out.Best.NumGPU != 20 {
		t.Fatalf("kept %s", out.Best)
	}
	// Zero layers is a setting, not an absent one: it is sent.
	if got := (Settings{NumGPU: gpuOf(0)}).Options(); got["num_gpu"] != 0 || len(got) != 1 {
		t.Fatalf("%v", got)
	}
	if (Settings{NumGPU: gpuOf(0)}).IsZero() {
		t.Fatal("zero layers on the card read as no setting")
	}
}

func TestTuneMedianResistsOneSlowRun(t *testing.T) {
	// One run in five is slow by a factor of ten (a background task); the median ignores it, so the candidate that
	// is truly 20 percent faster is kept.
	i := 0
	f := &fakeEngine{rate: func(s Settings) float64 {
		i++
		r := 10.0
		if s.NumThread == 8 {
			r = 12
		}
		if i%5 == 0 {
			r /= 10
		}
		return r
	}}
	l := lim()
	l.Repeats = 5
	if out := Tune(f, Axes{Threads: []int{8}}, l); out.Best.NumThread != 8 {
		t.Fatalf("kept %s", out.Best)
	}
}

func TestSettingsBounds(t *testing.T) {
	for _, s := range []Settings{{NumThread: -1}, {NumThread: MaxThreads + 1},
		{NumGPU: gpuOf(-1)}, {NumGPU: gpuOf(MaxGPULayers + 1)}} {
		if s.Validate() == nil {
			t.Errorf("%+v was accepted", s)
		}
	}
	for _, s := range []Settings{{}, {NumThread: MaxThreads, NumGPU: gpuOf(MaxGPULayers)}, {NumGPU: gpuOf(0)}} {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
}

func TestDefaultAxes(t *testing.T) {
	a := DefaultAxes(16)
	if fmt.Sprint(a.Threads) != "[8 12 16]" || len(a.GPULayers) != 0 {
		t.Fatalf("%+v", a)
	}
	if a := DefaultAxes(1); fmt.Sprint(a.Threads) != "[1]" {
		t.Fatalf("one core: %+v", a)
	}
	if a := DefaultAxes(0); len(a.Threads) != 0 {
		t.Fatalf("no cores: %+v", a)
	}
}

func TestMedian(t *testing.T) {
	for _, c := range []struct {
		in   []float64
		want float64
	}{{nil, 0}, {[]float64{7}, 7}, {[]float64{3, 1, 2}, 2}, {[]float64{4, 1, 3, 2}, 2.5}, {[]float64{1, 1, 10, 10, 10}, 10}} {
		in := append([]float64(nil), c.in...)
		if got := median(c.in); got != c.want {
			t.Errorf("%v: %v, want %v", c.in, got, c.want)
		}
		if fmt.Sprint(in) != fmt.Sprint(c.in) {
			t.Errorf("the median reordered its input: %v", c.in)
		}
	}
}

// The prompt batch is not a setting: the judge counts the tokens of an answer with an embedding whose longest input
// the batch bounds, so no search, no profile and no request may carry it (engine.Tuning).
func TestTheSearchNeverTouchesThePromptBatch(t *testing.T) {
	f := &fakeEngine{rate: curve}
	out := Tune(f, Axes{Threads: DefaultAxes(16).Threads, GPULayers: []int{10, 20}}, lim())
	if len(out.Trials) == 0 {
		t.Fatal("no trial")
	}
	for _, tr := range out.Trials {
		if _, ok := tr.Settings.Options()["num_batch"]; ok || strings.Contains(tr.Settings.String(), "batch") {
			t.Fatalf("%s", tr.Settings)
		}
	}
	if _, ok := out.Best.Options()["num_batch"]; ok {
		t.Fatalf("kept %s", out.Best)
	}
}

func TestTuneStopsWhenItsTimeBudgetIsSpent(t *testing.T) {
	// Each run takes a minute of the bench's clock; the budget is five: the baseline (2 prompts x 2 repeats = 4 runs)
	// and one setting fit, the next is not started.
	clock := time.Unix(0, 0)
	f := &clockEngine{fakeEngine: fakeEngine{rate: curve}, clock: &clock}
	l := lim()
	l.TimeBudget = 5 * time.Minute
	l.Now = func() time.Time { return clock }
	out := Tune(f, Axes{Threads: []int{8, 16}}, l)
	if !strings.Contains(out.Reason, "time budget") || len(out.Trials) != 2 {
		t.Fatalf("%d trials, reason %q", len(out.Trials), out.Reason)
	}
	// What was measured before the budget ran out is a full, checked result: the first setting is kept.
	if out.Best.NumThread != 8 {
		t.Fatalf("kept %s", out.Best)
	}
}

type clockEngine struct {
	fakeEngine
	clock *time.Time
}

func (c *clockEngine) Run(s Settings, prompt string) (Sample, error) {
	*c.clock = c.clock.Add(time.Minute)
	return c.fakeEngine.Run(s, prompt)
}
