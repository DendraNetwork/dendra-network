package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The chain, spoken to through the dendrad binary, exactly as the prototype's client engine
// does: transactions (open-job, settle-semantic) go through the CLI because they need the
// keyring, and so does the transaction lookup. The reads that decode no transaction (params,
// the miner registry, one miner record) go to the node's REST unless DENDRA_CHAIN_READ=cli
// (chainread.go); the committee draw and the beacon are asked from the CLI, where the
// prototype asks them.

var reJID = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
var reTxHash = regexp.MustCompile(`^[A-Fa-f0-9]{64}$`)
var reDigits = regexp.MustCompile(`^[0-9]+$`)
var reSeed = regexp.MustCompile(`^(?:[0-9a-fA-F]{16,}|[0-9]+:[0-9]+)$`)
var reSeqMismatch = regexp.MustCompile(`account sequence mismatch`)

var errGatewayStopping = errors.New("gateway is shutting down")

// dendradArgv assembles [*base, sub, *flags, "--", *positionals]: every flag goes before the
// terminator, and a positional may begin with "-" without being read as an option. The
// terminator is emitted unconditionally, so its absence can never be the one thing a bad
// argument value needs to pass.
func dendradArgv(base []string, sub string, positionals, flags []string) []string {
	out := append([]string{}, base...)
	out = append(out, sub)
	out = append(out, flags...)
	out = append(out, "--")
	out = append(out, positionals...)
	return out
}

// runCommand runs one dendrad call and returns stdout then stderr combined, with a timeout
// of t seconds. The combined text is what the parsers read, exactly as the prototype joins
// the two streams: a binary built with a newer toolchain prints warnings on stderr.
func runCommand(argv []string, t int) (string, error) {
	stdout, stderr, err := runCommandStreams(argv, t, "")
	if len(argv) > 1 && (argv[1] == "query" || argv[1] == "status") && err == nil {
		return stdout, nil
	}
	return stdout + stderr, err
}

func runCommandStreams(argv []string, t int, stdin string) (string, string, error) {
	ctx := context.Background()
	if t > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(t)*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout bytes.Buffer
	var stderr commandStderr
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// Keep draining stderr after the diagnostic limit so the child can exit normally.
type commandStderr struct{ bytes.Buffer }

func (b *commandStderr) Write(p []byte) (int, error) {
	const limit = 8192
	n := min(len(p), limit-b.Len())
	_, _ = b.Buffer.Write(p[:n])
	return len(p), nil
}

// nodeFlags is ["--node", `NODE`] when DENDRA_NODE is set, [] when the local node is meant.
func nodeFlags(cfg *config) []string {
	if cfg.node == "" {
		return nil
	}
	return []string{"--node", cfg.node}
}

// keyFlags names the keyring location explicitly: without them dendrad looks in its default
// home while the keys may live elsewhere, and a signing failure would then look like a
// sequence failure or a silent node.
func keyFlags(cfg *config) []string {
	var out []string
	if cfg.keyringDir != "" {
		out = append(out, "--keyring-dir", cfg.keyringDir)
	}
	if cfg.homeDir != "" {
		out = append(out, "--home", cfg.homeDir)
	}
	return out
}

// txDoc is the transaction response carried by a command output, parsed. An output that does
// not start with the response object carries none, and neither does an object without a
// 64-hex txhash: every transaction response names its hash, so an object without one is
// something else, and reading its absent code as a zero would accept it.
type txDoc struct {
	raw       map[string]any
	txhash    string
	code      *int64 // nil when nothing was read: an unread code is neither an acceptance nor a refusal
	rawLog    string
	codespace string
	height    int64
}

func parseTxDoc(text string) *txDoc {
	t := strings.TrimLeft(text, " \t\n\r")
	if !strings.HasPrefix(t, "{") {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(t))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil
	}
	h, _ := raw["txhash"].(string)
	if !reTxHash.MatchString(h) {
		return nil
	}
	d := &txDoc{raw: raw, txhash: h}
	if v, has := raw["code"]; has {
		code, ok := uintField(v)
		d.code = &code
		if !ok {
			d.code = nil
		}
	} else {
		zero := int64(0) // the zero of the field: proto3 omits it, absence is a reading of zero
		d.code = &zero
	}
	if log, ok := raw["raw_log"].(string); ok {
		d.rawLog = log
	}
	if space, ok := raw["codespace"].(string); ok {
		d.codespace = space
	}
	d.height, _ = uintField(raw["height"])
	return d
}

// uintField reads a non-negative integer out of a decoded JSON value: 0 when the field was
// absent, ok=false when it is present and not a number. A bool is not a number.
func uintField(v any) (int64, bool) {
	switch n := v.(type) {
	case nil:
		return 0, false
	case json.Number:
		if !reDigits.MatchString(string(n)) {
			return 0, false
		}
		out, err := strconv.ParseInt(string(n), 10, 64)
		return out, err == nil
	case float64:
		if n < 0 || n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case string:
		if !reDigits.MatchString(n) {
			return 0, false
		}
		out, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return 0, false
		}
		return out, true
	default:
		return 0, false
	}
}

