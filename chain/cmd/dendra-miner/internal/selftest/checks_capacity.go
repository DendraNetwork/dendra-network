package selftest

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The capacity sender's words (capacity_sender.py: PAY_NOTE, `SENT`, `ABSENT`, STATUS_FILE_ENV, STATUS_FILE_DEFAULT).
const (
	payNote             = "the season pays nothing to an identity without a signed capacity report"
	capacitySent        = "sent"
	capacityAbsent      = "absent"
	capacityStatusEnv   = "DENDRA_CAPACITY_STATUS_FILE"
	capacityStatusFile  = "/tmp/dendra-capacity-status.json"
	capacityLogs        = "docker compose -p dendra-miner logs miner | grep capacity"
	capacitySendNow     = "bash deploy/testnet-miner/publish-capacity.sh"
	capacityNoURLFix    = "re-run deploy/join.sh, which writes DENDRA_CAPACITY_URL into the miner kit's .env, or set it there; then: docker compose -p dendra-miner up -d miner"
	capacityStaleAfter  = 24 * time.Hour // capacity_server.py::STALE_S, its default (miner_selftest.py::CAPACITY_STALE_S)
	capacityReadTimeout = 15 * time.Second
)

// capacityRetried are the rounds the sender repeats by itself (miner_selftest.py::CAPACITY_RETRIED).
var capacityRetried = map[string]bool{"unread": true, "refused": true, "unreachable": true, "error": true}

var (
	localNames    = map[string]bool{"host.docker.internal": true, "localhost": true, "0.0.0.0": true, "::1": true, "[::1]": true}
	schemePrefix  = regexp.MustCompile(`^[a-z]+://`)
	portSuffix    = regexp.MustCompile(`:[0-9]+$`)
	pathSuffix    = regexp.MustCompile(`/.*$`)
	localPrefixes = func() []string {
		p := []string{"127.", "10.", "192.168."}
		for n := 16; n < 32; n++ {
			p = append(p, fmt.Sprintf("172.%d.", n))
		}
		return p
	}()
)

// hostOf is capacity_sender.py::host_of, the same three substitutions in the same order.
func hostOf(u string) string {
	s := schemePrefix.ReplaceAllString(u, "")
	s = portSuffix.ReplaceAllString(s, "")
	return pathSuffix.ReplaceAllString(s, "")
}

// isLocalHost is capacity_sender.py::is_local_host.
func isLocalHost(host string) bool {
	if localNames[host] {
		return true
	}
	for _, p := range localPrefixes {
		if strings.HasPrefix(host, p) {
			return true
		}
	}
	return !strings.ContainsAny(host, ".:")
}

// plain is capacity_sender.py::_plain: every space and double quote removed.
func plain(v string) string {
	return strings.Map(func(r rune) rune {
		if pySpace(r) || r == '"' {
			return -1
		}
		return r
	}, v)
}

// registryURL is capacity_sender.py::registry_url: DENDRA_CAPACITY_URL, or a URL derived from DENDRA_NODE's
// host; "" with the reason when neither gives a public https one.
func registryURL(env Env) (string, string) {
	u, node := plain(env["DENDRA_CAPACITY_URL"]), plain(env["DENDRA_NODE"])
	if u == "" && node != "" {
		host := hostOf(node)
		if host == "" {
			return "", "DENDRA_NODE is present but carries no host"
		}
		if isLocalHost(host) {
			return "", "DENDRA_NODE points at a local node (" + host + "), which cannot be the public capacity registry; " +
				"the kit's .env needs DENDRA_CAPACITY_URL (deploy/join.sh writes it)"
		}
		u = "https://" + host + "/capacity"
	}
	if u == "" {
		return "", "no registry address: neither DENDRA_CAPACITY_URL nor DENDRA_NODE is set"
	}
	if isLocalHost(hostOf(u)) {
		return "", "the capacity registry URL points at a local host (" + u + "), which nothing outside this machine reaches"
	}
	if !strings.HasPrefix(strings.ToLower(u), "https://") {
		return "", "the capacity registry URL is not https (" + u + "): a signed report sent unencrypted can be captured " +
			"and posted again; the kit's .env needs DENDRA_CAPACITY_URL=https://<host>/capacity"
	}
	return u, ""
}

