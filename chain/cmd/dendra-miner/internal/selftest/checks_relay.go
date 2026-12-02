package selftest

import (
	"context"
	"fmt"
	"strings"
	"time"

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

// c5Queue is miner_selftest.py::c5_queue: the relay's queue (GET /list) is readable.
func c5Queue(ctx context.Context, c *Ctx) Result {
	id, name := "C5", Names["C5"]
	relay := strings.TrimRight(c.Env.Get("DENDRA_RELAY", ""), "/")
	if relay == "" {
		return result(id, name, KO, "DENDRA_RELAY is empty", "a miner without a relay is never handed a job",
			"re-run deploy/join.sh: it writes DENDRA_RELAY into the miner kit's .env")
	}
	// The read carries the relay token: held to the transport rule before anything is sent (G76).
	if err := wire.CheckTransport(relay); err != nil {
		return result(id, name, KO, "the relay address is refused: "+clip(err.Error(), 240),
			"the relay token and the work queue would cross the network unencrypted", "declare the relay over https")
	}
	hdr := map[string]string{}
	if t := c.Env["DENDRA_RELAY_TOKEN"]; t != "" {
		hdr["X-Dendra-Token"] = t
	}
	code, body, err := httpGetWith(ctx, wire.NetworkClient(3*relayTimeout, nil), relay+"/list", hdr, relayTimeout)
	if err != nil {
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
			"dendrad tx jobs rotate-miner-keys "+c.MID+" --new-enc-pubkey <the daemon's key>")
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
				"find who wrote it before anything else: the daemon deposits its key at start (docker compose -p dendra-miner logs miner | grep pubkey)")
		}
		before = "the relay's copy equals the chain's"
		if !c.Opts.Write {
			return result(id, name, OK, before+"; nothing was written",
				"read only: the signed write path is tested on request (miner_health.sh --write)", "")
		}
	case 404:
		before = "the relay held no copy (a cache it forgets after its retention, or the start-up deposit was refused)"
		if !c.Opts.Write {
			return result(id, name, OK, before+"; nothing was written",
				"clients seal every job to the key the chain anchors; the relay's copy is only cross-checked. "+
					"To put it back, signed: bash deploy/testnet-miner/miner_health.sh --write", "")
		}
	default:
		return result(id, name, KO, fmt.Sprintf("the relay answered HTTP %d to a read of pub/%s; nothing was written", code, c.MID), "", "")
	}
	return result(id, name, Unmeasured, before+"; the signed write was not measured: it is not ported to Go yet",
		"the signed re-deposit needs the identity's relay signer, which this version does not hand to the self-test", "")
}