// txCode is the result code of the transaction response in text: the number its code field
// carries, 0 when the response carries no code, and (false) when the text is no transaction
// response at all or its code is not a number. The field is parsed, never searched for in
// the text: a text search would read the normal form of a success (the one without the
// field) as a failure.
func txCode(text string) (int64, bool) {
	d := parseTxDoc(text)
	if d == nil || d.code == nil {
		return 0, false
	}
	return *d.code, true
}

// txReason is a readable reason for a refused or unread transaction: the response raw_log
// when it carries one, otherwise its code and codespace; when the text is no response at
// all, the head of the output as it was read. A guessed cause would send the operator after
// the wrong fault.
func txReason(text string) string {
	d := parseTxDoc(text)
	if d != nil {
		if strings.TrimSpace(d.rawLog) != "" {
			return clip(strings.TrimSpace(d.rawLog), 300)
		}
		code, ok := uintField(d.raw["code"])
		if !ok {
			return fmt.Sprintf("unreadable `code` field (%q)", clip(fmt.Sprint(d.raw["code"]), 40))
		}
		out := "code " + strconv.FormatInt(code, 10)
		if d.codespace != "" {
			out += " (codespace " + d.codespace + ")"
		}
		return out
	}
	s := strings.TrimSpace(text)
	if s == "" {
		return "(empty output)"
	}
	return clip(s, 200)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// resolveChainID returns the chain id the transactions are signed for: DENDRA_CHAIN_ID when
// the operator set it, else the network the node serves, and an error when both are present
// and differ or when neither is known. There is no default, because the only plausible
// default is the name of the previous chain, and that is exactly the wrong one.
// A declaration can be used during an outage. Only a node-confirmed ID can be cached.
func resolveChainID(cfg *config, served string) (id string, confirmed bool, err error) {
	declared := strings.TrimSpace(cfg.chainIDEnv)
	if served != "" {
		if declared != "" && served != declared {
			return "", false, fmt.Errorf("DENDRA_CHAIN_ID is %q but the node serves %q: this process would sign for one "+
				"network while talking to another. Fix DENDRA_CHAIN_ID or DENDRA_NODE; nothing is guessed.",
				declared, served)
		}
		return served, true, nil
	}
	if declared != "" {
		return declared, false, nil
	}
	return "", false, errors.New("the chain id is unknown: DENDRA_CHAIN_ID is not set and the node did not answer its status. " +
		"Set DENDRA_CHAIN_ID (the network file carries it) or point DENDRA_NODE at a running node.")
}

// servedNetwork is the network the node says it serves, "" when it did not answer: the CometBFT
// RPC status over the kept-alive connection, or `dendrad status` when DENDRA_CHAIN_READ=cli.
func (c *chainClient) servedNetwork() string {
	if !c.useREST() {
		return networkFromStatus(c.cfg)
	}
	doc := c.rpcJSON("/status", 20)
	result, _ := doc["result"].(map[string]any)
	return networkOfStatus(result)
}

// networkOfStatus reads the network out of a decoded status: its node_info (NodeInfo on the CLI
// of some builds) holds a non-blank text `network`.
func networkOfStatus(doc map[string]any) string {
	for _, key := range []string{"node_info", "NodeInfo"} {
		info, ok := doc[key].(map[string]any)
		if !ok {
			continue
		}
		if net, ok := info["network"].(string); ok && strings.TrimSpace(net) != "" {
			return strings.TrimSpace(net)
		}
	}
	return ""
}

// networkFromStatus reads the network field of `dendrad status`.
func networkFromStatus(cfg *config) string { return statusField(cfg, networkOfStatus) }

// statusField reads one field of `dendrad status`: whole text first, then every line that looks
// like a JSON object, since a warning line printed by a newer toolchain once made the whole text
// unparsable.
func statusField(cfg *config, read func(doc map[string]any) string) string {
	argv := append([]string{"dendrad", "status"}, nodeFlags(cfg)...)
	text, err := runCommand(argv, 20)
	if err != nil {
		return ""
	}
	candidates := []string{text}
	for _, ln := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(ln, " \t"), "{") {
			candidates = append(candidates, ln)
		}
	}
	for _, cand := range candidates {
		var doc map[string]any
		if err := json.Unmarshal([]byte(cand), &doc); err != nil {
			continue
		}
		if value := read(doc); value != "" {
			return value
		}
	}
	return ""
}

