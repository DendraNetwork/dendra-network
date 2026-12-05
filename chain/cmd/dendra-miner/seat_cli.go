package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

func init() {
	verbs["seat"] = seatCLI
	verbs["memwatch"] = memwatchCLI
	verbs["judge-wait"] = judgeWaitCLI
}

// judgeSeatOptions are what the seat takes from the process that opened the identity: its chain signer, the
// epoch reader and the kit's CLI it shares with the presence task, the judge role, and the channels.
type judgeSeatOptions struct {
	id, dir, relay string
	chain          *chaincli.Chain
	role           bool
	epoch          *presence.Epoch
	cli            *presence.KitCLI
	memory         *judgeseat.Memory
	judge          *judgeseat.Judge
	note           func(string, map[string]any)
	log            func(string)
}

// openJudgeSeat opens the judge's seat of one identity already opened (its chain signer: the closed list of
// messages and the lock of chaincli.Chain.TxRetry): the declaration, the drain, and, with the judge role, the
// memory guard (miner.py::main: memwatch_for, JudgeSeat with judge_answer_ready on its load_gate). The
// guard publishes its document into memory, which the judge task reads (judgeMemoryChannel), and into note.
func openJudgeSeat(o judgeSeatOptions) (*judgeseat.Task, *judgeseat.Watcher) {
	getenv := os.Getenv
	state := func() map[string]any { return judgeseat.ReadJudgeState(getenv) }
	named := judgeseat.ModelNamed(getenv, state, o.judge)
	mw := judgeseat.For(o.role, &judgeseat.Watcher{Getenv: getenv, Model: named, State: state, Log: o.log,
		Publish: func(d map[string]any) error {
			if o.note != nil {
				o.note("judge_memory", d)
			}
			if o.memory == nil {
				return nil
			}
			return o.memory.Publish(d)
		}})
	var gate func() (bool, string)
	if mw != nil {
		gate = mw.LoadGate
	}
	seat := &judgeseat.Seat{ID: o.id, Chain: cliChain{o.chain}, CLI: o.cli, Note: o.note, Log: o.log,
		Relay: func() (judgeseat.Ready, string) { return judgeseat.RelayReady(o.relay) },
		Ready: func() (judgeseat.Ready, string) {
			return judgeseat.AnswerReady(gate, o.judge.Model, named, judgeseat.JudgeEndpoint(getenv))
		}}
	drain := &judgeseat.Drain{ID: o.id, Dir: o.dir, Log: o.log}
	return &judgeseat.Task{Seat: seat, Epoch: o.epoch, Drain: drain, Role: o.role}, mw
}

// noteSink appends the state notes, one JSON object per line, to path ("" keeps none).
func noteSink(path string) (func(string, map[string]any), func(), error) {
	if path == "" {
		return func(string, map[string]any) {}, func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, nil, err
	}
	return func(name string, v map[string]any) {
		b, _ := json.Marshal(map[string]any{name: v})
		_, _ = f.Write(append(b, '\n'))
	}, func() { f.Close() }, nil
}

// benchClock reads one Unix time of a bench line.
func benchClock(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f <= 1e11
}

