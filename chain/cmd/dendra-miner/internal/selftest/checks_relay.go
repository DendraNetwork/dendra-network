package selftest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	relayclient "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const relayTimeout = 15 * time.Second

// iterate is what Python's `for k in v` walks for a decoded JSON value that is truthy: a list's items, an
// object's keys, a string's characters. A number or a boolean is not iterable: the check crashes, as the
// Python one does.
func iterate(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = pyRepr(e)
		}
		return out
	case map[string]any:
		out := make([]string, 0, len(x))
		for k := range x {
			out = append(out, k)
		}
		return out
	case string:
		out := []string{}
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	}
	panic(crash{fmt.Sprintf("TypeError: %T object is not iterable", v)})
}

// pyRepr is str(v) for the values a queue key can be.
func pyRepr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// c5Queue checks the relay's work queue for this miner.
func c5Queue(ctx context.Context, c *Ctx) Result {
	id, name := "C5", Names["C5"]
	relay := strings.TrimRight(c.Env.Get("DENDRA_RELAY", ""), "/")
	if relay == "" {
		return result(id, name, KO, "DENDRA_RELAY is empty", "a miner without a relay is never handed a job",
			"check relay in the network's signed declaration")
	}
	// The read carries the relay token: held to the transport rule before anything is sent (G76).
	if err := wire.CheckTransport(relay); err != nil {
		return result(id, name, KO, "the relay address is refused: "+clip(err.Error(), 240),
			"the relay token and the work queue would cross the network unencrypted", "declare the relay over https")
	}
	body, code, fallback, err := relayclient.ProbeListing(ctx, relay, c.MID, 3*relayTimeout, maxAnswer)
	if relayclient.ListingSuffixRefused(code) {
		reason := fmt.Sprintf("GET /list with a miner suffix returned HTTP %d", code)
		if err != nil {
			reason += ". " + clip(err.Error(), 240)
		} else if fallback != 0 {
			reason += fmt.Sprintf(". HEAD /list returned HTTP %d", fallback)
		}
		return result(id, name, Unmeasured, "the relay refused the filtered work queue", reason,
			"check that the relay and any proxy support the suffix query parameter")
	}
	if errors.Is(err, relayclient.ErrUnfilteredListing) {
		return result(id, name, Unmeasured, "the relay answered with an unfiltered work queue",
			err.Error(), "check that the proxy forwards the suffix query parameter")
	}
	if err != nil && !errors.Is(err, wire.ErrRedirect) {
		return result(id, name, KO, "the relay "+relay+" did not answer", clip(err.Error(), 240),
			"this miner learns that a job waits for it only from this queue: check the address, or ask on the network's channel")
	}
	if code == 401 || code == 403 {
		return result(id, name, KO, fmt.Sprintf("the relay refuses the work queue (GET /list -> HTTP %d)", code),
			"a miner that cannot read the queue waits forever with no error", "a current relay serves the queue to anyone: ask its operator to update")
	}
	if code != 200 {
		return result(id, name, KO, fmt.Sprintf("GET /list -> HTTP %d", code), "the queue was not served", "")
	}
	v, err := decodeBody(body)
	d := wire.Obj(v)
	if err != nil || d == nil {
		return result(id, name, KO, "GET /list answered something that is not a work queue", "", "")
	}
	mine := 0
	if req := d["req"]; truthy(req) {
		for _, k := range iterate(req) {
			if c.MID != "" && strings.HasSuffix(k, "__"+c.MID) {
				mine++
			}
		}
	}
	return result(id, name, OK, fmt.Sprintf("the work queue is readable (HTTP 200); %d request(s) for this miner in it", mine), "", "")
}

// c6Write is miner_selftest.py::c6_write, its reading part: the relay's copy of this miner's encryption key
// does not differ from the chain's. The signed re-deposit of --write is not ported yet: where the Python
// would write, this check answers unmeasured, never ok.
func c6Write(ctx context.Context, c *Ctx) Result {
	id, name := "C6", Names["C6"]
	if c.MID == "" {
		return result(id, name, Unmeasured, "no miner identity", "", "")
	}
	m := c.minerRecord()
	if m.state == "notfound" {
		return result(id, name, KO, c.MID+" is not registered (see C3): no anchored key to compare with", "", "")
	}
	if m.state != "ok" {
		return result(id, name, Unmeasured, "the anchored key was not read", m.why, "")
	}
	anchored := m.rec.EncPubkey
	if anchored == "" {
		return result(id, name, KO, "no encryption key is anchored on chain for "+c.MID,
			"clients seal every job to the key the chain anchors for the miner; with none, no job can be sealed to this one",
			"review "+hostcmd.Dendrad("tx jobs rotate-miner-keys --help")+" with the owner before anchoring a key")
	}
	relay := strings.TrimRight(c.Env.Get("DENDRA_RELAY", ""), "/")
	if relay == "" {
		return result(id, name, Unmeasured, "DENDRA_RELAY is empty (see C5)", "", "")
	}
	code, raw, err := httpGet(ctx, relay+"/pub/"+c.MID, nil, relayTimeout)
	if err != nil {
		return result(id, name, Unmeasured, "the relay did not answer the read of this miner's key", clip(err.Error(), 240), "")
	}
	var before string
	switch code {
	case 200:
		v, _ := decodeBody(raw)
		stored, ok := wire.Obj(v)["pub"].(string)
		if !ok {
			return result(id, name, KO, "the relay's pub/"+c.MID+" is not a key record; nothing was written",
				"clients cross-check the relay's copy against the chain", "")
		}
		if strings.ToLower(stored) != strings.ToLower(anchored) {
			return result(id, name, KO, "the relay serves a different key for "+c.MID+" than the chain anchors; nothing was written",
				"clients cross-check the relay's copy against the chain and refuse a mismatch; this check never writes over it",
				"check the miner's logs for the key deposit at startup")
		}
		before = "the relay's copy equals the chain's"
		if !c.Opts.Write {
			return result(id, name, OK, before+"; nothing was written",
				"the read confirmed that the relay's copy matches the chain", "")
		}
	case 404:
		before = "the relay held no copy (a cache it forgets after its retention, or the start-up deposit was refused)"
		if !c.Opts.Write {
			return result(id, name, OK, before+"; nothing was written",
				"clients use the key anchored on chain. Check the miner's logs for the key deposit at startup", "")
		}
	default:
		return result(id, name, KO, fmt.Sprintf("the relay answered HTTP %d to a read of pub/%s; nothing was written", code, c.MID), "", "")
	}
	return result(id, name, Unmeasured, before+"; the signed write was not measured: it is not ported to Go yet",
		"the signed re-deposit needs the identity's relay signer, which this version does not hand to the self-test", "")
}