// txFrom signs and broadcasts one `dendrad tx jobs <sub>` with the account named by client.
// In the private gateway, wait out a pending sequence under the account lock before retrying
// simulation. An attempt that has reached the signer is never repeated here.
func (c *chainClient) txFrom(client, sub string, positionals, extraFlags []string, meter *txMeter) (string, error) {
	chainID, err := c.chainID()
	if err != nil {
		if sub == "open-job" {
			return "", &beforeEscrowError{&notSentError{err}}
		}
		return "", &notSentError{err}
	}
	// The fee of the transaction, as the kit pays it (gas.go): a price the grammar refuses, or
	// none outside the testnet, stops the transaction before anything is signed.
	price, err := gasPrice(chainID, c.cfg.gasPriceRaw)
	if err != nil {
		if sub == "open-job" {
			return "", &beforeEscrowError{&notSentError{err}}
		}
		return "", &notSentError{err}
	}
	tail := append(keyFlags(c.cfg), nodeFlags(c.cfg)...)
	argvWith := func(from string, fee []string, more ...string) []string {
		flags := append(append([]string{}, extraFlags...), "--from", from, "--keyring-backend", "test",
			"--chain-id", chainID, "--yes", "--output", "json")
		flags = append(append(append(flags, fee...), tail...), more...)
		return dendradArgv([]string{"dendrad", "tx", "jobs"}, sub, positionals, flags)
	}
	notSent := func(err error) error {
		if sub == "open-job" {
			return &beforeEscrowError{&notSentError{err}}
		}
		return &notSentError{err}
	}
	// Every fee is bounded at the source by the reserve, in paid mode as in free mode (money
	// review A1, G156 s12): a dry run, which never broadcasts (client/tx/tx.go::BroadcastTx
	// returns after the estimate under --dry-run), gives the gas; a fee above the reserve, a
	// refused simulation (A4) or an estimate that cannot be read stop the transaction before
	// anything is signed; otherwise it is sent with that gas fixed, its fee that gas at the price
	// and never more, whatever the chain then does with it. A fee with no reserve to bound it is
	// never sent: the kit's --gas auto, unbounded, is not a path of the gateway.
	declaration := sub == declarationCommand
	private := c.cfg.workloadGate && !declaration
	adjustment := publicGasAdjustment
	if declaration && (meter == nil || meter.authorizeDeclaration == nil || price == "") {
		return "", notSent(errors.New("declaration requires bounded gas and a signer reservation"))
	}
	if private {
		if meter == nil || meter.reservation == nil || len(positionals) < 2 || meter.workloadID != positionals[0] {
			return "", notSent(errors.New("missing private signer reservation"))
		}
		if sub == "open-job" && meter.openingQuote == nil {
			return "", notSent(errors.New("missing private opening quote"))
		}
		switch sub {
		case "open-job":
			adjustment = privateOpenGasAdjustment
		case "settle-semantic":
			adjustment = privateSettleGasAdjustment
		default:
			return "", notSent(errors.New("unsupported private transaction"))
		}
		extraFlags = append(extraFlags, "--broadcast-mode", "sync", "--timeout-height", "")
	}
	unordered := sub == "settle-semantic" && !private
	if unordered { // never beside a sequence, which the chain refuses on such a transaction
		extraFlags = append(extraFlags, "--unordered", "--timeout-duration", c.lifetime().String())
	}
	bounded := price != ""
	if bounded && c.cfg.gasReserve <= 0 {
		return "", notSent(fmt.Errorf("%s carries a fee and DENDRA_GAS_RESERVE_UDNDR is not above zero: nothing bounds "+
			"the fee, nothing was sent", sub))
	}
	// In simulation mode the SDK opens no keyring and takes --from as an address only
	// (client/context.go::GetFromFields): the dry run names the key by its address.
	dryFrom := ""
	if bounded {
		addr, aerr := c.fromAddress(client)
		if aerr != nil {
			return "", notSent(fmt.Errorf("the dry run of %s needs the address of the key: %v; nothing was sent", sub, aerr))
		}
		dryFrom = addr
	}
	var out string
	lock := signLock(client)
	if sub == "open-job" {
		lock.openings.Add(1)
		defer lock.openings.Add(-1)
	}
	aside := sub == "settle-semantic" && meter != nil && meter.patience > 0
	lock.Lock()
	defer lock.Unlock()
	openingStopped := func() bool {
		return sub == "open-job" && c.stopping != nil && c.stopping.Err() != nil
	}
	backOff := func(attempt int) {
		lock.Unlock()
		time.Sleep(time.Duration((1.0 + 0.8*float64(attempt)) * float64(time.Second)))
		lock.Lock()
	}
	waitUntil := time.Now().Add(12 * time.Second)
	var expiredHead int64
	for attempt := 0; attempt < 6; attempt++ {
		if openingStopped() {
			return "", notSent(errGatewayStopping)
		}
		// Signing takes the key for a second or so, and a payment nobody waits for leaves it to the
		// openings; when openings never stop coming, one payment goes each time the patience is over.
		for aside && lock.openings.Load() > 0 && (lock.held.IsZero() || time.Since(lock.held) < meter.patience) {
			if lock.held.IsZero() {
				lock.held = time.Now()
			}
			lock.Unlock()
			time.Sleep(100 * time.Millisecond)
			lock.Lock()
		}
		if aside {
			lock.held = time.Time{}
		}
		var quoteHead, signedUntil int64
		if private {
			quoteHead, signedUntil, err = c.privateSigningDeadline(sub, meter)
			if err != nil {
				return "", notSent(err)
			}
			if quoteHead <= expiredHead {
				return "", notSent(errExpiredSigningHeight)
			}
			extraFlags[len(extraFlags)-1] = strconv.FormatInt(signedUntil, 10)
		}
		var fee []string
		if bounded {
			var n int64
			if declaration {
				if c.cfg.workloadGate {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					head, heightErr := c.latestHeight(ctx)
					cancel()
					if heightErr != nil || head < 1 || head >= meter.declarationUntil {
						return "", notSent(errDeclarationDeferred)
					}
				}
				n, err = c.simulateDeclaration(positionals[0], dryFrom, chainID, price, extraFlags)
				if err != nil {
					return "", notSent(err)
				}
			} else {
				// The SDK's dry run names the address and prints the adjusted gas.
				dry, derr := runCommand(argvWith(dryFrom, []string{"--gas-adjustment", adjustment, "--gas-prices", price}, "--dry-run"), 120)
				var exit *exec.ExitError
				if derr != nil && !errors.As(derr, &exit) {
					return dry, notSent(derr)
				}
				var ok bool
				n, ok = gasEstimate(dry)
				if !ok || (private && derr != nil) {
					if attempt < 5 && reSeqMismatch.MatchString(dry) {
						if !private {
							backOff(attempt)
							continue
						}
						if c.waitPrivateSigningHead(waitUntil, quoteHead, meter.retryUntil) {
							continue
						}
					}
					reason := txReason(dry)
					err := fmt.Errorf("the dry run of %s gave no gas estimate, nothing was sent: %s", sub, reason)
					if sub == "open-job" && derr != nil {
						err = explainOpenJobRefusal(err, dry)
					}
					return dry, notSent(err)
				}
			}
			cost, ok := gasFee(n, price)
			if !ok || cost > c.cfg.gasReserve {
				return "", notSent(fmt.Errorf("%s needs %d gas, %d udndr at %s, above DENDRA_GAS_RESERVE_UDNDR (%d udndr): "+
					"nothing was sent", sub, n, cost, price, c.cfg.gasReserve))
			}
			if declaration {
				if err := meter.authorizeDeclaration(dryFrom, cost); err != nil {
					return "", notSent(err)
				}
			}
			fee = []string{"--gas", strconv.FormatInt(n, 10), "--gas-prices", price}
		}
		// Shutdown may begin while simulation or the reservation check runs.
		if openingStopped() {
			return "", notSent(errGatewayStopping)
		}
		if private {
			if err := meter.persistSigningDeadline(sub, c.cfg.homeDir, signedUntil); err != nil {
				return "", notSent(err)
			}
			if err := c.consumeWorkload(meter, dryFrom, sub, positionals[1], signedUntil); err != nil {
				if err == errExpiredSigningHeight && attempt < 5 && time.Now().Before(waitUntil) {
					expiredHead = quoteHead
					continue
				}
				return "", notSent(err)
			}
		}
		if openingStopped() {
			return "", notSent(errGatewayStopping)
		}
		if unordered && meter != nil && meter.sending != nil {
			meter.sending(time.Now().Add(signingLimit*time.Second + c.lifetime()))
		}
		out, err = runCommand(argvWith(client, fee), signingLimit)
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				if sub == "open-job" && attempt == 0 && errors.Is(err, exec.ErrNotFound) {
					return out, &beforeEscrowError{err}
				}
				return out, err
			}
		}
		reason := out
		doc := parseTxDoc(out)
		if doc != nil {
			reason = doc.rawLog
		}
		if declaration || private || !reSeqMismatch.MatchString(reason) || c.freeOpeningUnproven(sub, doc) {
			return out, nil
		}
		backOff(attempt)
	}
	// The output comes back even on failure: the caller only gets a boolean from waitTx, and
	// without this text a signing failure would look like a sequence failure or a silent node.
	return out, nil
}

