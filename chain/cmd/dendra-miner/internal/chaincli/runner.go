// Package chaincli runs the chain CLI, `dendrad`, for the miner: reads, queries and the transactions of
// one identity. It is step A of the signature plan (G73 section 1.5 and section 7): the CLI signs, behind guards that the
// security review asked for at step 0.
//
//   - The child environment is built from a closed list (ChildEnv), never inherited: before step 0 every
//     `dendrad` inherited the whole miner environment, the keyring passphrase and the relay token included
//     when they were set (chain.go::command had no c.Env).
//   - The binary is resolved once to an absolute path (NewRunner), so a later change of PATH cannot swap it.
//   - Output is bounded (MaxOutput) and the wait after a timeout is bounded (WaitDelay).
//   - The passphrase travels on stdin only.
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

// WaitDelay bounds how long a killed child may keep its output pipes open.
const WaitDelay = 5 * time.Second

// MaxOutput bounds each output stream of one call; a longer answer is an error, never a truncated read.
const MaxOutput = 8 << 20

// maxChildGoProcs is the scheduler budget used by the mainnet miner kit.
const maxChildGoProcs = 4

// childEnvNames is the closed list of variables a child receives. The MINER_* names are the equivalence
// bench's own world (miner_equivalence/double_cli.py reads them); production sets none of them, and no
// name here carries a secret.
var childEnvNames = []string{"PATH", "HOME", "TMPDIR", "TZ", "LANG", "LC_ALL",
	"MINER_WORLD", "MINER_PYTHON_SOURCE", "MINER_VRF", "PYTHONDONTWRITEBYTECODE"}

// ChildEnv builds the environment of every dendrad the miner starts. A smaller
// positive parent setting lowers the child's Go scheduler budget as well.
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
	out, stderr, err := r.run(input, NodeStatusTimeout, routed...)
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

// nodeArgs holds the node of a call to the transport rule (G76, wire.CheckTransport), before the child starts:
// every --node the miner passes, from the settings, the declaration or the environment, comes through here.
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

func (r *Runner) run(input string, timeout time.Duration, args ...string) (string, string, error) {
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
