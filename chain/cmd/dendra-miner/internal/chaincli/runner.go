// Package chaincli runs a pinned dendrad executable with bounded output and wait times.
// Passphrases travel only through standard input.
package chaincli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Timeout bounds one CLI call (chain.go::command, 60 s, unchanged).
const Timeout = 60 * time.Second

// StakeSendBudget bounds one whole stake send of the miner verb: its readings, the broadcast with its retries and the
// wait for the block. The verb answers when it runs out; the app that runs the verb waits for longer.
const StakeSendBudget = 120 * time.Second

// WaitDelay bounds how long a killed child may keep its output pipes open.
const WaitDelay = 5 * time.Second

// MaxOutput bounds each output stream of one call; a longer answer is an error, never a truncated read.
const MaxOutput = 8 << 20

// maxChildGoProcs is the scheduler budget used by the mainnet miner kit.
const maxChildGoProcs = 4

// childEnvNames limits what a child receives. MINER_WORLD belongs to test fixtures.
var childEnvNames = []string{"PATH", "HOME", "TMPDIR", "TZ", "LANG", "LC_ALL", "MINER_WORLD"}

// ChildEnv bounds child concurrency without raising a lower parent limit.
func ChildEnv() []string {
	procs, err := strconv.Atoi(os.Getenv("GOMAXPROCS"))
	if err != nil || procs < 1 || procs > maxChildGoProcs {
		procs = maxChildGoProcs
	}
	env := []string{"GOMAXPROCS=" + strconv.Itoa(procs)}
	for _, name := range childEnvNames {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// Runner starts `dendrad`. A zero Runner looks the binary up at every call (unit tests replace PATH);
// NewRunner pins it once.
type Runner struct {
	Bin string
}

// NewRunner resolves `dendrad` to an absolute path, once.
func NewRunner() (*Runner, error) {
	p, err := exec.LookPath("dendrad")
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	return &Runner{Bin: abs}, nil
}

var current atomic.Pointer[Runner]

// Use makes r the runner of Command.
func Use(r *Runner) { current.Store(r) }

// Command runs `dendrad args...` with input on stdin, through the runner set by Use. A --node that names the
// network's node goes to the node chosen now when a choice is set (Choose, NodeChoice).
func Command(input string, args ...string) (string, string, error) {
	return command(input, false, args...)
}

func command(input string, checkSync bool, args ...string) (string, string, error) {
	r := current.Load()
	if r == nil {
		r = &Runner{}
	}
	n := choice.Load()
	routed := n.route(args)
	if slices.Equal(args, routed) || len(args) == 0 || (args[0] != "query" && args[0] != "status") {
		return r.Run(input, routed...)
	}
	// Keep status probes short. Queries and transactions may need longer.
	timeout := Timeout
	if args[0] == "status" {
		timeout = NodeStatusTimeout
	}
	out, stderr, err := r.run(input, timeout, routed...)
	if err == nil && checkSync {
		if why := LocalReady([]byte(out), n.ChainID, n.now(), NodeMaxLag); why != "" {
			err = errors.New(why)
		}
	}
	// A NotFound response is a completed chain read. A failed read can be retried on the public RPC.
	if err == nil || strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(stderr), "Error: "), "rpc error: code = NotFound ") {
		return out, stderr, err
	}
	n.mu.Lock()
	n.useLocal = false
	n.checked = n.now()
	n.mu.Unlock()
	return r.Run(input, args...)
}

// ErrOutputBound is the answer of a child that printed more than MaxOutput on one stream.
var ErrOutputBound = errors.New("dendrad output exceeds its bound")

const causeBound = 300

// Cause says why one call failed, for a log line: the exit code or the run error, then the last line the child
// wrote on stderr, bounded to causeBound characters and stripped of control characters.
func Cause(err error, stderr string) string {
	var exit *exec.ExitError
	head := "no error"
	switch {
	case errors.As(err, &exit):
		head = fmt.Sprintf("rc=%d", exit.ExitCode())
	case errors.Is(err, context.DeadlineExceeded):
		head = "no answer within the call's time bound"
	case err != nil:
		head = err.Error()
	}
	last := ""
	for _, line := range strings.Split(stderr, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			last = s
		}
	}
	if last == "" {
		return head
	}
	last = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, last)
	if r := []rune(last); len(r) > causeBound {
		last = string(r[:causeBound]) + "..."
	}
	return head + ": " + last
}

type bounded struct {
	buf  bytes.Buffer
	over bool
}

func (b *bounded) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > MaxOutput {
		b.over = true
		room := MaxOutput - b.buf.Len()
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

// Check every node argument before starting the child process.
func nodeArgs(args []string) error {
	for i, a := range args {
		v, ok := strings.CutPrefix(a, "--node=")
		if a == "--node" {
			if i+1 >= len(args) {
				return errors.New("--node without a value")
			}
			v, ok = args[i+1], true
		}
		if ok {
			if err := wire.CheckTransport(v); err != nil {
				return fmt.Errorf("node: %w", err)
			}
		}
	}
	return nil
}

// Run starts one `dendrad` call.
func (r *Runner) Run(input string, args ...string) (string, string, error) {
	return r.run(input, Timeout, args...)
}

// A node names a block in its status before the state of that block is written, and refuses a question about that height until then:
// up to 750 ms on a busy machine (28 December). Such a question is asked again for stateWait. A transaction never is.
const (
	stateBehind = "cannot query with height in the future"
	stateWait   = 3 * time.Second
	statePause  = 100 * time.Millisecond
)

func (r *Runner) run(input string, timeout time.Duration, args ...string) (string, string, error) {
	until := time.Now().Add(stateWait)
	for {
		out, stderr, err := r.once(input, timeout, args...)
		if err == nil || len(args) == 0 || args[0] != "query" || !strings.Contains(stderr, stateBehind) || time.Now().After(until) {
			return out, stderr, err
		}
		time.Sleep(statePause)
	}
}

func (r *Runner) once(input string, timeout time.Duration, args ...string) (string, string, error) {
	if err := nodeArgs(args); err != nil {
		return "", "", err
	}
	bin := r.Bin
	if bin == "" {
		p, err := exec.LookPath("dendrad")
		if err != nil {
			return "", "", err
		}
		bin = p
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...)
	c.Env = ChildEnv()
	c.WaitDelay = WaitDelay
	c.Stdin = bytes.NewReader([]byte(input))
	var out, stderr bounded
	c.Stdout = &out
	c.Stderr = &stderr
	err := c.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if out.over || stderr.over {
		return "", stderr.buf.String(), ErrOutputBound
	}
	return out.buf.String(), stderr.buf.String(), err
}
