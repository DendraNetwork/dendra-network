package tune

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Sample is one generation under one setting, as the engine reported it.
type Sample struct {
	Output   string        // the answer's text, compared byte for byte with the baseline's
	Tokens   int           // tokens generated
	Words    int           // words of the answer, the unit of the hardware report's speed file
	Duration time.Duration // the engine's generation time (eval_duration), the load excluded
	PeakMB   uint64        // memory the loaded model takes under this setting
}

func (s Sample) rate() float64 {
	if s.Duration <= 0 {
		return 0
	}
	return float64(s.Tokens) / s.Duration.Seconds()
}

func (s Sample) wordsPerS() float64 {
	if s.Duration <= 0 {
		return 0
	}
	return float64(s.Words) / s.Duration.Seconds()
}

// Runner runs one generation of a bench prompt under a setting, loading the model with it when the engine has it
// loaded otherwise. The Ollama runner is ollama.go; a bench gives a fake.
type Runner interface {
	Run(s Settings, prompt string) (Sample, error)
}

// Axes are the values each option is tried at. An axis with no value is not searched.
type Axes struct {
	Threads   []int
	GPULayers []int
}

// DefaultAxes are the values tried on a machine of this many logical CPUs: half, three quarters and all the cores for
// the threads. The layers on the card are model specific (a count of layers, read from the engine), so no default is proposed: the measurement protocol gives them.
func DefaultAxes(cores int) Axes {
	seen := map[int]bool{}
	var threads []int
	for _, t := range []int{cores / 2, cores * 3 / 4, cores} {
		if t >= 1 && t <= MaxThreads && !seen[t] {
			seen[t] = true
			threads = append(threads, t)
		}
	}
	return Axes{Threads: threads}
}

// Limits bound a search. MemoryMB and Prompts are required: with no ceiling nothing is kept, and no prompt gives no
// quality guard.
type Limits struct {
	// MemoryMB is the ceiling of the loaded model's memory: the memory the card offered before the load.
	MemoryMB uint64
	// Prompts are the bench prompts; every candidate must answer each exactly as the engine's defaults do.
	Prompts []string
	// Margin is the gain a candidate must show over the best so far to replace it (default 3 percent): under it the
	// difference is noise.
	Margin float64
	// Repeats is how many times each prompt runs per setting (default 3); the speed is the median.
	Repeats int
	// MaxTrials bounds the settings tried, the baseline included (default 24).
	MaxTrials int
	// TimeBudget bounds the whole search (default DefaultTimeBudget): when it is spent no new setting is tried, and the
	// best one measured so far, each fully checked, is kept. The baseline always runs.
	TimeBudget time.Duration
	// Now is the clock of the budget (default time.Now); a bench gives its own.
	Now func() time.Time
}

// DefaultTimeBudget is how long a search may take when the caller names no bound.
const DefaultTimeBudget = 45 * time.Minute

// Verdicts of a trial.
const (
	VerdictBaseline  = "baseline"
	VerdictKept      = "kept"       // beat the best so far by the margin
	VerdictNotFaster = "not faster" // within the margin of the best so far, or slower
	VerdictQuality   = "quality"    // an answer differed from the engine's defaults, or from itself
	VerdictMemory    = "memory"     // the loaded model took more than the ceiling
	VerdictError     = "error"      // the engine failed
)

// Trial is one setting measured.
type Trial struct {
	Settings  Settings
	Rate      float64 // generated tokens per second, median
	WordsPerS float64
	PeakMB    uint64 // the largest over the runs
	Verdict   string
	Detail    string
}

// Outcome is a search: the setting to keep (the zero Settings when nothing beat the defaults, or when the search could
// not be trusted), what it was measured against and every trial.
type Outcome struct {
	Best          Settings
	BaselineRate  float64
	BestRate      float64
	BestWordsPerS float64
	PeakMB        uint64
	Trials        []Trial
	Reason        string // why the search kept the defaults for want of a trusted measurement, else empty
}

// Gain is the speed of the kept setting over the engine's defaults, in percent.
func (o Outcome) Gain() float64 {
	if o.BaselineRate <= 0 {
		return 0
	}
	return (o.BestRate/o.BaselineRate - 1) * 100
}

