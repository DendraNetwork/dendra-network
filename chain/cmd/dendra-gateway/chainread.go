package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// The chain's facts, read from the node. Every read goes to the node's REST (port 1317) and
// CometBFT RPC, over kept-alive connections: one `dendrad query` is a process, and the gateway
// asks before every submission, every settlement wait and every poll of a transaction. Only the
// signing and broadcast of a transaction (and the one read of a key's address) still run dendrad.
// DENDRA_CHAIN_READ=cli forces the CLI path everywhere; there is no automatic fallback, a
// read that fails over REST is a failed read, exactly as it is on the CLI.
const (
	chainReadEnv  = "DENDRA_CHAIN_READ"
	restURLEnv    = "DENDRA_REST_URL"
	rpcURLEnv     = "DENDRA_RPC_URL"
	jobsPath      = "/dendra/jobs/v1/"
	bankBalances  = "/cosmos/bank/v1beta1/balances/"
	paramsTTLS    = 60 * time.Second
	maxAnswerBody = 64 << 20 // only stops a runaway answer; a 500-row page is far below this
)

// chainClient holds what every chain read and every transaction shares: the configuration, a
// log sink, the cached chain id, the cached params and the HTTP client of the REST reads.
type chainClient struct {
	historyReader     workloadbudget.Reader
	auditRefundReader workloadbudget.AuditRefundReader // Serialized by the private signer budget lock.
	cfg               *config
	logf              func(string, ...any)
	stopping          context.Context // Set before serving requests.

	http *http.Client

	mu                sync.Mutex
	declarationCursor string // Owned by the public declaration worker.
	refundCursor      string // Serialized by the private signer budget lock.
	chainIDv          string
	params            map[string]any
	paramsAt          time.Time
	noteAt            time.Time

	settleLife time.Duration // how long a settlement may wait for its block; 0 is settleLifetime, and only the tests set it

	// readUnit is the length of one "second" of a read timeout; zero means a second. Only the
	// tests shorten it, to bound a silent node in milliseconds.
	readUnit time.Duration

	// The work models in force (model_id.go::workModels), kept for paramsTTLS like the params.
	workRows []modelInfo
	workAt   time.Time

	// The address of each signing key, read once (fromAddress): a key does not change address
	// while the process runs.
	addrs map[string]string
}

func newChainClient(cfg *config, logf func(string, ...any)) *chainClient {
	c := &chainClient{
		cfg:  cfg,
		logf: logf,
		http: &http.Client{Transport: directTransport()},
	}
	// Only the private workload reads this history: nothing is written before its first job.
	c.historyReader.Keep(filepath.Join(cfg.homeDir, "workload-receipts", "history.jsonl"), logf)
	return c
}

// chainID is the process-wide cached resolution. A network does not change name while the
// process runs; asking the node on every transaction would turn a slow node into a slow signer.
//
// The node is asked with c.mu released: a read that fails reports itself through note, which takes
// c.mu, and every other read of the client takes it too. Two first calls at once may both ask the
// node; they read the same network, and the first confirmed id is the one kept.
func (c *chainClient) chainID() (string, error) {
	c.mu.Lock()
	cached := c.chainIDv
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	id, confirmed, err := resolveChainID(c.cfg, c.servedNetwork())
	if confirmed {
		c.mu.Lock()
		if c.chainIDv == "" {
			c.chainIDv = id
		}
		id = c.chainIDv
		c.mu.Unlock()
	}
	return id, err
}

// nodeParts is (scheme, host, port or "") of the node DENDRA_NODE names, the local node when
// it is empty, and an error when it cannot be parsed.
func nodeParts(raw string) (string, string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "http", "127.0.0.1", "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "tcp://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", err
	}
	host := u.Hostname()
	if host == "" {
		return "", "", "", fmt.Errorf("the node address %q names no host", raw)
	}
	scheme := "http"
	if u.Scheme == "https" {
		scheme = "https"
	}
	return scheme, host, u.Port(), nil
}

