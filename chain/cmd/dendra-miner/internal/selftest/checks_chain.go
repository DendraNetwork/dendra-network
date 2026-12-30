package selftest

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

func nodeFix(node string) string {
	if strings.Contains(node, "://host.docker.internal:") || strings.HasPrefix(node, "host.docker.internal:") {
		return "this miner reaches its node through host.docker.internal. Check that the host RPC is reachable, or review the node settings with " + hostcmd.Reinstall("")
	}
	if alias := aliasOf(node); alias != "" {
		return fmt.Sprintf("this miner reads its own node (%s): check "+hostcmd.Docker("ps -a --filter label=com.docker.compose.project=%s")+" and "+hostcmd.Docker("logs --tail 50 %s-node-1"),
			alias, alias, alias)
	}
	name := node
	if name == "" {
		name = "no node"
	}
	return "check whether the RPC at " + name + " is reachable from the miner"
}

// aliasOf returns the host of tcp://host:port when it is a container alias.
func aliasOf(node string) string {
	if node == "" {
		return ""
	}
	host := node
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	if host != "" && !strings.ContainsAny(host, ".:") && host != "host.docker.internal" {
		return host
	}
	return ""
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// c1RPC requires a response and a height increase within --height-wait.
func c1RPC(ctx context.Context, c *Ctx) Result {
	id, name := "C1", Names["C1"]
	if c.node == "" {
		return result(id, name, KO, "DENDRA_NODE is empty", "the miner has no chain to read or to sign through",
			"review the node settings with "+hostcmd.Reinstall(""))
	}
	wait := c.Opts.HeightWait
	var h0 int64
	var start time.Time
	for {
		st, err := rpcStatus(ctx, c.rpc)
		if err != nil {
			return result(id, name, KO, c.rpc+" did not answer /status", clip(err.Error(), 240), nodeFix(c.node))
		}
		h, ok := blockHeight(st)
		if !ok {
			return result(id, name, Unmeasured, "/status carries no readable latest_block_height",
				"CometBFT writes it on every answer: this is not a status this check can read", nodeFix(c.node))
		}
		if h > 0 {
			c.setStatus(st, h)
		}
		if start.IsZero() {
			h0, start = h, time.Now()
		} else if h > h0 {
			return result(id, name, OK, fmt.Sprintf("height %d -> %d in %.0f s (%s)", h0, h, time.Since(start).Seconds(), c.node), "", "")
		}
		left := wait - time.Since(start)
		if left <= 0 {
			break
		}
		sleepCtx(ctx, min(time.Second, left))
		if ctx.Err() != nil {
			return result(id, name, Unmeasured, "stopped", "", "")
		}
	}
	w := seconds(wait)
	return result(id, name, KO, fmt.Sprintf("height %d: no new block in %s s (%s)", h0, w, c.node),
		fmt.Sprintf("the node answers but its height does not move. %s s is a bound this check declares "+
			"(--height-wait); the chain fixes no block time, so a slower chain needs a longer wait", w), nodeFix(c.node))
}

// Limit node lag to the time available for the miner to answer its challenge.
func (c *Ctx) lagBound() (*int64, string) {
	p, why := c.Params()
	if p == nil {
		return nil, "the jobs params were not read (" + why + ")"
	}
	eb, err := paramInt(p, "avail_epoch_blocks")
	if err != nil {
		return nil, err.Error()
	}
	dl, err := paramInt(p, "avail_deadline_blocks")
	if err != nil {
		return nil, err.Error()
	}
	switch {
	case dl > 0:
		return &dl, fmt.Sprintf("avail_deadline_blocks = %d", dl)
	case eb > 0:
		return &eb, fmt.Sprintf("avail_deadline_blocks is 0, so the whole window counts: avail_epoch_blocks = %d", eb)
	}
	zero := int64(0)
	return &zero, "avail_epoch_blocks is 0: the chain measures no presence and publishes no deadline"
}

// c2Sync requires catching_up to be false and lag behind the public RPC to fit the challenge window.
func c2Sync(ctx context.Context, c *Ctx) Result {
	id, name := "C2", Names["C2"]
	if st, _ := c.readStatus(); st == nil && c.rpc != "" {
		if st, err := rpcStatus(ctx, c.rpc); err == nil {
			if h, _ := statusFields(st); h != nil {
				c.setStatus(st, *h)
			}
		}
	}
	st, height := c.readStatus()
	if st == nil {
		return result(id, name, Unmeasured, "the node's status was not read (see C1)", "", "")
	}
	_, cu := statusFields(st)
	if cu == nil {
		return result(id, name, Unmeasured, "catching_up is absent from /status, or not a boolean",
			"CometBFT always writes it: an unread flag is never 'caught up'", nodeFix(c.node))
	}
	flag := "caught up (its own flag)"
	if *cu {
		flag = "catching up"
	}
	var lag *int64
	lagNote := ""
	ref := strings.TrimSpace(c.Opts.ReferenceRPC)
	if ref == "" {
		lagNote = "no public reference RPC was supplied"
	} else {
		refURL := rpcURL(ref)
		if strings.TrimRight(refURL, "/") == strings.TrimRight(c.rpc, "/") {
			zero := int64(0)
			lag, lagNote = &zero, "this miner reads the network's own RPC"
		} else if h, err := rpcHeight(ctx, refURL); err != nil {
			lagNote = fmt.Sprintf("the network's RPC (%s) did not answer: %s", ref, clip(err.Error(), 160))
		} else {
			l := max(0, h-*height)
			lag = &l
		}
	}
	bound, bnote := c.lagBound()
	if lag == nil {
		again := "run " + hostcmd.Miner("selftest --only C2") + " again when the network's RPC answers"
		if ref == "" {
			again = "run " + hostcmd.Miner("selftest --only C2 --reference-rpc <public RPC URL>") + " using the RPC from the signed network declaration"
		}
		return result(id, name, Unmeasured, "the node says it is "+flag+"; its lag behind the network was not measured", lagNote, again)
	}
	measured := fmt.Sprintf("%s, %d block(s) behind the network", flag, *lag)
	if bound == nil {
		if *lag == 0 && !*cu {
			return result(id, name, OK, measured, "", "")
		}
		return result(id, name, Unmeasured, measured, "no bound to judge the lag against: "+bnote, "")
	}
	if *bound == 0 {
		if *cu {
			return result(id, name, KO, measured, bnote+"; the node itself says it is behind",
				"wait for it to catch up, then run this again: "+nodeFix(c.node))
		}
		return result(id, name, OK, measured, bnote+": the lag is reported, not judged", "")
	}
	if *lag <= *bound {
		reason := ""
		if *cu {
			reason = "a node that is restarting catches up block by block; this lag still lets it answer a challenge in time"
		}
		return result(id, name, OK, measured+" (within "+bnote+")", reason, "")
	}
	return result(id, name, KO, measured, "beyond "+bnote+": a challenge read this late cannot be answered in its window",
		"wait and run again; if the lag keeps growing: "+nodeFix(c.node))
}
