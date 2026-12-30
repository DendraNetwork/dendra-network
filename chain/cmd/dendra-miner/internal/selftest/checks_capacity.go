package selftest

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Fields shared with the capacity sender.
const (
	payNote             = capacity.PayNote
	capacitySent        = "sent"
	capacityAbsent      = "absent"
	capacityStatusEnv   = "DENDRA_CAPACITY_STATUS_FILE"
	capacityStatusFile  = "/tmp/dendra-capacity-status.json"
	capacityLogs        = "read the capacity task in the miner's logs"
	capacityNoURLFix    = "check capacity_url in the network's signed declaration"
	capacityStaleAfter  = 24 * time.Hour // Registry reports expire after one day.
	capacityReadTimeout = 15 * time.Second
)

var capacityRetried = map[string]bool{"unread": true, "refused": true, "unreachable": true, "error": true}

func registryURL(env Env) (string, string) {
	return capacity.RegistryURL(env)
}

// senderRound is the last round of the capacity sender, with a
// string outcome and a whole `at`, or nil.
func senderRound(env Env) wire.Object {
	path := env.Or(capacityStatusEnv, capacityStatusFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	v, err := decodeText(b)
	d := wire.Obj(v)
	if err != nil || d == nil {
		return nil
	}
	if _, ok := d["outcome"].(string); !ok {
		return nil
	}
	if _, ok := whole(d["at"]); !ok {
		return nil
	}
	return d
}

func senderWords(env Env, now time.Time) string {
	d := senderRound(env)
	if d == nil {
		return "the miner has recorded no capacity report attempt yet"
	}
	at, _ := whole(d["at"])
	age := max(0, now.Unix()-at)
	return fmt.Sprintf("the miner's own sender, %d min ago: %s (%s)", age/60, d["outcome"], clip(wire.Text(d["why"]), 200))
}

func capacityFix(env Env, sentFix string) string {
	u, why := registryURL(env)
	if u == "" {
		return "the miner's own sender cannot send it: " + why + "; " + capacityNoURLFix
	}
	d := senderRound(env)
	if d == nil {
		return "the miner sends reports automatically after startup. " + capacityLogs
	}
	outcome, last := d["outcome"].(string), clip(oneLine(wire.Text(d["why"])), 200)
	switch {
	case outcome == capacitySent:
		return sentFix
	case outcome == capacityAbsent:
		return "the miner retries automatically and can submit once the chain registers this identity"
	case capacityRetried[outcome]:
		return "the miner retries automatically (last attempt: " + outcome + ", " + last + "). " + capacityLogs
	}
	return "the miner's last attempt was " + outcome + " (" + last + "). " + capacityLogs
}

// c8Capacity checks that the registry has a fresh signed report attributed to this identity on chain.
func c8Capacity(ctx context.Context, c *Ctx) Result {
	id, name := "C8", Names["C8"]
	now := c.now()
	senderURL, senderWhy := registryURL(c.Env)
	u := strings.TrimSpace(c.Opts.CapacityURL)
	if u == "" {
		u = senderURL
	}
	// A whitespace-only --node-id is explicit. Trimming it must not select an environment fallback.
	if c.Opts.InventoryError != "" {
		return result(id, name, Unmeasured, "the capacity inventory was not read", payNote, c.Opts.InventoryError)
	}
	nodeID := c.Opts.NodeID
	if nodeID == "" {
		nodeID = c.Env["DENDRA_SIGN_KEY"]
	}
	nodeID = strings.TrimSpace(nodeID)
	if u == "" {
		return result(id, name, KO, "no public capacity registry address: "+senderWhy,
			payNote, capacityNoURLFix)
	}
	if nodeID == "" {
		return result(id, name, Unmeasured, "no node name to look for (the kit's MINER_ID)", "", "")
	}
	words := func() string { return senderWords(c.Env, now) }
	stale := func() Result {
		return result(id, name, KO, nodeID+": the report is stale",
			payNote+"; "+words(), capacityFix(c.Env, capacityLogs))
	}
	last := senderRound(c.Env)
	if code, ok := whole(last["http_code"]); ok && code == http.StatusNotFound {
		return result(id, name, Unmeasured, "the network's capacity registry was unavailable at the last attempt (HTTP 404)", payNote, "")
	}
	proven, provenOK := last["proven"].(bool)
	sentAt, sentOK := whole(last["sent_at"])
	if provenOK && sentOK {
		if now.Sub(time.Unix(sentAt, 0)) > capacityStaleAfter {
			return stale()
		}
		if proven {
			return result(id, name, OK, nodeID+": fresh, and the registry proved it signed by its operator", payNote+"; "+words(), "")
		}
		return result(id, name, KO, nodeID+": fresh but not attributed on chain",
			payNote+". The registry did not prove the signature of the last report.",
			capacityFix(c.Env, capacityLogs))
	}
	if c.Opts.PrivateCapacity {
		return result(id, name, Unmeasured, "no recent signed capacity acknowledgement", payNote+"; "+words(), "")
	}

	code, body, err := httpGet(ctx, u, nil, capacityReadTimeout)
	if err == nil && code == http.StatusNotFound {
		return result(id, name, Unmeasured, "the network does not expose a readable capacity registry (HTTP 404)", payNote, "")
	}
	if err != nil || code != 200 {
		what := fmt.Sprintf("HTTP %d", code)
		if err != nil {
			what = err.Error()
		}
		return result(id, name, Unmeasured, "the registry "+u+" was not read ("+what+")", payNote+"; "+words(), "")
	}
	v, _ := decodeBody(body)
	nodes, ok := wire.Obj(v)["nodes"].([]any)
	if !ok {
		return result(id, name, Unmeasured, "the registry answered without a list of nodes", "", "")
	}
	var rows []any
	for _, r := range nodes {
		if row := wire.Obj(r); row != nil {
			if s, ok := row["node_id"].(string); ok && s == nodeID {
				rows = append(rows, r)
			}
		}
	}
	if len(rows) == 0 {
		return result(id, name, KO, "no line for "+nodeID+" in the registry", payNote+"; "+words(),
			capacityFix(c.Env, capacityLogs))
	}
	live, allStale := false, true
	for _, r := range rows {
		reg, st := capacityFlags(r)
		if reg == nil || st == nil {
			return result(id, name, Unmeasured, "the line of "+nodeID+" carries no readable registered_onchain / stale flag", "", "")
		}
		live = live || (*reg && !*st)
		allStale = allStale && *st
	}
	if live {
		return result(id, name, OK, nodeID+": fresh, and attributed to the operator the chain records", payNote+"; "+words(), "")
	}
	if allStale {
		return stale()
	}
	return result(id, name, KO, nodeID+": fresh but not attributed on chain",
		payNote+". The registry verifies signatures against the operator the chain records for this miner.",
		capacityFix(c.Env, capacityLogs))
}