// chainBase is the base URL of a node endpoint: the override from the environment first, else
// the host DENDRA_NODE names. useNodePort keeps the port written in DENDRA_NODE; otherwise the
// endpoint's own default port is used.
func (c *chainClient) chainBase(envName, defPort string, useNodePort bool) string {
	if over := strings.TrimSpace(c.cfg.env(envName)); over != "" {
		return strings.TrimRight(over, "/")
	}
	scheme, host, port, err := nodeParts(c.cfg.node)
	if err != nil {
		return ""
	}
	p := port
	if !useNodePort || p == "" {
		p = defPort
	}
	if strings.Contains(host, ":") {
		return fmt.Sprintf("%s://[%s]:%s", scheme, host, p)
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, p)
}

func (c *chainClient) restBase() string { return c.chainBase(restURLEnv, "1317", false) }
func (c *chainClient) rpcBase() string  { return c.chainBase(rpcURLEnv, "26657", true) }

// note reports one failed REST read at most once in 30 s: the callers poll every few seconds.
func (c *chainClient) note(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !c.noteAt.IsZero() && now.Sub(c.noteAt) < 30*time.Second {
		return
	}
	c.noteAt = now
	c.logf("chain read failed: %s", msg)
}

// readBound is the time one read may take in all: timeoutS seconds, as the CLI path bounds the
// same read with runCommand(argv, timeoutS).
func (c *chainClient) readBound(timeoutS int) time.Duration {
	unit := c.readUnit
	if unit <= 0 {
		unit = time.Second
	}
	return time.Duration(timeoutS) * unit
}

// reading is what became of the read of one object. An object the node says it does not hold is not
// an object that could not be read: only the first is a fact to act on.
type reading int

const (
	readFailed reading = iota
	readAbsent
	readThere
)

// httpBody GETs base+target and returns the body of a 200 answer, or readFailed when it could not be
// read: no base, refused connection, timeout, a status other than 200, a body over the cap. The
// whole read, connection and body, is bounded in time at timeoutS, as the CLI path bounds the
// same read; the callers poll in a loop, and a longer bound would stretch every wait that holds a
// question's reservation.
//
// readAbsent is the node's own "not found": status 404 with the gRPC code 5 in its body, which no
// proxy and no wrong address answers.
func (c *chainClient) httpBody(base, target string, timeoutS int) ([]byte, reading) {
	if base == "" || !strings.HasPrefix(target, "/") {
		c.note(fmt.Sprintf("no node address for %.60s", target))
		return nil, readFailed
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		c.note(fmt.Sprintf("unusable node address %.60s", base))
		return nil, readFailed
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.readBound(timeoutS))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", base+target, nil)
	if err != nil {
		c.note(fmt.Sprintf("%.80s%s: %v", base, clip(target, 80), err))
		return nil, readFailed
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.note(fmt.Sprintf("%s%s: %v", u.Host, clip(target, 80), err))
		return nil, readFailed
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		// An unindexed private transaction is expected during inclusion polling.
		if resp.StatusCode == http.StatusNotFound {
			var refusal struct{ Code int }
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
			if err == nil && len(raw) <= 4096 && json.Unmarshal(raw, &refusal) == nil && refusal.Code == 5 {
				hash, poll := strings.CutPrefix(target, "/cosmos/tx/v1beta1/txs/")
				if !c.cfg.workloadGate || !poll || !reTxHash.MatchString(hash) {
					c.note(fmt.Sprintf("%s%.80s: HTTP 404", u.Host, clip(target, 80)))
				}
				return nil, readAbsent
			}
		}
		c.note(fmt.Sprintf("%s%.80s: HTTP %d", u.Host, clip(target, 80), resp.StatusCode))
		return nil, readFailed
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBody+1))
	if err != nil {
		c.note(fmt.Sprintf("%s%s: %v", u.Host, clip(target, 80), err))
		return nil, readFailed
	}
	if int64(len(body)) > maxAnswerBody {
		c.note(fmt.Sprintf("%s%s: answer larger than the cap", u.Host, clip(target, 80)))
		return nil, readFailed
	}
	return body, readThere
}

// httpJSON GETs base+target and returns the JSON object it answers with, or nil when it could
// not be read (see httpBody), or when the body is not JSON or not an object. An empty object is
// a reading.
func (c *chainClient) httpJSON(base, target string, timeoutS int) map[string]any {
	doc, _ := c.readJSON(base, target, timeoutS)
	return doc
}