// seatCLI drives the seat of one identity on the clock of a bench: one line on standard input per step,
// "start <unix>" once, then "turn <unix> <registered 0|1>", each answered by the line "@@done". It sends
// real declarations: the bench points it at a double of the chain.
func seatCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner seat", flag.ContinueOnError)
	id := flags.String("id", "", "registered miner")
	dir := flags.String("keydir", "", "existing miner keys directory")
	notes := flags.String("notes", "", "file that receives the state notes, one JSON object per line")
	role := flags.Bool("role", false, "the judge role is on")
	model := flags.String("judge-model", "", "the model the judge task of this process resolved (none runs without it)")
	if err := flags.Parse(args); err != nil || !safeKey.MatchString(*id) || *dir == "" || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid seat arguments")
		return exitRefused
	}
	note, done, err := noteSink(*notes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notes file:", err)
		return exitRefused
	}
	defer done()
	c, sk, err := openJudgeIdentity(*id, *dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "seat startup:", err)
		return exitRefused
	}
	clear(sk)
	log := func(s string) { fmt.Println(s) }
	judge := &judgeseat.Judge{}
	if *model != "" {
		judge.Started(*model)
	}
	t, _ := openJudgeSeat(judgeSeatOptions{id: *id, dir: *dir, relay: os.Getenv("DENDRA_RELAY"), chain: &c.Chain, role: *role,
		epoch: &presence.Epoch{Run: runAnswer, Note: note, Log: log}, cli: &presence.KitCLI{Run: runAnswer, Note: note, Log: log},
		memory: &judgeseat.Memory{}, judge: judge, note: note, log: log})
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		f := strings.Fields(in.Text())
		if len(f) < 2 {
			continue
		}
		at, ok := benchClock(f[1])
		if !ok {
			fmt.Fprintln(os.Stderr, "invalid clock")
			return exitRefused
		}
		now := time.Unix(0, int64(at*1e9))
		switch {
		case f[0] == "start":
			t.Start(now)
		case f[0] == "turn" && len(f) == 3:
			t.Pass(now, f[2] == "1")
		default:
			fmt.Fprintln(os.Stderr, "invalid step")
			return exitRefused
		}
		fmt.Println("@@done")
	}
	return exitStopped
}

// memwatchCLI drives the judge's memory guard on the clock of a bench: "step <unix>", "gate <unix>",
// "oom <unix>" on standard input, each answered by a line "@@<what> <JSON>", then "@@done".
func memwatchCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner memwatch", flag.ContinueOnError)
	notes := flags.String("notes", "", "file that receives the published documents, one JSON object per line")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return exitRefused
	}
	note, done, err := noteSink(*notes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notes file:", err)
		return exitRefused
	}
	defer done()
	clock := 0.0
	in := bufio.NewScanner(os.Stdin)
	getenv := os.Getenv
	state := func() map[string]any { return judgeseat.ReadJudgeState(getenv) }
	var w *judgeseat.Watcher
	for in.Scan() {
		f := strings.Fields(in.Text())
		if len(f) != 2 {
			continue
		}
		at, ok := benchClock(f[1])
		if !ok {
			return exitRefused
		}
		clock = at
		if w == nil {
			w = judgeseat.For(true, &judgeseat.Watcher{Getenv: getenv, Clock: func() float64 { return clock },
				Model: judgeseat.ModelNamed(getenv, state, nil), State: state, Log: func(s string) { fmt.Println(s) },
				Publish: func(d map[string]any) error { note("judge_memory", d); return nil }})
		}
		var out any
		switch f[0] {
		case "step":
			out = w.Step()
		case "gate":
			ok, why := w.LoadGate()
			out = []any{ok, why}
		case "oom":
			w.NoteOOM("a served request")
		case "doc":
			out = w.Doc()
		default:
			return exitRefused
		}
		b, _ := json.Marshal(out)
		fmt.Printf("@@%s %s\n", f[0], b)
		fmt.Println("@@done")
	}
	return exitStopped
}

// judgeWaitCLI is the wait for the judge model on its own, for the bench: the daemon is the process
// --alive-pid names, and --instant replaces the 10 s sleeps by none.
func judgeWaitCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner judge-wait", flag.ContinueOnError)
	endpoint := flags.String("endpoint", "", "the judge engine")
	model := flags.String("model", "", "the judge model (none named: the engine alone is enough)")
	id := flags.String("id", "", "the resolved identity")
	pid := flags.Int("alive-pid", 0, "the daemon's process")
	instant := flags.Bool("instant", false, "no real sleep between two readings")
	if err := flags.Parse(args); err != nil || *endpoint == "" || *pid <= 0 || flags.NArg() != 0 {
		return exitRefused
	}
	alive := func() bool {
		p, err := os.FindProcess(*pid)
		return err == nil && p.Signal(syscall.Signal(0)) == nil
	}
	sleep := time.Sleep
	if *instant {
		sleep = func(time.Duration) {}
	}
	o := judgeseat.WaitModel(*endpoint, *model, *id, alive, sleep, func(s string) { fmt.Println(s) })
	found, live := 0, 0
	if o.Found {
		found = 1
	}
	if o.Live {
		live = 1
	}
	fmt.Printf("@@outcome found=%d live=%d waited=%d\n", found, live, o.Waited)
	return exitStopped
}