// CheckTx advances the simulator's sequence before account queries see it. Observe a new
// committed head before taking another quote and simulating again. An externally authorized
// settlement can wait only while that same signed window still admits a transaction.
func (c *chainClient) waitPrivateSigningHead(until time.Time, after, authorizedUntil int64) bool {
	ctx, cancel := context.WithDeadline(context.Background(), until)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		height, err := c.latestHeight(ctx)
		if err == nil && height > after {
			return authorizedUntil == 0 || height < authorizedUntil
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

// waitTxReason judges one broadcast output: (true, "") only for a code read as zero at both
// the broadcast response and the included transaction. An output that carries no readable
// response is a failure with that output as its reason, never a success. A lookup that
// cannot run is an error, never a verdict.
func (c *chainClient) waitTxReason(out string, timeout int) (bool, string, error) {
	rec, why := c.txVerdict(out, timeout)
	return rec.class == txIncludedOK, why, nil
}

// txClass is what one broadcast did, as far as money goes (the ledger's outcomes).
type txClass int

const (
	txNotSent        txClass = iota // (a) nothing was broadcast: the CLI never ran
	txCheckRefused                  // (b) the broadcast answer was read, code != 0: refused at CheckTx, no fee
	txIncludedFailed                // (c) included in a block with code != 0: the fee is paid, the message did nothing
	txIncludedOK                    // (d) included with code 0
	txUnknown                       // (e) anything else: a timeout, an unreadable output, a transaction never seen
)

// txRecord is one broadcast as the ledger counts it. fee is the fee read from the included
// transaction (tx.auth_info.fee.amount, udndr only), or -1 when it was not read.
type txRecord struct {
	code   *int64
	sub    string
	class  txClass
	fee    int64
	hash   string
	height int64 // the block that holds it, 0 when it was not read
}

// txMeter collects the broadcasts of one question, in order. A nil meter records nothing.
type txMeter struct {
	authorizeDeclaration      func(address string, gas int64) error
	declarationUntil          int64
	legacy                    *acknowledgedSettlement
	retryUntil                int64
	reservation               *signerReservation
	delivery                  *privateDelivery
	screen                    func(string) bool
	debitUntil                int64
	openingQuote              func() (int64, error)
	openUntil                 int64
	tokensPerSecond           *float64
	firstTokenAt              *time.Time
	inputTokens, outputTokens *int64
	saysSearch                bool // the miner left the word that it can search beside its answer
	workloadID                string
	drawTime                  *time.Time
	primary                   string
	closed                    func()                // the settlement queue calls it once, when nothing is left to pay
	patience                  time.Duration         // how long the openings of the key go before its settlement; 0, it takes its turn
	sending                   func(until time.Time) // told before an unordered settlement is sent: no block takes it after until
	uncompared                *expectedCommit       // the payment compares it with the commit (proof.go)
	mu                        sync.Mutex
	recs                      []txRecord
	asked                     time.Time // stage_log.go
	model                     string
	stages                    [stageCount]time.Duration
}

func (m *txMeter) add(r txRecord) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.recs = append(m.recs, r)
	m.mu.Unlock()
}

func (m *txMeter) records() []txRecord {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]txRecord{}, m.recs...)
}

