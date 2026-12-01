package selftest

import (
	"context"
	"fmt"
	"strconv"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The message types the presence search reads (final_season_chain.py::AVAIL_ACTION,
// miner_selftest.py::CREATE_ACTION).
const (
	availAction  = "/dendra.jobs.v1.MsgProveAvailability"
	createAction = "/dendra.jobs.v1.MsgCreateMiner"
)

// presenceMaxPages bounds the load the check puts on the node it reads (miner_selftest.py::PRESENCE_MAX_PAGES):
// two windows hold about two proofs per registered miner, and a search that would need more says so.
const presenceMaxPages = 20

// requireIndexFrom is final_season_chain.py::require_index_from: a node whose history does not reach back to
// first is refused for that search, since a search there would find nothing and look like a success.
func requireIndexFrom(ctx context.Context, rpc string, first int64) error {
	st, err := rpcStatus(ctx, rpc)
	if err != nil {
		return err
	}
	si, ok := st["sync_info"].(map[string]any)
	if !ok {
		if _, present := st["sync_info"]; !present {
			return chainUnreadable{"status without earliest_block_height: sync_info"}
		}
		panic(crash{"AttributeError: sync_info is not an object"})
	}
	var earliest int64
	if v := si["earliest_block_height"]; truthy(v) {
		n, err := pyInt(v)
		if err != nil {
			return chainUnreadable{"status without earliest_block_height: " + err.Error()}
		}
		earliest = n
	}
	if earliest == 0 || earliest > max(1, first) {
		return chainUnreadable{fmt.Sprintf("this node's history starts at block %d, after block %d: a search there would "+
			"find nothing and look like a success", earliest, first)}
	}
	return nil
}

// zeroInt is int(v or 0) of the Python readers: a falsy value is 0; an int() refusal is a failed reading.
func zeroInt(v any) (int64, error) {
	if !truthy(v) {
		return 0, nil
	}
	return pyInt(v)
}

// messages is ((t.get("tx") or {}).get("body") or {}).get("messages") or [], each message an object. Where the
// Python raises (a `tx` or `body` that is not an object and not empty, `messages` that are not a list and not
// empty, a message that is not an object: `.get` or the loop fails), the reading failed, and this says so: a
// transaction that was not read is never a transaction without a proof.
func messages(t wire.Object) ([]any, error) {
	tx := t["tx"]
	if !truthy(tx) {
		return nil, nil
	}
	txo, ok := tx.(map[string]any)
	if !ok {
		return nil, chainUnreadable{"a transaction whose tx is not an object"}
	}
	body := txo["body"]
	if !truthy(body) {
		return nil, nil
	}
	bo, ok := body.(map[string]any)
	if !ok {
		return nil, chainUnreadable{"a transaction whose body is not an object"}
	}
	raw := bo["messages"]
	if !truthy(raw) {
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

func minerOf(m wire.Object) string {
	if v := m["miner_id"]; truthy(v) {
		return pyStr(v)
	}
	return pyStr(m["minerId"])
}

// searchTxs walks the pages of one transaction search (final_season_chain.py::_cli, _total_count, _pages_done),
// calling each for every transaction served, and refuses a search that does not end within maxPages. A
// transaction that is not an object fails the reading, as `t.get` raises in the Python.
func searchTxs(node, query string, maxPages int, each func(wire.Object) error) error {
	served := 0
	for page := 1; page <= maxPages; page++ {
		v, err := cliJSON([]string{"query", "txs", "--query", query, "--page", strconv.Itoa(page), "--limit", "100"}, node)
		if err != nil {
			return err
		}
		d, ok := v.(map[string]any)
		if !ok {
			panic(crash{"AttributeError: the search answer is not an object"})
		}
		var txs []any
		if truthy(d["txs"]) {
			if txs, ok = d["txs"].([]any); !ok {
				return chainUnreadable{"the search answer's txs is not a list"}
			}
		}
		served += len(txs)
		for _, t := range txs {
			o, ok := t.(map[string]any)
			if !ok {
				return chainUnreadable{"a transaction that is not an object"}
			}
			if err := each(o); err != nil {
				return err
			}
		}
		raw, present := d["total_count"]
		if !present {
			return chainUnreadable{"search answer without a total_count (KeyError)"}
		}
		total, err := pyInt(raw)
		if err != nil {
			return chainUnreadable{"search answer without a total_count (" + err.Error() + ")"}
		}
		if int64(served) >= total {
			return nil
		}
		if len(txs) == 0 {
			return chainUnreadable{fmt.Sprintf("search %q: an empty page after %d of the %d matches the index counts", clip(query, 60), served, total)}
		}
	}
	return chainUnreadable{fmt.Sprintf("search did not end after %d pages", maxPages)}
}

// presenceProofs is final_season_chain.py::presence_proofs, its windows only: the distinct availability
// windows each miner proved by a transaction the chain accepted in [first, last].
func presenceProofs(node string, first, last, epochBlocks int64) (map[string]map[int64]bool, error) {
	if epochBlocks <= 0 {
		return nil, chainUnreadable{"avail_epoch_blocks is 0 on this chain"}
	}
	q := fmt.Sprintf("message.action='%s' AND tx.height>=%d AND tx.height<=%d", availAction, first, last)
	seen := map[string]map[int64]bool{}
	err := searchTxs(node, q, presenceMaxPages, func(t wire.Object) error {
		code, err := zeroInt(t["code"])
		if err != nil {
			return chainUnreadable{"a transaction with an unreadable code"}
		}
		if code != 0 {
			return nil
		}
		h, err := zeroInt(t["height"])
		if err != nil {
			return chainUnreadable{"a transaction with an unreadable height"}
		}
		if h < first || h > last {
			return nil
		}
		msgs, err := messages(t)
		if err != nil {
			return err
		}
		for _, raw := range msgs {
			m := wire.Obj(raw)
			if m["@type"] != availAction {
				continue
			}
			if mid := minerOf(m); mid != "" {
				if seen[mid] == nil {
					seen[mid] = map[int64]bool{}
				}
				seen[mid][h/epochBlocks] = true
			}
		}
		return nil
	})
	return seen, err
}

// registrationHeight is miner_selftest.py::registration_height: the height of the accepted MsgCreateMiner of
// mid in [first, last], or nil; filtered on the miner_id in the message, never on an event attribute.
func registrationHeight(node, mid string, first, last int64) (*int64, error) {
	q := fmt.Sprintf("message.action='%s' AND tx.height>=%d AND tx.height<=%d", createAction, first, last)
	var found *int64
	err := searchTxs(node, q, presenceMaxPages, func(t wire.Object) error {
		code, err := zeroInt(t["code"])
		if err != nil {
			return chainUnreadable{fmt.Sprintf("transaction with an unreadable code: %v", t["code"])}
		}
		if code != 0 {
			return nil
		}
		h, err := zeroInt(t["height"])
		if err != nil {
			return chainUnreadable{"a transaction with an unreadable height"}
		}
		if h < first || h > last {
			return nil
		}
		msgs, err := messages(t)
		if err != nil {
			return err
		}
		for _, raw := range msgs {
			m := wire.Obj(raw)
			if m["@type"] == createAction && minerOf(m) == mid {
				if found == nil || h > *found {
					hh := h
					found = &hh
				}
			}
		}
		return nil
	})
	return found, err
}

// lastAttempt is miner_selftest.py::_last_attempt: the daemon's last proof attempt, from blocks.presence.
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
	if truthy(p["why"]) {
		why = ": " + pyStr(p["why"])
	}
	res := "?"
	if v, ok := p["result"]; ok {
		res = pyStr(v)
	}
	return fmt.Sprintf(" The daemon's last attempt (%s): %s%s.", ago, res, why)
}

// c4Presence is miner_selftest.py::c4_presence: an accepted availability proof in the window that contains the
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
	if c.minerRecord().state == "notfound" {
		return result(id, name, KO, c.MID+" is not registered (see C3): it cannot be present", "", "")
	}
	var h int64
	if _, height := c.readStatus(); height != nil {
		h = *height
	} else if h, err = rpcHeight(ctx, c.rpc); err != nil {
		return result(id, name, Unmeasured, "the current height was not read", clip(err.Error(), 240), "")
	}
	e := floorDiv(h, eb)
	first := max(0, (e-1)*eb)
	if err := requireIndexFrom(ctx, c.rpc, max(1, first)); err != nil {
		return result(id, name, Unmeasured, fmt.Sprintf("this node's history does not reach block %d", first), clip(err.Error(), 300),
			"a node restored by state sync keeps no history before its snapshot: this reads again once two windows have passed")
	}
	windows, err := presenceProofs(c.node, first, h, eb)
	if err != nil {
		return result(id, name, Unmeasured, fmt.Sprintf("the availability proofs of blocks [%d, %d] were not read", first, h),
			clip(err.Error(), 240), "")
	}
	if windows[c.MID] != nil {
		return result(id, name, OK, fmt.Sprintf("present: an accepted availability proof in blocks [%d, %d] (windows %d and %d of %d blocks)",
			first, h, e-1, e, eb), "", "")
	}
	reg, err := registrationHeight(c.node, c.MID, first, h)
	if err != nil {
		return result(id, name, Unmeasured, fmt.Sprintf("no proof in blocks [%d, %d]; the registration search failed", first, h),
			clip(err.Error(), 240), "")
	}
	if reg != nil && floorDiv(*reg, eb)+1 >= e {
		return result(id, name, OK, fmt.Sprintf("newcomer's grace: registered at block %d, present through window %d without a proof "+
			"(presence.go::minerPresentAt)", *reg, floorDiv(*reg, eb)+1), "", "")
	}
	return result(id, name, KO, fmt.Sprintf("no accepted availability proof for %s in blocks [%d, %d]", c.MID, first, h),
		"the chain draws only present miners for work and juries: an absent miner gets nothing."+lastAttempt(c),
		"docker compose -p dendra-miner logs miner | grep -i availability")
}

// floorDiv is Python's //, which rounds toward minus infinity.
func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}
