package selftest

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Search for availability proofs and miner registrations by message type.
const (
	availAction  = "/dendra.jobs.v1.MsgProveAvailability"
	createAction = "/dendra.jobs.v1.MsgCreateMiner"
)

// presenceMaxPages bounds the load the check puts on the node it reads:
// two windows hold about two proofs per registered miner, and a search that would need more says so.
const presenceMaxPages = 20

// messages rejects malformed transactions so an unread proof cannot look absent.
func messages(t wire.Object) ([]any, error) {
	for _, key := range []string{"tx", "body"} {
		raw, present := t[key]
		if !present {
			return nil, nil
		}
		t = wire.Obj(raw)
		if t == nil {
			return nil, chainUnreadable{"transaction without a valid " + key}
		}
	}
	raw, present := t["messages"]
	if !present {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, chainUnreadable{"a transaction whose messages are not a list"}
	}
	for _, m := range list {
		if _, ok := m.(map[string]any); !ok {
			return nil, chainUnreadable{"a transaction with a message that is not an object"}
		}
	}
	return list, nil
}

// searchTxs returns the latest accepted height for one miner, or zero for no match.
func searchTxs(node, action, miner string, first, last int64) (int64, error) {
	q := fmt.Sprintf("message.action='%s' AND tx.height>=%d AND tx.height<=%d", action, first, last)
	var served, previousTotal, latest int64
	for page := 1; page <= presenceMaxPages; page++ {
		v, err := cliJSON([]string{"query", "txs", "--query", q, "--page", strconv.Itoa(page), "--limit", "100"}, node)
		if err != nil {
			return 0, err
		}
		d, ok := v.(map[string]any)
		if !ok {
			return 0, chainUnreadable{"the search answer is not an object"}
		}
		raw, present := d["txs"]
		txs, ok := raw.([]any)
		if present && !ok {
			return 0, chainUnreadable{"the search answer's txs is not a list"}
		}
		total, ok := wire.Uint63(d["total_count"])
		served += int64(len(txs))
		if !ok || served > total || total < previousTotal {
			return 0, chainUnreadable{"inconsistent transaction count"}
		}
		// The index can add recent blocks while we read the pages.
		previousTotal = total
		for _, t := range txs {
			o, ok := t.(map[string]any)
			if !ok {
				return 0, chainUnreadable{"a transaction that is not an object"}
			}
			code, ok := wire.UintValue(o["code"])
			if !ok || code > math.MaxUint32 {
				return 0, chainUnreadable{"a transaction with an unreadable code"}
			}
			if code != 0 {
				continue
			}
			h, ok := wire.Uint63(o["height"])
			if !ok || h == 0 {
				return 0, chainUnreadable{"a transaction with an unreadable height"}
			}
			if h < first || h > last {
				continue
			}
			msgs, err := messages(o)
			if err != nil {
				return 0, err
			}
			found := false
			for _, raw := range msgs {
				m := wire.Obj(raw)
				if m["@type"] != action {
					continue
				}
				id, present := m["miner_id"]
				alt, other := m["minerId"]
				if !present {
					id = alt
				}
				mid := wire.Text(id)
				if present && other || mid == "" || strings.TrimSpace(mid) != mid {
					return 0, chainUnreadable{"a message with an unreadable miner id"}
				}
				if mid == miner {
					latest = max(latest, h)
				}
				found = true
			}
			if !found {
				return 0, chainUnreadable{"transaction without the requested message"}
			}
		}
		if served == total {
			return latest, nil
		}
		if len(txs) == 0 {
			return 0, chainUnreadable{fmt.Sprintf("search %q: an empty page after %d of the %d matches the index counts", clip(q, 60), served, total)}
		}
	}
	return 0, chainUnreadable{fmt.Sprintf("search did not end after %d pages", presenceMaxPages)}
}

