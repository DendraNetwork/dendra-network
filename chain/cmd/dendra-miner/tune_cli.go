package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/fit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/tune"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func init() { verbs["tune"] = tuneCLI }

// tuneDirDefault is where the profiles live: the miner's persistent volume, beside its keys, state and hardware notes.
const tuneDirDefault = "/data/tuning"

// tuneOffEnv turns the use of a profile off for the miner: its value 1 leaves the engine's defaults.
const tuneOffEnv = "DENDRA_TUNING_OFF"

// tuneDeps are what the tuning reads the machine and the engine through; a test fabricates them.
type tuneDeps struct {
	run            hw.Run
	do             tune.Request
	runner         func(endpoint, model string, numCtx int) tune.Runner // nil: the Ollama runner
	env            map[string]string
	cores          int
	ramMB          func() (uint64, bool)
	now            func() time.Time
	speeds         func(model string, now time.Time) float64 // words per second the miner observed, 0 when none
	root           string
	stdout, stderr io.Writer
}

func realTuneDeps() tuneDeps {
	env := environment()
	return tuneDeps{run: hw.Exec, do: wire.HTTPJSON, env: env, cores: runtime.NumCPU(), ramMB: meminfoTotalMB, now: time.Now,
		speeds: func(model string, now time.Time) float64 {
			return hwsend.ReadSpeeds(hwsend.SpeedFile(os.Getenv), now).Values[model]
		},
		root: "/", stdout: os.Stdout, stderr: os.Stderr}
}

// meminfoTotalMB is the physical memory of the machine, from /proc/meminfo.
func meminfoTotalMB() (uint64, bool) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.ParseUint(f[1], 10, 64)
			return kb / 1024, err == nil && kb > 0
		}
	}
	return 0, false
}

func tuneDir(env map[string]string) string {
	if d := strings.TrimSpace(env["DENDRA_TUNING_DIR"]); d != "" {
		return d
	}
	return tuneDirDefault
}

// tuneCLI is the fine tuning of G140 on this machine. Without a flag it says whether the profile of the work model is
// applied (and why not), with the speed the miner observes against the speed the profile was measured at. `--measure`
// runs the bench on this machine: the engine's own defaults first, then the threads (and the layers
// on the card when the operator gives them), each setting kept only if its answers to the bench prompts are the
// defaults' and its loaded model stays under the memory the card offered, and only if it is faster than the best so
// far by the margin; the best is stored as the profile the miner applies at its next start. Run it with the miner and
// its engine stopped, so the card is free: the memory the card offers before the first load is the ceiling. It signs
// nothing and sends nothing. Exit 0: a profile that applies, or one measured and stored; 1: no profile applies, or the
// measurement could not be trusted (nothing is stored); 2: refused (a flag, a setting); 3: not decided (the cards, the
// engine or the store could not be read).
func tuneCLI(args []string) int { return tuneMain(realTuneDeps(), args) }