// txVerdict judges one broadcast output read from a CLI that ran: included with code 0 only
// when both the broadcast answer and the included transaction read code 0. An output with no
// readable answer is unknown, never a refusal: nothing proves it was not broadcast.
func (c *chainClient) txVerdict(out string, timeout int) (txRecord, string) {
	d := parseTxDoc(out)
	if d == nil || d.code == nil {
		return txRecord{class: txUnknown, fee: -1}, txReason(out)
	}
	if *d.code != 0 {
		return txRecord{code: d.code, class: txCheckRefused, fee: 0, hash: d.txhash}, txReason(out)
	}
	h := strings.ToUpper(d.txhash)
	argv := append([]string{"dendrad", "query", "tx", d.txhash, "--output", "json"}, nodeFlags(c.cfg)...)
	for i := 0; i < timeout; i++ {
		var text string
		var err error
		if c.useREST() {
			text, err = c.restTxResponse(d.txhash)
		} else {
			text, err = runCommand(argv, 120)
		}
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		q := parseTxDoc(text)
		// Not found yet answers an error and no JSON: that is "keep waiting", never a verdict.
		// A response for another hash is not this transaction's either.
		if q != nil && strings.ToUpper(q.txhash) == h && q.height > 0 {
			fee := txFeeUdndr(q)
			qc, ok := txCode(text)
			if ok && qc == 0 {
				return txRecord{class: txIncludedOK, fee: fee, hash: d.txhash, height: q.height}, ""
			}
			if ok {
				if qc == txTimeoutCode && q.codespace == "sdk" {
					fee = 0
				}
				return txRecord{code: &qc, class: txIncludedFailed, fee: fee, hash: d.txhash, height: q.height}, txReason(text)
			}
			return txRecord{class: txUnknown, fee: -1, hash: d.txhash}, txReason(text)
		}
		time.Sleep(2 * time.Second)
	}
	return txRecord{class: txUnknown, fee: -1, hash: d.txhash},
		fmt.Sprintf("tx %s... never included (timeout %ds)", d.txhash[:12], timeout*2)
}