func lastAttempt(c *Ctx) string {
	doc, _ := c.heartbeat()
	p := block(doc, "presence")
	if p == nil {
		return ""
	}
	ago := "at an unread time"
	if when, ok := whole(p["at"]); ok {
		ago = fmt.Sprintf("%d s ago", c.now().Unix()-when)
	}
	why := ""
	if s := wire.Text(p["why"]); s != "" {
		why = ": " + s
	}
	res := orText(wire.Text(p["result"]), "?")
	return fmt.Sprintf(" The daemon's last attempt (%s): %s%s.", ago, res, why)
}

// c4Presence requires an accepted availability proof in the window that contains the
// current block or the one before it (presence.go::minerPresentAt), or a newcomer's grace.
func c4Presence(ctx context.Context, c *Ctx) Result {
	id, name := "C4", Names["C4"]
	p, why := c.Params()
	if p == nil {
		return result(id, name, Unmeasured, "the jobs params were not read", why, nodeFix(c.node))
	}
	eb, err := paramInt(p, "avail_epoch_blocks")
	if err != nil {
		return result(id, name, Unmeasured, "avail_epoch_blocks is not an integer", err.Error(), "")
	}
	if eb == 0 {
		return result(id, name, OK, "presence is disarmed: avail_epoch_blocks is 0 (proto3 omits it at zero)",
			"the chain does not measure presence, so it filters no draw on it (presence.go::minerPresentAt)", "")
	}
	if c.MID == "" {
		return result(id, name, Unmeasured, "no miner identity to look for", "", "")
	}
	registration := c.minerRecord().state
	if registration == "notfound" {
		return result(id, name, KO, c.MID+" is not registered (see C3): it cannot be present", "", "")
	}
	st, err := rpcStatus(ctx, c.rpc)
	if err != nil {
		return result(id, name, Unmeasured, "the current height was not read", clip(err.Error(), 240), "")
	}
	h, syncing := statusFields(st)
	earliest, ok := wire.Uint63(wire.Obj(st["sync_info"])["earliest_block_height"])
	if h == nil || !ok || earliest == 0 || earliest > *h {
		return result(id, name, Unmeasured, "the range of retained blocks was not read", "", "")
	}
	e := *h / eb
	// Even a genesis registration covers windows zero and one (minerPresentAt).
	if e <= 1 && registration == "ok" {
		return result(id, name, OK, "newcomer's grace covers every registered miner in the first two windows", "", "")
	}
	first := max(int64(1), (e-1)*eb)
	from := max(first, earliest)
	for attempt := 0; attempt < 2; attempt++ {
		proof, err := searchTxs(c.node, availAction, c.MID, from, *h)
		if err != nil {
			return result(id, name, Unmeasured, fmt.Sprintf("the availability proofs of blocks [%d, %d] were not read", from, *h), clip(err.Error(), 240), "")
		}
		if proof > 0 {
			return result(id, name, OK, fmt.Sprintf("present: an accepted availability proof at block %d in window %d", proof, proof/eb), "", "")
		}
		reg, err := searchTxs(c.node, createAction, c.MID, from, *h)
		if err != nil {
			return result(id, name, Unmeasured, "the registration search failed", clip(err.Error(), 240), "")
		}
		if reg > 0 {
			return result(id, name, OK, fmt.Sprintf("newcomer's grace: registered at block %d, present through window %d without a proof", reg, uint64(reg/eb)+1), "", "")
		}
		// A retained proof counts, but a partial history cannot establish absence.
		if earliest > first || syncing == nil || *syncing {
			return result(id, name, Unmeasured, "the node has incomplete history for the presence check", "", "")
		}
		if attempt == 0 {
			// A committed transaction can take a few seconds to enter the index.
			sleepCtx(ctx, 3*time.Second)
			if ctx.Err() != nil {
				return result(id, name, Unmeasured, "stopped", "", "")
			}
		}
	}
	return result(id, name, KO, fmt.Sprintf("no accepted availability proof for %s in blocks [%d, %d]", c.MID, first, *h),
		"the chain draws only present miners for work and juries: an absent miner gets nothing."+lastAttempt(c),
		"check the miner's logs for availability proofs")
}
