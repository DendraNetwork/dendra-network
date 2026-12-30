package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

type nodeWatch struct {
	last, since time.Time
	height, lag uint64
	attempts    int
}

func (w *nodeWatch) observe(chain string, local, ref []byte, now time.Time) (telemetry.NodeProgress, string) {
	p := telemetry.NodeProgress{At: now.Unix(), Lag: "?", Age: "?", ETA: "?"}
	network, h, ok := statusHead(local)
	info := wire.Obj(rpcResult(local)["sync_info"])
	at, err := time.Parse(time.RFC3339Nano, wire.Text(info["latest_block_time"]))
	catching, flag := info["catching_up"].(bool)
	if !ok || network != chain || h == 0 || h > 1<<52 || err != nil || at.IsZero() || at.After(now) {
		w.last, w.since = time.Time{}, time.Time{}
		return p, ""
	}
	age := now.Sub(at)
	p.Age = strconv.FormatInt(int64(age/time.Second), 10)
	_, head, ok := statusHead(ref)
	if !ok || head > 1<<52 || chaincli.LocalReady(ref, chain, now, chaincli.NodeMaxLag) != "" {
		w.last, w.since = time.Time{}, time.Time{}
		return p, ""
	}
	lag := head - min(head, h)
	p.Lag = strconv.FormatUint(lag, 10)
	elapsed := now.Sub(w.last)
	consecutive := elapsed > 0 && elapsed <= 2*time.Minute && h >= w.height && head >= w.height+w.lag
	if lag == 0 {
		p.ETA = "0"
	} else if consecutive && lag < w.lag && h > w.height {
		seconds := math.Ceil(float64(lag) * elapsed.Seconds() / float64(w.lag-lag))
		if seconds <= 1<<52 {
			p.ETA = strconv.FormatInt(int64(seconds), 10)
		}
	}
	// A slow peer still making progress in block sync needs no restart. After
	// a premature switch to consensus, even a trickle can last for days.
	moving := h > w.height
	crawl := !catching && lag >= 10000 && float64(h-w.height) <= 2*elapsed.Seconds()
	w.last, w.height, w.lag = now, h, lag
	if age <= chaincli.NodeMaxLag && lag <= 24 && flag && !catching {
		w.attempts = 0
	}
	if !flag || age <= chaincli.NodeMaxLag || lag <= 24 || w.attempts >= 3 {
		w.since = time.Time{}
	} else if !consecutive || w.since.IsZero() || moving && !crawl {
		w.since = now
	} else if delay := 3 * time.Minute << w.attempts; now.Sub(w.since) >= delay {
		w.attempts++
		w.since = now
		return p, fmt.Sprintf("block %d is %s s old and %s blocks behind after %s of stalled sync (catching_up=%t). Restarting the node, attempt %d of 3", h, p.Age, p.Lag, delay, catching, w.attempts)
	}
	return p, ""
}

func (w *nodeWatch) sample(chain, remote, path string) string {
	local, _ := chaincli.LocalStatus(nodeRPC)
	ref, _ := httpsGet(chaincli.NodeStatusTimeout)(strings.TrimRight(remote, "/")+"/status", trustStatusBound)
	p, why := w.observe(chain, local, ref, time.Now())
	data, _ := json.Marshal(p)
	if err := wire.PrivateWrite(path, data); err != nil {
		fmt.Fprintln(os.Stderr, "[node] could not write sync progress:", err)
	}
	return why
}

// A node that hangs can also ignore its stop signal. Its databases survive a kill as they survive a power cut.
var nodeStopGrace = 2 * time.Minute

// The node container owns the child. Keep the retry budget here across child
// restarts and let a container stop reach the child before returning.
func superviseNode(bin string, argv, env []string, chain, remote, path string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var watch nodeWatch
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	return watchChild(ctx, bin, argv, env, tick.C, func() string { return watch.sample(chain, remote, path) })
}

func watchChild(ctx context.Context, bin string, argv, env []string, ticks <-chan time.Time, sample func() string) error {
	for ctx.Err() == nil {
		cmd := exec.Command(bin, argv[1:]...)
		cmd.Env, cmd.Stdout, cmd.Stderr = env, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		running := true
		for running {
			select {
			case err := <-done:
				return err
			case <-ctx.Done():
				running = false
			case <-ticks:
				if why := sample(); why != "" {
					fmt.Println("[node]", why)
					running = false
				}
			}
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return err
		}
		select {
		case <-done:
		case <-time.After(nodeStopGrace):
			fmt.Printf("[node] still running %s after its stop signal. Killing it\n", nodeStopGrace)
			_ = cmd.Process.Kill()
			<-done
		}
	}
	return nil
}