// senderRound is miner_selftest.py::capacity_sender_round: the last round of the capacity sender, with a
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
		return "the miner's own sender (capacity_sender.py) has reported no round yet: its first comes a minute after the miner starts"
	}
	at, _ := whole(d["at"])
	age := max(0, now.Unix()-at)
	return fmt.Sprintf("the miner's own sender, %d min ago: %s (%s)", age/60, d["outcome"], clip(pyStr(d["why"]), 200))
}

// capacityFix is miner_selftest.py::capacity_fix.
func capacityFix(env Env, sentFix string) string {
	u, why := registryURL(env)
	if u == "" {
		return "the miner's own sender cannot send it: " + why + "; " + capacityNoURLFix
	}
	d := senderRound(env)
	if d == nil {
		return "the miner's own sender reports its first round a minute after the miner starts (" + capacityLogs + "); to send one now: " + capacitySendNow
	}
	outcome, last := d["outcome"].(string), clip(oneLine(pyStr(d["why"])), 200)
	switch {
	case outcome == capacitySent:
		return sentFix
	case outcome == capacityAbsent:
		return "the miner sends it by itself once the chain records this identity, then every hour (" + capacityLogs + "); to send one now: " + capacitySendNow
	case capacityRetried[outcome]:
		return "the miner's own sender tries again by itself (last round: " + outcome + ", " + last + "; " + capacityLogs + "); to send one now: " + capacitySendNow
	}
	return "the miner's own sender cannot send it until this is fixed (last round: " + outcome + ", " + last + "); then: " +
		capacitySendNow + "; its log: " + capacityLogs
}

// c8Capacity is miner_selftest.py::c8_capacity: this identity's signed capacity report is in the registry,
// attributed on chain and fresh.
func c8Capacity(ctx context.Context, c *Ctx) Result {
	id, name := "C8", Names["C8"]
	now := c.now()
	senderURL, senderWhy := registryURL(c.Env)
	u := strings.TrimSpace(c.Opts.CapacityURL)
	if u == "" {
		u = senderURL
	}
	// (opts.node_id or env.get("DENDRA_SIGN_KEY", "")).strip(): a --node-id of spaces is given, and empty once
	// stripped; it does not fall back to the environment.
	nodeID := c.Opts.NodeID
	if nodeID == "" {
		nodeID = c.Env["DENDRA_SIGN_KEY"]
	}
	nodeID = strings.TrimFunc(nodeID, pySpace)
	if u == "" {
		return result(id, name, KO, "no public capacity registry address: "+senderWhy,
			payNote+", and the miner's own sender sends nothing without this address", capacityNoURLFix)
	}
	if nodeID == "" {
		return result(id, name, Unmeasured, "no node name to look for (the kit's MINER_ID)", "", "")
	}
	words := func() string { return senderWords(c.Env, now) }
	stale := func() Result {
		return result(id, name, KO, nodeID+": the report is stale",
			"the registry stops counting a report after a day, and "+payNote+"; "+words(),
			capacityFix(c.Env, "the miner resends it every hour: read why it did not ("+capacityLogs+"); to send one now: "+capacitySendNow))
	}
	last := senderRound(c.Env)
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
			"the registry did not prove the signature of the last report, and "+payNote+"; "+words(),
			capacityFix(c.Env, capacitySendNow+"   (it signs inside the miner container); the miner's own sender: "+capacityLogs))
	}
	code, body, err := httpGet(ctx, u, nil, capacityReadTimeout)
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
			capacityFix(c.Env, "the last round of the miner's own sender was sent, and the registry shows no line for it yet: "+
				"read the next round ("+capacityLogs+"); to send one now: "+capacitySendNow))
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
		"only a report signed by the operator the chain records for this miner enters the verified count, and "+payNote+"; "+words(),
		capacityFix(c.Env, capacitySendNow+"   (it signs inside the miner container); the miner's own sender: "+capacityLogs))
}