func tuneMain(d tuneDeps, args []string) int {
	flags := flag.NewFlagSet("dendra-miner tune", flag.ContinueOnError)
	flags.SetOutput(d.stderr)
	measure := flags.Bool("measure", false, "measure this machine and store the best setting as its profile")
	model := flags.String("model", "", "the work model (default: OLLAMA_MODEL)")
	context := flags.Int("context", 0, "the context the registry pins for it (default: OLLAMA_CONTEXT_LENGTH)")
	dir := flags.String("dir", "", "the profile directory (default: DENDRA_TUNING_DIR, else "+tuneDirDefault+")")
	prompts := flags.String("prompts", "", "a JSON file with the list of bench prompts, instead of the default ones")
	budget := flags.Int("budget", int(tune.DefaultTimeBudget/time.Minute), "the longest the measurement may take, in minutes (the settings measured by then are kept)")
	layers := flags.String("layers", "", "layers on the card to try, comma separated (the offload axis; the measurement protocol says which)")
	asJSON := flags.Bool("json", false, "print the result as JSON")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		fmt.Fprintln(d.stderr, "tune takes optionally --measure, --model <id>, --context <tokens>, --dir <path>, --prompts <file>, --layers <n,n>, --budget <minutes> and --json")
		return exitRefused
	}
	if *model == "" {
		*model = strings.TrimSpace(d.env["OLLAMA_MODEL"])
	}
	if *context == 0 {
		*context, _ = strconv.Atoi(strings.TrimSpace(d.env["OLLAMA_CONTEXT_LENGTH"]))
	}
	if *model == "" || *context <= 0 {
		fmt.Fprintln(d.stderr, "refused: give the work model (--model or OLLAMA_MODEL) and the context the registry pins for it (--context or OLLAMA_CONTEXT_LENGTH): the tuning guesses neither")
		return exitRefused
	}
	if *dir == "" {
		*dir = tuneDir(d.env)
	}
	endpoint := strings.TrimSpace(d.env["OLLAMA_ENDPOINT"])
	if endpoint == "" {
		endpoint = "http://localhost:11434"
	}
	store := tune.Store{Dir: *dir}
	machine, cards, why := readTuneMachine(d, endpoint, *model, *context)
	if why != "" {
		fmt.Fprintln(d.stderr, "nothing is decided:", why)
		return exitUnproven
	}
	if !*measure {
		return tuneStatus(d, store, machine, *asJSON)
	}
	axes := tune.DefaultAxes(d.cores)
	for _, f := range strings.Split(*layers, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 || n > tune.MaxGPULayers {
			fmt.Fprintf(d.stderr, "refused: --layers %q is not a number of layers\n", f)
			return exitRefused
		}
		axes.GPULayers = append(axes.GPULayers, n)
	}
	if *budget <= 0 || *budget > 24*60 {
		fmt.Fprintf(d.stderr, "refused: --budget %d is not a number of minutes between 1 and 1440\n", *budget)
		return exitRefused
	}
	list := tune.DefaultPrompts
	if *prompts != "" {
		raw, err := os.ReadFile(*prompts)
		if err != nil {
			fmt.Fprintln(d.stderr, "refused: the prompts are unread:", err)
			return exitRefused
		}
		if list, err = tune.ReadPrompts(raw); err != nil {
			fmt.Fprintln(d.stderr, "refused:", err)
			return exitRefused
		}
	}
	// The ceiling is the memory the best card offers now, before the first load.
	var ceiling uint64
	for _, c := range cards {
		ceiling = max(ceiling, c.FreeMB)
	}
	limits := tune.Limits{MemoryMB: ceiling, Prompts: list, TimeBudget: time.Duration(*budget) * time.Minute, Now: d.now}
	fmt.Fprintf(d.stderr, "measuring %d prompts (%d tokens an answer at most), %d settings at most, for %d minutes at most\n",
		len(list), tune.AnswerTokens, 1+len(axes.Threads)+len(axes.GPULayers), *budget)
	var runner tune.Runner = tune.OllamaRunner{Endpoint: endpoint, Model: *model, NumCtx: *context, Do: d.do}
	if d.runner != nil {
		runner = d.runner(endpoint, *model, *context)
	}
	out := tune.Tune(runner, axes, limits)
	if out.BaselineRate <= 0 {
		fmt.Fprintln(d.stderr, "the measurement could not be trusted, nothing is stored and the engine's defaults stay:", out.Reason)
		fmt.Fprintln(d.stderr, "if the miner's engine holds the card, stop the miner and its engine and run tune again")
		tuneTrials(d.stderr, out)
		return exitFailed
	}
	profile := tune.NewProfile(machine, out, d.now())
	if err := store.Save(profile); err != nil {
		fmt.Fprintln(d.stderr, "the profile could not be stored:", err)
		return exitUnproven
	}
	if *asJSON {
		b, _ := json.Marshal(map[string]any{"settings": out.Best, "applied": out.Best.String(), "baseline_tokens_per_s": out.BaselineRate,
			"tuned_tokens_per_s": out.BestRate, "gain_percent": out.Gain(), "peak_mb": out.PeakMB, "ceiling_mb": ceiling, "trials": len(out.Trials)})
		fmt.Fprintln(d.stdout, string(b))
		return exitStopped
	}
	fmt.Fprintf(d.stdout, "model %s: %s (%.1f tokens/s against %.1f with the engine's defaults, %+.1f%%), %d MB loaded of %d MB offered\n",
		*model, out.Best, out.BestRate, out.BaselineRate, out.Gain(), out.PeakMB, ceiling)
	tuneTrials(d.stdout, out)
	if out.Reason != "" {
		fmt.Fprintln(d.stdout, "note:", out.Reason)
	}
	fmt.Fprintln(d.stdout, "stored; the miner applies it at its next start")
	return exitStopped
}

func tuneTrials(w io.Writer, o tune.Outcome) {
	for _, t := range o.Trials {
		fmt.Fprintf(w, "  %-34s %8.1f tokens/s  %6d MB  %s %s\n", t.Settings, t.Rate, t.PeakMB, t.Verdict, t.Detail)
	}
}

func tuneStatus(d tuneDeps, store tune.Store, machine tune.Machine, asJSON bool) int {
	p, err := store.Load(machine.Model)
	state, applied, rc := "", tune.Settings{}, exitFailed
	switch {
	case errors.Is(err, tune.ErrNoProfile):
		state = "no profile: the engine's defaults are used; run tune --measure with the miner stopped"
	case err != nil:
		state = "the profile is not usable: " + err.Error()
	default:
		var why string
		applied, why = tune.Check(p, machine, d.now())
		switch {
		case why != "":
			state = why
		case d.speeds != nil && tune.Drifted(p, d.speeds(machine.Model, d.now())):
			applied, state = tune.Settings{}, "the speed the miner observes is more than a quarter under the measured one: the usage of the machine changed, measure again"
		default:
			state, rc = "applied: "+applied.String(), exitStopped
		}
	}
	if asJSON {
		b, _ := json.Marshal(map[string]any{"applied": rc == exitStopped, "settings": applied, "state": state})
		fmt.Fprintln(d.stdout, string(b))
	} else {
		fmt.Fprintln(d.stdout, state)
	}
	return rc
}

