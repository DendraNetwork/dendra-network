// Command dendra-judge-weights computes and posts, once per emission epoch, the weight list (MsgPostJudgeWeights)
// and the trap root (MsgPostTrapRoot) the chain pays its judges from under JUDGE_PAY_MODE_WEIGHTED. Without a list,
// no judge is paid at the boundary (x/jobs/keeper/judge_pay.go::TakeJudgeSeats).
//
//	dendra-judge-weights run    --key FILE --chain-id ID [--rpc URL] [--margin N] [--poll D] [--gas-price P] [--max-fee U] [--forbid DIR]
//	dendra-judge-weights once   --key FILE --chain-id ID [same options]   one pass, then waits for the fate of what it sent
//	dendra-judge-weights plan   [--rpc URL] [--key FILE]    one pass that signs nothing, printed as JSON
//	dendra-judge-weights verify --period B [--rpc URL]      compares the list of boundary B to the chain
//	dendra-judge-weights verify --latest [--rpc URL]        the same, for the last boundary the node has passed
//
// Without --key, the key file is the one DENDRA_JUDGE_WEIGHTS_KEY_FILE names.
//
// Exit codes: 0 done, 1 refused or a finding, 2 unreadable or a usage error.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	sdkmath "cosmossdk.io/math"
)

type options struct {
	rpc      string
	key      string
	margin   uint64
	poll     time.Duration
	gasPrice string
	maxFee   uint64
	chainID  string
	forbid   multi
	period   uint64
	latest   bool
	wait     time.Duration
	verbose  bool
}

type multi []string

func (m *multi) String() string     { return fmt.Sprint(*m) }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: dendra-judge-weights run|once|plan|verify [options]")
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o options
	fs.StringVar(&o.rpc, "rpc", "http://127.0.0.1:26657", "CometBFT RPC of the node")
	fs.StringVar(&o.key, "key", "", "file of the judge_weights_signer key (32 bytes of hex, mode 0600)")
	fs.Uint64Var(&o.margin, "margin", 60, "post the list when the boundary is at most this many blocks ahead (below verdict_commit_blocks)")
	fs.DurationVar(&o.poll, "poll", 15*time.Second, "time between two passes")
	fs.StringVar(&o.gasPrice, "gas-price", "0.0025", "udndr per gas unit")
	fs.Uint64Var(&o.maxFee, "max-fee", 50_000, "largest fee signed, in udndr")
	fs.StringVar(&o.chainID, "chain-id", "", "the only chain the key may sign for")
	fs.Var(&o.forbid, "forbid", "a directory the key must not lie in (repeatable)")
	fs.Uint64Var(&o.period, "period", 0, "verify: the boundary whose list is checked")
	fs.BoolVar(&o.latest, "latest", false, "verify: check the last boundary the node has passed instead of --period")
	fs.DurationVar(&o.wait, "wait", 60*time.Second, "once: how long the fate of a transaction is awaited")
	fs.BoolVar(&o.verbose, "v", false, "log the passes that do nothing")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return 2
	}
	o.key = keyPath(o.key, os.Getenv)
	level := slog.LevelInfo
	if o.verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	n, err := newCometNode(o.rpc)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r := reader{n: n}
	if cmd == "verify" {
		return runVerify(ctx, r, o.period, o.latest, stdout, stderr)
	}
	if cmd != "run" && cmd != "once" && cmd != "plan" {
		fmt.Fprintln(stderr, "unknown command", cmd)
		return 2
	}
	s, err := newService(r, o, log, cmd == "plan")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	switch cmd {
	case "run":
		log.Info("started", "address", s.addr, "margin", o.margin, "poll", o.poll.String())
		s.run(ctx, o.poll)
		return 0
	case "plan":
		res := s.pass(ctx)
		printPlan(stdout, res)
		if res.err != nil {
			return 1
		}
		return 0
	}
	return runOnce(ctx, s, o.wait)
}