// restTxResponse reads the transaction the node included under hash, as the text of its
// response: the `tx_response` of the REST answer is what `dendrad query tx --output json` prints.
// A transaction not found yet answers a status other than 200, an error here, as on the CLI.
func (c *chainClient) restTxResponse(hash string) (string, error) {
	body, ok := c.restBody("/cosmos/tx/v1beta1/txs/"+hash, 120)
	if !ok {
		return "", errors.New("the transaction could not be read")
	}
	var doc struct {
		TxResponse json.RawMessage `json:"tx_response"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.TxResponse) == 0 || string(doc.TxResponse) == "null" {
		return "", errors.New("the answer holds no transaction response")
	}
	return string(doc.TxResponse), nil
}

// txFeeUdndr reads the fee an included transaction paid: the sum of tx.auth_info.fee.amount,
// 0 for an empty list, and -1 when the field is missing, holds another denomination or a value
// that is not a whole number: a fee that cannot be read is never read as zero.
func txFeeUdndr(q *txDoc) int64 {
	tx, _ := q.raw["tx"].(map[string]any)
	auth, _ := gField(tx, "auth_info", "authInfo")
	authMap, _ := auth.(map[string]any)
	fee, _ := authMap["fee"].(map[string]any)
	raw, present := fee["amount"]
	if !present {
		return -1
	}
	if raw == nil {
		return 0
	}
	coins, ok := raw.([]any)
	if !ok {
		return -1
	}
	var total int64
	for _, entry := range coins {
		coin, _ := entry.(map[string]any)
		denom, _ := coin["denom"].(string)
		amount, ok := uintField(coin["amount"])
		if denom != "udndr" || !ok || amount < 0 || total > (1<<62)-amount {
			return -1
		}
		total += amount
	}
	return total
}

// openJob escrows the fee on chain, one transaction per job. An opening guard can carry
// a fixed explanation alongside the operator's original error.
//
// The model is read against the chain's registry setting before anything is escrowed: see
// openJobFlags.
func (c *chainClient) openJob(jid string, fee int64, client, model string) error {
	return c.openJobMetered(jid, fee, client, model, nil)
}

// openJobMetered is openJob that records what its broadcast did in the meter.
func (c *chainClient) openJobMetered(jid string, fee int64, client, model string, meter *txMeter) error {
	_, err := c.openJobModel(jid, fee, client, model, meter)
	return err
}

// openJobModel returns the model actually named in the accepted open-job transaction.
func (c *chainClient) openJobModel(jid string, fee int64, client, model string, meter *txMeter) (string, error) {
	modelFlags, err := c.openJobFlags(model)
	if err != nil {
		return "", err
	}
	if c.cfg.workloadGate && (meter == nil || meter.workloadID != jid || meter.openingQuote == nil || len(modelFlags) == 0) {
		return "", &beforeEscrowError{errors.New("private opening requires an enforced model and a signer quote")}
	}
	out, err := c.txFrom(client, "open-job", []string{jid, strconv.FormatInt(fee, 10)}, modelFlags, meter)
	if err != nil {
		rec := failedRunRecord("open-job", out, err)
		meter.add(rec)
		if !c.cfg.workloadGate && rec.class == txUnknown {
			c.trackDeclaration(jid, client, fee)
		}
		return "", err
	}
	meter.reached(stageSent)
	rec, why := c.txVerdict(out, 24)
	rec.sub = "open-job"
	meter.add(rec)
	if !c.cfg.workloadGate && (rec.class == txIncludedOK || rec.class == txUnknown) {
		c.trackDeclaration(jid, client, fee)
	}
	if rec.class != txIncludedOK {
		err := fmt.Errorf("open-job (escrow) refused: %s", why)
		if rec.class == txCheckRefused || rec.class == txIncludedFailed {
			return "", explainOpenJobRefusal(err, why)
		}
		return "", err
	}
	meter.reached(stageIncluded)
	if len(modelFlags) == 0 {
		return modelID, nil
	}
	return model, nil
}

// notSentError is a transaction stopped before its CLI ran: nothing was signed or broadcast.
type notSentError struct{ error }

func (e *notSentError) Unwrap() error { return e.error }

// failedRunRecord is the record of a transaction whose CLI call returned an error: nothing was
// sent when the call stopped before the CLI ran (a refused gas price, a binary that is not
// there, an unknown chain id), unknown in every other case, since a CLI that ran may have
// broadcast before it failed.
func failedRunRecord(sub, out string, err error) txRecord {
	inner := err
	var before *beforeEscrowError
	if errors.As(err, &before) {
		inner = before.error // beforeEscrowError has no Unwrap: its inner error is read here
	}
	var notSent *notSentError
	if errors.As(inner, &notSent) || errors.Is(inner, exec.ErrNotFound) {
		return txRecord{sub: sub, class: txNotSent, fee: 0}
	}
	rec := txRecord{sub: sub, class: txUnknown, fee: -1}
	if d := parseTxDoc(out); d != nil {
		rec.hash = d.txhash
	}
	return rec
}

// commitAnchored says whether the miner's commit for this job is anchored on chain, read
// from the text of a get-commit query. The marker is searched in the output, as the
// prototype does: the command is judged by its return code and its text together.
func (c *chainClient) commitAnchored(key string) bool { return c.readCommit(key) == readThere }

func (c *chainClient) readCommit(key string) reading {
	_, got := c.anchoredCommit(key)
	return got
}

// anchoredCommit is the record that commitAnchored reads.
func (c *chainClient) anchoredCommit(key string) (map[string]any, reading) {
	rec, got := c.commitOf(key, 120)
	if got != readThere {
		return nil, got
	}
	value, _ := gField(rec, "resultCommit", "result_commit")
	if result, _ := value.(string); result == "" {
		return nil, readFailed
	}
	return rec, readThere
}

// commitOf reads the record of a commit, <job>__<miner>.
func (c *chainClient) commitOf(key string, timeoutS int) (map[string]any, reading) {
	var doc map[string]any
	var got reading
	if c.useREST() {
		segment, ok := restSegment(key)
		if !ok {
			return nil, readFailed
		}
		doc, got = c.readJSON(c.restBase(), jobsPath+"commit/"+segment, timeoutS)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "jobs"}, "get-commit", []string{key}, append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		doc, got = queryJSON(runCommand(argv, timeoutS))
	}
	if got != readThere {
		return nil, got
	}
	rec, _ := doc["commit"].(map[string]any)
	if rec == nil {
		return nil, readFailed
	}
	return rec, readThere
}

// settle pays the winners out of the escrow and slashes the divergent answers, on the
// chain's own verdict of which answers agree. Idempotent. An error return means the command
// never ran; a refused settlement is a settleOut with the chain's reason.
func (c *chainClient) settle(jid string, reward int64, client string, thresholdBps int64) (*settleOut, error) {
	return c.settleMetered(jid, reward, client, thresholdBps, nil)
}

// settleMetered is settle that records what its broadcast did in the meter.
func (c *chainClient) settleMetered(jid string, reward int64, client string, thresholdBps int64, meter *txMeter) (*settleOut, error) {
	out, err := c.txFrom(client, "settle-semantic", []string{jid, strconv.FormatInt(reward, 10), strconv.FormatInt(thresholdBps, 10)}, nil, meter)
	until := time.Now().Add(c.lifetime()) // at the latest: the command dated the transaction before it ended
	accepted, over := false, true
	why := ""
	if err == nil {
		looks := 24
		if !c.cfg.workloadGate {
			looks = max(1, int(c.lifetime()/(2*time.Second))) // one every 2 s, up to its timeout
		}
		var rec txRecord
		rec, why = c.txVerdict(out, looks)
		if !c.cfg.workloadGate && rec.class == txUnknown {
			if over = c.outlived(until); over && rec.hash != "" { // it may have entered a block after the last look
				if last, reason := c.txVerdict(out, 1); last.class != txUnknown {
					rec, why = last, reason
				}
			}
		}
		rec.sub = "settle-semantic"
		meter.add(rec)
		if c.cfg.workloadGate && rec.class == txCheckRefused {
			return &settleOut{sequenceRefused: rec.code != nil && *rec.code == 32, Reason: workloadbudget.RejectedAtCheckTx + why}, nil
		}
		accepted = rec.class == txIncludedOK
	} else {
		rec := failedRunRecord("settle-semantic", out, err)
		meter.add(rec)
		if c.cfg.workloadGate && rec.class == txNotSent {
			if workloadbudget.MissingPrimary(err.Error()) || strings.HasPrefix(err.Error(), workloadbudget.DeferredSettlement) {
				return &settleOut{Reason: err.Error()}, nil
			}
			return &settleOut{Reason: workloadbudget.DeferredSettlement + err.Error()}, nil
		}
		if !c.cfg.workloadGate && rec.class == txUnknown {
			over = c.outlived(until)
		}
		why = errTypeName(err)
		var stopped *notSentError
		if errors.As(err, &stopped) {
			why = err.Error() // the dry run's reason or the fee above the reserve, with its figures
		}
	}
	if accepted {
		meter.reached(stageSettled)
		return &settleOut{Settled: true}, nil
	}
	if c.cfg.workloadGate {
		records := meter.records()
		if len(records) > 0 {
			switch records[len(records)-1].class {
			case txUnknown:
				return &settleOut{Unknown: true, Reason: workloadbudget.UnconfirmedSettlement + why}, nil
			case txIncludedFailed:
				return &settleOut{Reason: workloadbudget.FailedSettlement + why}, nil
			}
		}
	}
	paid, known := c.jobSettlementStatus(jid)
	if paid {
		why = ""
	}
	if known && !paid {
		c.warnSettleFailure(jid, why)
	}
	result := &settleOut{Settled: paid, Unknown: !known, Reason: why}
	if !over && !paid {
		result.Unknown, result.until = true, until
	}
	return result, nil
}

func (c *chainClient) jobSettlementStatus(jid string) (bool, bool) {
	state := c.jobState(jid)
	return jobPaid(state), state != ""
}

// jobState is the state of a job on chain, "" when it was not read.
func (c *chainClient) jobState(jid string) string {
	state, _ := c.readJob(jid)
	return state
}

// readJob is jobState that tells a job the chain does not hold from one that could not be read.
func (c *chainClient) readJob(jid string) (string, reading) {
	var doc map[string]any
	var got reading
	if c.useREST() {
		doc, got = c.readJSON(c.restBase(), jobsPath+"job/"+jid, 60)
	} else {
		argv := append([]string{"dendrad", "query", "jobs", "get-job", jid, "--output", "json"}, nodeFlags(c.cfg)...)
		doc, got = queryJSON(runCommand(argv, 60))
	}
	if got != readThere {
		return "", got
	}
	rec, _ := doc["job"].(map[string]any)
	id, _ := gField(rec, "jobId", "job_id")
	state, _ := rec["state"].(string)
	if id != jid || state == "" {
		return "", readFailed
	}
	return state, readThere
}

func stateHas(state string, markers ...string) bool {
	for _, marker := range strings.Split(state, "+") {
		if slices.Contains(markers, marker) {
			return true
		}
	}
	return false
}

// jobPaid says that the escrow went to the miner. jobClosed adds the escrow returned to the client:
// the chain refuses any settlement of the two (x/jobs/keeper/job_state.go).
func jobPaid(state string) bool   { return stateHas(state, "paid", "settled") }
func jobClosed(state string) bool { return jobPaid(state) || stateHas(state, "refunded") }

// settleWarned holds the jobs whose settlement refusal was already printed, once per job.
var settleWarned sync.Map

// warnSettleFailure is loud on draw parity: the committee is computed twice, here off-chain
// and by the chain at settlement, and when the two diverge the miner that did the work is
// never paid and the escrow stays locked without a single message on chain.
func (c *chainClient) warnSettleFailure(jid, why string) {
	if _, loaded := settleWarned.LoadOrStore(jid, true); loaded {
		return
	}
	c.logf("settlement refused  job=%s: %s", jid, why)
	low := strings.ToLower(why)
	if strings.Contains(low, "primary") || strings.Contains(low, "committee") {
		c.logf("  ^^ draw divergence: the chain designated a different primary from the one that served the job. " +
			"The miner that did the work will not be paid and the escrow stays locked. Known causes: a committee " +
			"seed absent or stale on the client side, or a desynchronized stake weighting. Check `query jobs " +
			"get-beacon <jid>` and draw parity.")
	}
}