func (c *chainClient) readJSON(base, target string, timeoutS int) (map[string]any, reading) {
	body, got := c.httpBody(base, target, timeoutS)
	if got != readThere {
		return nil, got
	}
	u, _ := url.Parse(base)
	doc := readObject(body)
	if doc == nil {
		c.note(fmt.Sprintf("%s%.80s: expected a JSON object", u.Host, clip(target, 80)))
		return nil, readFailed
	}
	return doc, readThere
}

// Keep integer fields exact, including balances above the precision of a float.
func readObject(raw []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if dec.Decode(&doc) != nil || len(bytes.TrimSpace(raw[dec.InputOffset():])) != 0 {
		return nil
	}
	return doc
}

// Without registry enforcement the chain chooses the model.
func matchesModel(row map[string]any, model string) bool {
	return model == "" || model == modelID || matchesID(row, "model_id", "modelId", model)
}

// Both field spellings must agree when a response contains both.
func matchesID(row map[string]any, snake, camel, want string) bool {
	a, hasA := row[snake]
	b, hasB := row[camel]
	return want != "" && (hasA || hasB) && (!hasA || a == want) && (!hasB || b == want)
}

// queryJSON is readJSON for what one `dendrad query` printed: its "not found" is a gRPC error.
func queryJSON(text string, err error) (map[string]any, reading) {
	if err != nil && strings.Contains(text, "rpc error: code = NotFound") {
		return nil, readAbsent
	}
	doc := readObject([]byte(text))
	if err != nil || doc == nil {
		return nil, readFailed
	}
	return doc, readThere
}

// restSegment makes one job id, commit key or hash fit a REST path: escaped, and refused when it
// is empty or names the current or the parent directory, which would read another route.
func restSegment(v string) (string, bool) {
	if strings.Trim(v, ".") == "" {
		return "", false
	}
	return url.PathEscape(v), true
}

func (c *chainClient) restJSON(target string, timeoutS int) map[string]any {
	return c.httpJSON(c.restBase(), target, timeoutS)
}

func (c *chainClient) restBody(target string, timeoutS int) ([]byte, bool) {
	body, got := c.httpBody(c.restBase(), target, timeoutS)
	return body, got == readThere
}

func (c *chainClient) rpcJSON(target string, timeoutS int) map[string]any {
	return c.httpJSON(c.rpcBase(), target, timeoutS)
}

// useREST says whether chain reads go over REST: unset or "rest". "cli" forces the CLI, and
// any other value refuses the start (checked once at load, in loadConfig).
func (c *chainClient) useREST() bool { return c.cfg.chainRead != "cli" }

// jobsParams returns the on-chain jobs params, read at most once in 60 s: the params change
// at an epoch change, never per job. A failed read is never kept, so the next call asks the
// node again. The boolean is false when they could not be read.
func (c *chainClient) jobsParams() (map[string]any, bool) {
	c.mu.Lock()
	if c.params != nil && time.Since(c.paramsAt) < paramsTTLS {
		p := c.params
		c.mu.Unlock()
		return p, true
	}
	c.mu.Unlock()

	var doc map[string]any
	if c.useREST() {
		doc = c.restJSON(jobsPath+"params", 60)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "jobs"}, "params", nil,
			append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		text, err := runCommand(argv, 60)
		if err == nil && strings.TrimSpace(text) != "" {
			doc = readObject([]byte(text))
		}
	}
	p := doc
	if v, has := doc["params"]; has {
		inner, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		p = inner
	}
	if p == nil {
		return nil, false
	}
	c.mu.Lock()
	c.params = p
	c.paramsAt = time.Now()
	c.mu.Unlock()
	return p, true
}

// verificationMode returns -1 for an unread mode so submission can fail before escrow.
func (c *chainClient) verificationMode() int64 {
	p, ok := c.jobsParams()
	if !ok {
		return -1
	}
	value, present := gField(p, "verification_mode", "verificationMode")
	if !present {
		return 0
	}
	switch value {
	case "0", json.Number("0"), float64(0):
		return 0
	case "1", json.Number("1"), float64(1):
		return 1
	}
	return -1
}

// submitCommitteeK is the committee size to seal to. Under optimistic settlement the chain
// pays only the primary, so sealing to the full k would burn GPU work on commits that are
// never settled; the client does not hold the protocol model, it reads it from the chain. It
// falls back to DENDRA_COMMITTEE_K only when the mode cannot be determined.
func (c *chainClient) submitCommitteeK() int {
	if c.verificationMode() == 1 {
		return 1
	}
	return c.cfg.committeeK
}