// keyEnv names the key file when --key is not given: the path the key ceremony writes.
const keyEnv = "DENDRA_JUDGE_WEIGHTS_KEY_FILE"

func keyPath(flagValue string, getenv func(string) string) string {
	if flagValue != "" {
		return flagValue
	}
	return getenv(keyEnv)
}

func newService(r reader, o options, log *slog.Logger, readOnly bool) (*service, error) {
	price, err := sdkmath.LegacyNewDecFromStr(o.gasPrice)
	if err != nil || price.IsNegative() {
		return nil, errors.New("gas price unreadable")
	}
	if o.poll < time.Second {
		return nil, errors.New("poll below one second")
	}
	if o.margin < minMargin {
		return nil, fmt.Errorf("margin below %d", minMargin)
	}
	s := &service{r: r, cfg: config{margin: o.margin, gasPrice: price, maxFee: o.maxFee, chainID: o.chainID, pendingBlocks: 10},
		now: time.Now, log: log}
	if o.key == "" {
		if !readOnly {
			return nil, errors.New("--key or " + keyEnv + " is needed to sign")
		}
		return s, nil
	}
	if !readOnly && o.chainID == "" {
		return nil, errors.New("--chain-id is needed to sign")
	}
	key, err := readKey(o.key, o.forbid...)
	if err != nil {
		return nil, err
	}
	addr, err := addressOf(key)
	if err != nil {
		return nil, err
	}
	s.addr = addr
	if !readOnly {
		s.key = key
	}
	return s, nil
}

// runOnce is one pass, then the fate of what it sent: 0 when it was accepted in time or nothing was due, 1 otherwise.
func runOnce(ctx context.Context, s *service, wait time.Duration) int {
	res := s.pass(ctx)
	s.logPass(res)
	if res.err != nil {
		return 1
	}
	if s.pending == nil {
		return 0
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return 1
		case <-time.After(time.Second):
		}
		h, err := s.r.n.AppHeight(ctx)
		if err != nil {
			continue
		}
		var r passResult
		if s.watch(ctx, h, &r) && s.pending != nil {
			continue
		}
		if r.fate == fateOnTime {
			return 0
		}
		return 1
	}
	s.log.Error("no fate read before the deadline")
	return 1
}

func printPlan(w io.Writer, res passResult) {
	out := map[string]any{"height": res.height, "boundary": res.plan.boundary, "epoch_blocks": res.plan.epoch,
		"action": res.plan.act.String(), "note": res.plan.note}
	if res.err != nil {
		out["refusal"] = res.err.Error()
	}
	if res.report.read {
		out["last_boundary"] = res.report.boundary
		out["last_boundary_paid_with"] = res.report.listAt
	}
	_ = json.NewEncoder(w).Encode(out)
}

func runVerify(ctx context.Context, r reader, period uint64, latest bool, stdout, stderr io.Writer) int {
	switch {
	case latest && period != 0:
		fmt.Fprintln(stderr, "--period or --latest, not both")
		return 2
	case !latest && period == 0:
		fmt.Fprintln(stderr, "--period or --latest is needed")
		return 2
	case latest:
		b, err := latestBoundary(ctx, r)
		if err != nil {
			fmt.Fprintln(stderr, "unreadable:", err)
			return 2
		}
		if b == 0 {
			fmt.Fprintln(stdout, "no boundary has passed yet: nothing to verify")
			return 0
		}
		period = b
	}
	findings, err := verifyPeriod(ctx, r, period)
	if err != nil {
		fmt.Fprintln(stderr, "unreadable:", err)
		return 2
	}
	for _, f := range findings {
		fmt.Fprintln(stdout, f)
	}
	if len(findings) > 0 {
		return 1
	}
	fmt.Fprintf(stdout, "period %d: the list was in place at its boundary, uniform, with its trap root, and lists every judge with units\n", period)
	return 0
}