type measured struct {
	Trial
	outputs []string
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// measure runs every prompt Repeats times under the setting. want is the baseline's answer to each prompt, nil for the
// baseline itself, whose own repeats must agree.
func measure(r Runner, s Settings, lim Limits, want []string) measured {
	m := measured{Trial: Trial{Settings: s}}
	var rates, words []float64
	for i, p := range lim.Prompts {
		for rep := 0; rep < lim.Repeats; rep++ {
			sm, err := r.Run(s, p)
			if err != nil {
				m.Verdict, m.Detail = VerdictError, err.Error()
				return m
			}
			if sm.PeakMB > m.PeakMB {
				m.PeakMB = sm.PeakMB
			}
			if sm.PeakMB > lim.MemoryMB {
				m.Verdict, m.Detail = VerdictMemory, fmt.Sprintf("the loaded model takes %d MB, the ceiling is %d MB", sm.PeakMB, lim.MemoryMB)
				return m
			}
			if sm.rate() <= 0 {
				m.Verdict, m.Detail = VerdictError, "the engine reported no generation speed"
				return m
			}
			ref := ""
			switch {
			case want != nil:
				ref = want[i]
			case rep > 0:
				ref = m.outputs[i]
			}
			if (want != nil || rep > 0) && sm.Output != ref {
				m.Verdict, m.Detail = VerdictQuality, fmt.Sprintf("the answer to prompt %d differs", i+1)
				return m
			}
			if want == nil && rep == 0 {
				m.outputs = append(m.outputs, sm.Output)
			}
			rates = append(rates, sm.rate())
			words = append(words, sm.wordsPerS())
		}
	}
	m.Rate, m.WordsPerS = median(rates), median(words)
	return m
}

// Tune searches the axes by coordinate descent, one option at a time, the best value of an axis kept for the next: the
// engine's defaults are measured first and are the reference every answer is compared with. Whatever fails, the
// outcome keeps the zero Settings.
func Tune(r Runner, axes Axes, lim Limits) Outcome {
	if lim.Margin <= 0 {
		lim.Margin = 0.03
	}
	if lim.Repeats <= 0 {
		lim.Repeats = 3
	}
	if lim.MaxTrials <= 0 {
		lim.MaxTrials = 24
	}
	if lim.TimeBudget <= 0 {
		lim.TimeBudget = DefaultTimeBudget
	}
	now := lim.Now
	if now == nil {
		now = time.Now
	}
	started := now()
	var out Outcome
	switch {
	case lim.MemoryMB == 0:
		out.Reason = "no memory ceiling is known: nothing is tried"
		return out
	case len(lim.Prompts) == 0:
		out.Reason = "no bench prompt: the answers cannot be compared"
		return out
	}
	base := measure(r, Settings{}, lim, nil)
	base.Verdict = firstNonEmpty(base.Verdict, VerdictBaseline)
	out.Trials = append(out.Trials, base.Trial)
	if base.Verdict != VerdictBaseline {
		switch base.Verdict {
		case VerdictQuality:
			out.Reason = "the engine's own answers are not repeatable: " + base.Detail
		default:
			out.Reason = "the engine's defaults could not be measured: " + base.Detail
		}
		return out
	}
	out.BaselineRate, out.BestRate, out.BestWordsPerS, out.PeakMB = base.Rate, base.Rate, base.WordsPerS, base.PeakMB
	best := Settings{}
	// try measures a candidate and keeps it when it beats the best so far, on the generation speed, by the margin.
	try := func(c Settings) bool {
		if len(out.Trials) >= lim.MaxTrials {
			out.Reason = "the trial limit was reached"
			return false
		}
		if now().Sub(started) >= lim.TimeBudget {
			out.Reason = "the time budget was spent"
			return false
		}
		t := measure(r, c, lim, base.outputs)
		if t.Verdict == "" {
			if t.Rate >= out.BestRate*(1+lim.Margin) {
				t.Verdict = VerdictKept
				best, out.BestRate, out.BestWordsPerS, out.PeakMB = c, t.Rate, t.WordsPerS, t.PeakMB
			} else {
				t.Verdict = VerdictNotFaster
			}
		}
		out.Trials = append(out.Trials, t.Trial)
		return true
	}
	descend := func() {
		for _, v := range axes.Threads {
			c := best
			c.NumThread = v
			if !try(c) {
				return
			}
		}
		for _, v := range axes.GPULayers {
			c := best
			n := v
			c.NumGPU = &n
			if !try(c) {
				return
			}
		}
	}
	descend()
	out.Best = best
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ErrNoCeiling is returned by callers that need a ceiling and found none.
var ErrNoCeiling = errors.New("the memory the card offers is unknown")