// membersOf reads the `members` of an assigned-committee answer: a list of texts, nil when the
// field is absent, not a list, or holds anything but texts. A member that is not a text names no
// miner, so the whole committee is unreadable.
func membersOf(doc map[string]any) []string {
	list, ok := doc["members"].([]any)
	if !ok {
		return nil
	}
	members := make([]string, 0, len(list))
	for _, item := range list {
		member, ok := item.(string)
		if !ok {
			return nil
		}
		members = append(members, member)
	}
	return members
}

// restCommittee reads the committee over REST. The route refuses while the job's seed is not
// revealed, which is a failed read here (no members), as it is on the CLI.
func (c *chainClient) restCommittee(jid string) ([]string, error) {
	segment, ok := restSegment(jid)
	if !ok {
		return nil, errors.New("the job id is not usable in a REST path")
	}
	doc := c.restJSON(jobsPath+"assigned_committee/"+segment, 20)
	if doc == nil {
		return nil, errors.New("the committee could not be read")
	}
	return membersOf(doc), nil
}

// assignedCommittee reads the committee the chain drew for this job, polling until the seed
// is revealed: the query refuses while it is not, and its polling replaces any wait on the
// beacon. There is never a silent local redraw: a local draw that diverged would send the
// work to a miner the chain will never pay.
func (c *chainClient) assignedCommittee(jid string, k int, timeoutS int, poll time.Duration) ([]string, error) {
	deadline := time.Now().Add(time.Duration(timeoutS) * time.Second)
	argv := dendradArgv([]string{"dendrad", "query", "jobs"}, "assigned-committee", []string{jid},
		append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
	last := ""
	for {
		text, members, err := "", []string{}, error(nil)
		if c.useREST() {
			members, err = c.restCommittee(jid)
		} else {
			text, err = runCommand(argv, 60)
			if err == nil && strings.TrimSpace(text) != "" {
				var doc map[string]any
				if json.Unmarshal([]byte(text), &doc) == nil {
					members = membersOf(doc)
				}
			}
		}
		if len(members) > 0 {
			if k > 0 && len(members) < k {
				return nil, fmt.Errorf("assigned-committee %s: incomplete committee (%d < %d) - "+
					"not enough registered miners to seal at k=%d.", jid, len(members), k, k)
			}
			if k > 0 && len(members) > k {
				return members[:k], nil
			}
			return members, nil
		}
		last = "response with no members (`members` field empty or omitted)"
		if err != nil {
			last = clip(strings.ReplaceAll(strings.TrimSpace(text), "\n", " "), 300)
			if last == "" {
				last = fmt.Sprintf("%v", err)
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("assigned-committee %s: the chain returned no committee within %ds "+
				"(last reason: %s). Refusing to re-derive locally: a local draw that diverged would send the work "+
				"to a miner the chain will never pay.", jid, timeoutS, last)
		}
		time.Sleep(poll)
	}
}

// getBeacon reads the anchored committee seed of this job, "" when it is absent or not yet
// revealed. Both seed formats are accepted: the historical height:index form and the
// 64-character hex VRF output. A "" here is a stop for the caller, never a default.
func (c *chainClient) getBeacon(jid string) string {
	var doc map[string]any
	if c.useREST() {
		segment, ok := restSegment(jid)
		if !ok {
			return ""
		}
		doc = c.restJSON(jobsPath+"beacon/"+segment, 120)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "jobs"}, "get-beacon", []string{jid}, append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		text, err := runCommand(argv, 120)
		if err != nil || json.Unmarshal([]byte(text), &doc) != nil {
			return ""
		}
	}
	beacon, _ := doc["beacon"].(map[string]any)
	seed, _ := beacon["seed"].(string)
	if !reSeed.MatchString(seed) {
		return ""
	}
	return seed
}