// readTuneMachine reads the machine a profile is valid for: the cards (with the memory each offers now), the memory,
// the cores, the engine's version. A reading that fails is a reason, never a default.
func readTuneMachine(d tuneDeps, endpoint, model string, numCtx int) (tune.Machine, []fit.Card, string) {
	state, reason, hwCards := hw.ReadCards(d.env, d.run, d.root)
	if state != "read" {
		return tune.Machine{}, nil, "the cards could not be read (" + reason + ")"
	}
	if len(hwCards) == 0 {
		return tune.Machine{}, nil, "this machine has no NVIDIA card the kit can use"
	}
	free, err := fit.ReadFree(d.run)
	if err != nil {
		return tune.Machine{}, nil, "the free memory of the cards could not be read: " + err.Error()
	}
	cards, _ := fit.FromHW(hwCards, free)
	if len(cards) == 0 {
		return tune.Machine{}, nil, "no card could be read whole"
	}
	ram, ok := uint64(0), false
	if d.ramMB != nil {
		ram, ok = d.ramMB()
	}
	if !ok || d.cores <= 0 {
		return tune.Machine{}, nil, "the memory or the cores of the machine could not be read"
	}
	raw, status, err := d.do("GET", strings.TrimRight(endpoint, "/")+"/api/version", nil, nil, 15*time.Second)
	if err != nil || status < 200 || status >= 300 {
		return tune.Machine{}, nil, "the engine does not answer at " + endpoint
	}
	v, err := wire.Parse(raw)
	version, _ := v["version"].(string)
	if err != nil || version == "" {
		return tune.Machine{}, nil, "the engine reports no version"
	}
	m := tune.Machine{Cores: d.cores, RAMMB: ram, Engine: version, Model: model, ContextTokens: numCtx}
	for _, c := range cards {
		m.Cards = append(m.Cards, fmt.Sprintf("%s:%d", c.Fingerprint, c.TotalMB))
	}
	return m, cards, ""
}

// applyTuningAtStart installs the stored profile of the work model on the engine client when it is valid for this
// machine, so that every request of the work model carries it from now on, and says on stderr what it did. A machine
// with no profile reads nothing and changes nothing; whatever is wrong with a profile leaves the engine's defaults.
func applyTuningAtStart(d tuneDeps, model string) {
	enginepkg.SetTuning(nil)
	if strings.TrimSpace(d.env[tuneOffEnv]) == "1" || strings.TrimSpace(model) == "" {
		return
	}
	p, err := tune.Store{Dir: tuneDir(d.env)}.Load(model)
	if errors.Is(err, tune.ErrNoProfile) {
		return
	}
	if err != nil {
		fmt.Fprintln(d.stderr, "tuning not applied:", err)
		return
	}
	endpoint := strings.TrimSpace(d.env["OLLAMA_ENDPOINT"])
	if endpoint == "" {
		endpoint = "http://localhost:11434"
	}
	machine, _, why := readTuneMachine(d, endpoint, model, p.ContextTokens)
	if why != "" {
		fmt.Fprintln(d.stderr, "tuning not applied:", why)
		return
	}
	s, why := tune.Check(p, machine, d.now())
	if why != "" {
		fmt.Fprintln(d.stderr, "tuning not applied:", why)
		return
	}
	if s.IsZero() {
		return
	}
	enginepkg.SetTuning(&enginepkg.Tuning{Model: model, ForContext: p.ContextTokens, EngineVersion: machine.Engine,
		NumThread: s.NumThread, NumGPU: s.NumGPU})
	// The registry's context is read by the serve gate, after this; the profile's own context is all this can name.
	fmt.Fprintf(d.stderr, "tuning installed for a context of %d tokens: %s (dropped at the first pass if the registry pins another)\n", p.ContextTokens, s)
}

// confirmTuningContext is the check of the installed tuning against the context the serve gate imposes on the work
// engine (numCtx, 0 when there is no gate): a tuning measured at another context would never apply, so it is dropped
// and said. The first reading of the context, which is after the start, is the one that can tell.
func confirmTuningContext(stderr io.Writer, numCtx int) {
	if numCtx <= 0 {
		return
	}
	if ctx, ok := enginepkg.TuningContext(); ok && ctx != numCtx {
		enginepkg.SetTuning(nil)
		fmt.Fprintf(stderr, "tuning dropped: it was measured at a context of %d tokens, the registry pins %d (measure again with "+hostcmd.Miner("tune --measure")+")\n", ctx, numCtx)
	}
}

// workContextOptions are the options of a request of the judge's reference engine, which is the work model on the work
// engine: its context and the tuning of the work model when one is installed, as every request the miner sends to that
// model carries them, so that the engine keeps one runner of it (engine.Tuning).
func workContextOptions(model string, numCtx int) object {
	options := object{"num_ctx": numCtx}
	enginepkg.ApplyTuning(options, model, numCtx)
	return options
}

// setWorkContext puts the context and the tuning on the options of a request of the reference engine.
func setWorkContext(options object, model string, numCtx int) {
	options["num_ctx"] = numCtx
	enginepkg.ApplyTuning(options, model, numCtx)
}