// gField reads the first key present out of the snake_case/camelCase pair a JSON answer may
// carry. The boolean says whether any of the keys was there at all: a present null is a
// reading of the wrong type, an absent key reads as the zero of the field.
func gField(doc map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, has := doc[k]; has {
			return v, true
		}
	}
	return nil, false
}

// isText says whether a decoded JSON value is a string, the type the id, the operator and
// the anchored key must carry to be trusted at all.
func isText(v any) bool {
	_, ok := v.(string)
	return ok
}

// minerRow is one row of the miner registry, with the fields the gateway reads.
type minerRow struct {
	id        string
	operator  string
	stake     int64
	demand    int64
	encPubkey string
}

// listMinersPages walks a paginated list over REST or the CLI and returns the raw rows, nil
// when a page cannot be read. One call stops at the SDK's 100-entry default, so the read is
// page by page; a silent prefix of the registry would seal a prompt to a miner the chain
// never drew.
func (c *chainClient) listMinersPages() ([]any, bool) {
	var out []any
	key := ""
	for pages := 0; pages < 400; pages++ {
		var doc map[string]any
		if c.useREST() {
			q := jobsPath + "miner?pagination.limit=500"
			if key != "" {
				q += "&pagination.key=" + url.QueryEscape(key)
			}
			doc = c.restJSON(q, 60)
		} else {
			flags := []string{"--page-limit", "500", "--output", "json"}
			flags = append(flags, nodeFlags(c.cfg)...)
			var positionals []string
			if key != "" {
				flags = append(flags, "--page-key", key)
			}
			argv := dendradArgv([]string{"dendrad", "query", "jobs"}, "list-miner", positionals, flags)
			text, err := runCommand(argv, 60)
			if err != nil || strings.TrimSpace(text) == "" {
				return nil, false
			}
			if doc = readObject([]byte(text)); doc == nil {
				return nil, false
			}
		}
		if doc == nil {
			return nil, false
		}
		rows, has := doc["miner"]
		if !has {
			rows = doc["Miner"]
		}
		if rows == nil {
			rows = []any{} // absent is the zero of a repeated field: an empty chain, not a failure
		}
		list, ok := rows.([]any)
		if !ok {
			return nil, false
		}
		out = append(out, list...)
		pg, has := doc["pagination"]
		if !has || pg == nil {
			pg = map[string]any{}
		}
		pgDoc, ok := pg.(map[string]any)
		if !ok {
			return nil, false
		}
		var next any
		if v, has := pgDoc["next_key"]; has {
			next = v
		} else if v, has := pgDoc["nextKey"]; has {
			next = v
		}
		if next == nil {
			return out, true
		}
		s, isStr := next.(string)
		if !isStr {
			return nil, false
		}
		if s == "" {
			return out, true
		}
		key = s
	}
	c.logf("list-miner: >400 pages -> incomplete read, refusing")
	return nil, false
}

// registeredMiners lists the registered miners without their balances (only the anchored
// keys are used here, and a bank query per miner is a cost this path should not pay). Nil
// means the list could not be read: an unread registry is never an empty one, and an empty
// one is a reading the caller must see as such.
func (c *chainClient) registeredMiners() ([]minerRow, bool) {
	rows, ok := c.listMinersPages()
	if !ok {
		c.logf("list-miner unreadable or incomplete -> not measured")
		return nil, false
	}
	out := make([]minerRow, 0, len(rows))
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			c.logf("list-miner: a row is not an object -> not measured")
			return nil, false
		}
		// An absent id, operator or key reads as "", exactly as the default of the field
		// reader does; a present value of the wrong type makes the whole list unreadable.
		midAny, hasMid := gField(m, "minerId", "miner_id")
		opAny, hasOp := gField(m, "operator")
		pubAny, hasPub := gField(m, "encPubkey", "enc_pubkey")
		mid, _ := midAny.(string)
		op, _ := opAny.(string)
		pub, _ := pubAny.(string)
		if (hasMid && !matchesID(m, "miner_id", "minerId", mid)) || (hasOp && !isText(opAny)) || (hasPub && !isText(pubAny)) {
			c.logf("list-miner: invalid miner identity, operator or key")
			return nil, false
		}
		stakeAny, _ := gField(m, "stake", "Stake")
		demandAny, _ := gField(m, "demand", "Demand")
		if !pythonTruthy(stakeAny) {
			stakeAny = "0"
		}
		if !pythonTruthy(demandAny) {
			demandAny = "0"
		}
		stake, ok := uintField(stakeAny)
		demand, ok2 := uintField(demandAny)
		if !ok || !ok2 {
			c.logf("list-miner: a stake or demand is not a number -> not measured")
			return nil, false
		}
		out = append(out, minerRow{id: mid, operator: op, stake: stake, demand: demand, encPubkey: pub})
	}
	return out, true
}

// anchoredEncPubkey reads the encryption key miner mid has anchored on chain, now, from its
// own record: "" when the record holds none, and not-ok when the record could not be read or
// does not name this miner. A key is only ever attributed to the miner its record names.
func (c *chainClient) anchoredEncPubkey(mid string) (string, bool) {
	var doc map[string]any
	if c.useREST() {
		doc = c.restJSON(jobsPath+"miner/"+url.PathEscape(mid), 60)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "jobs"}, "get-miner", []string{mid},
			append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		text, err := runCommand(argv, 60)
		if err != nil {
			return "", false
		}
		doc = readObject([]byte(text))
	}
	rec, _ := doc["miner"].(map[string]any)
	if rec == nil {
		return "", false
	}
	pubAny, _ := gField(rec, "encPubkey", "enc_pubkey")
	pub, _ := pubAny.(string)
	if !matchesID(rec, "miner_id", "minerId", mid) {
		return "", false
	}
	return pub, true
}

// reAddress is a bech32 account address, checked before it goes into a REST path or an argv.
var reAddress = regexp.MustCompile(`^[a-z]{1,20}1[02-9ac-hj-np-z]{38,90}$`)

// balanceUdndr reads the udndr balance of an address (bank, by denomination). A read that fails,
// an answer without the balance, another denomination, or an amount that is not a whole number
// is an error, never a zero and never a guess.
func (c *chainClient) balanceUdndr(addr string) (int64, error) {
	if !reAddress.MatchString(addr) {
		return 0, errors.New("the address of the free tier's key is not well formed")
	}
	var doc map[string]any
	if c.useREST() {
		doc = c.restJSON(bankBalances+addr+"/by_denom?denom=udndr", 20)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "bank"}, "balance", []string{addr, "udndr"},
			append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		text, err := runCommand(argv, 20)
		if doc = readObject([]byte(text)); err != nil || doc == nil {
			return 0, errors.New("the balance could not be read")
		}
	}
	bal, ok := doc["balance"].(map[string]any)
	if !ok {
		return 0, errors.New("the balance could not be read")
	}
	if denom, _ := bal["denom"].(string); denom != "udndr" {
		return 0, errors.New("the balance read is not in udndr")
	}
	amount, ok := uintField(bal["amount"])
	if !ok {
		return 0, errors.New("the balance amount is not a whole number")
	}
	return amount, nil
}

// fromAddress is the address of the signing key name, read from the keyring once and kept; a
// name that already is an address is its own. A read that fails is not kept.
func (c *chainClient) fromAddress(name string) (string, error) {
	if reAddress.MatchString(name) {
		return name, nil
	}
	c.mu.Lock()
	addr, ok := c.addrs[name]
	c.mu.Unlock()
	if ok {
		return addr, nil
	}
	addr, err := keyAddress(c.cfg, name)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	if c.addrs == nil {
		c.addrs = map[string]string{}
	}
	c.addrs[name] = addr
	c.mu.Unlock()
	return addr, nil
}

// keyAddress reads the address of a key of the gateway's keyring (`dendrad keys show <name> -a`).
func keyAddress(cfg *config, name string) (string, error) {
	argv := dendradArgv([]string{"dendrad", "keys"}, "show", []string{name},
		append([]string{"-a", "--keyring-backend", "test"}, keyFlags(cfg)...))
	text, err := runCommand(argv, 20)
	addr := ""
	for _, line := range strings.Split(text, "\n") {
		if reAddress.MatchString(strings.TrimSpace(line)) {
			addr = strings.TrimSpace(line)
		}
	}
	if err != nil || addr == "" {
		return "", fmt.Errorf("the address of the key %q could not be read from the keyring", name)
	}
	return addr, nil
}
