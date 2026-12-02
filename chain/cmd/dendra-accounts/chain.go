package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// The chain as the service sees it: five reads and one send. The real one runs dendrad, the client binary of the
// chain (the same way dendra-gateway/tx.go does); the benches put a fake in its place (server_test.go::fakeChain).
type chain interface {
	keyAddress(ctx context.Context) (string, error)
	status(ctx context.Context) (nodeStatus, error)
	accountExists(ctx context.Context, address string) (bool, error)
	balance(ctx context.Context, address string) (int64, error)
	// send broadcasts the one transfer the service makes: openAmountUdndr from its key to address, valid up to
	// timeoutHeight.
	send(ctx context.Context, address string, timeoutHeight uint64) sendResult
}

type nodeStatus struct {
	chainID    string
	height     uint64
	catchingUp bool
}

// sendClass is what one broadcast did, as far as money goes.
type sendClass int

const (
	// sendRefused: the node's answer was read and its code is not zero. The transaction was refused at CheckTx: it
	// is in no mempool, it costs no fee, and it never reaches a block.
	sendRefused sendClass = iota
	// sendAccepted: the node's answer was read with code zero; the transaction is in the mempool.
	sendAccepted
	// sendUnknown: no readable answer (the CLI failed, timed out, printed no JSON). Nothing proves it was not
	// broadcast, so it is settled by its timeout height, never assumed refused.
	sendUnknown
)

type sendResult struct {
	class  sendClass
	txhash string
	detail string
}

// runner runs one command and returns its output, stdout then stderr, and an error when it could not start or did
// not exit with 0.
type runner func(ctx context.Context, argv []string) (string, error)

func execRunner(ctx context.Context, argv []string) (string, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// dendrad inherits nothing of the service's environment: it reads its keyring from the flags below, and nothing
	// the operator set for the service reaches it.
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp"}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

type cliChain struct {
	dendrad    string
	keyName    string
	keyringDir string
	node       string
	chainID    string
	gas        int64
	feeUdndr   int64
	run        runner
}

func (c *cliChain) keyringFlags() []string {
	return []string{"--keyring-backend", "test", "--keyring-dir", c.keyringDir}
}

func (c *cliChain) keyAddress(ctx context.Context) (string, error) {
	argv := append([]string{c.dendrad, "keys", "show", c.keyName, "-a"}, c.keyringFlags()...)
	out, err := c.run(ctx, argv)
	addr := strings.TrimSpace(out)
	if err != nil {
		return "", fmt.Errorf("the service key %q is not in %s (dendrad keys show: %s)", c.keyName, c.keyringDir, lastLine(out))
	}
	if !validAddress(addr) {
		return "", fmt.Errorf("dendrad keys show printed no account address for %q", c.keyName)
	}
	return addr, nil
}

func (c *cliChain) status(ctx context.Context) (nodeStatus, error) {
	out, err := c.run(ctx, []string{c.dendrad, "status", "--node", c.node})
	if err != nil {
		return nodeStatus{}, fmt.Errorf("the node does not answer (dendrad status: %s)", lastLine(out))
	}
	return parseStatus(out)
}

// parseStatus reads the status of the node. The SDK prints sync_info and node_info in snake case; older CometBFT
// printed SyncInfo and NodeInfo. A height that is absent or not a whole number is an error, never a zero.
func parseStatus(out string) (nodeStatus, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(lastJSON(out)), &doc); err != nil {
		return nodeStatus{}, fmt.Errorf("the node status is not JSON")
	}
	pick := func(a, b string) map[string]any {
		if v, ok := doc[a].(map[string]any); ok {
			return v
		}
		v, _ := doc[b].(map[string]any)
		return v
	}
	sync, info := pick("sync_info", "SyncInfo"), pick("node_info", "NodeInfo")
	if sync == nil || info == nil {
		return nodeStatus{}, fmt.Errorf("the node status has no sync_info or node_info")
	}
	hs, _ := sync["latest_block_height"].(string)
	h, err := strconv.ParseUint(hs, 10, 64)
	if err != nil || h == 0 {
		return nodeStatus{}, fmt.Errorf("the node status carries no height")
	}
	cu, ok := sync["catching_up"].(bool)
	if !ok {
		return nodeStatus{}, fmt.Errorf("the node status does not say whether it is catching up")
	}
	network, _ := info["network"].(string)
	if network == "" {
		return nodeStatus{}, fmt.Errorf("the node status names no chain")
	}
	return nodeStatus{chainID: network, height: h, catchingUp: cu}, nil
}

var reAccountNotFound = regexp.MustCompile(`code = NotFound[^\n]*\baccount\s+\S+\s+not found`)

// accountExists reads the account of an address. A NotFound answer about that account is "no account"; any other
// failure is an error, never a "no": a node that cannot be read must not look like a chain without the account.
func (c *cliChain) accountExists(ctx context.Context, address string) (bool, error) {
	argv := []string{c.dendrad, "query", "auth", "account", address, "--node", c.node, "--output", "json"}
	out, err := c.run(ctx, argv)
	if err != nil {
		if reAccountNotFound.MatchString(out) && strings.Contains(out, address) {
			return false, nil
		}
		return false, fmt.Errorf("the account of %s cannot be read: %s", address, lastLine(out))
	}
	var doc map[string]any
	if json.Unmarshal([]byte(lastJSON(out)), &doc) != nil || doc["account"] == nil {
		return false, fmt.Errorf("the account answer for %s is not an account", address)
	}
	return true, nil
}

// balance reads the udndr balance of an address. The amount is a decimal string of any size; one that does not fit
// an int64, or that is not a whole number, is an error.
func (c *cliChain) balance(ctx context.Context, address string) (int64, error) {
	argv := []string{c.dendrad, "query", "bank", "balance", address, "udndr", "--node", c.node, "--output", "json"}
	out, err := c.run(ctx, argv)
	if err != nil {
		return 0, fmt.Errorf("the balance of %s cannot be read: %s", address, lastLine(out))
	}
	return parseBalance(out)
}

func parseBalance(out string) (int64, error) {
	var doc struct {
		Balance *struct {
			Denom  string `json:"denom"`
			Amount string `json:"amount"`
		} `json:"balance"`
	}
	if err := json.Unmarshal([]byte(lastJSON(out)), &doc); err != nil || doc.Balance == nil {
		return 0, fmt.Errorf("the balance answer is not JSON with a balance")
	}
	if doc.Balance.Denom != "udndr" && doc.Balance.Denom != "" {
		return 0, fmt.Errorf("the balance answer is in %q, not udndr", doc.Balance.Denom)
	}
	n, ok := new(big.Int).SetString(doc.Balance.Amount, 10)
	if !ok || n.Sign() < 0 || !n.IsInt64() {
		return 0, fmt.Errorf("the balance %q is not a whole number of udndr", doc.Balance.Amount)
	}
	return n.Int64(), nil
}

// sendArgv is the one transaction the service ever builds. Its amount is the constant openAmountUdndr, never a value
// of the request; its gas and its fee are fixed at the start (config.go::feeFor), so no answer of the network can
// raise what one send costs.
func (c *cliChain) sendArgv(address string, timeoutHeight uint64) []string {
	argv := []string{c.dendrad, "tx", "bank", "send", c.keyName, address, fmt.Sprintf("%dudndr", openAmountUdndr)}
	argv = append(argv, c.keyringFlags()...)
	return append(argv,
		"--chain-id", c.chainID, "--node", c.node,
		"--gas", strconv.FormatInt(c.gas, 10), "--fees", fmt.Sprintf("%dudndr", c.feeUdndr),
		"--timeout-height", strconv.FormatUint(timeoutHeight, 10),
		"--broadcast-mode", "sync", "--yes", "--output", "json")
}

func (c *cliChain) send(ctx context.Context, address string, timeoutHeight uint64) sendResult {
	out, err := c.run(ctx, c.sendArgv(address, timeoutHeight))
	return classifySend(out, err)
}

// classifySend judges the CLI's answer. Only an answer read as JSON with a txhash decides: code zero is accepted,
// any other code refused. Everything else is unknown, whatever the exit status says: a CLI that timed out after the
// node took the transaction prints nothing, and reading that as a refusal would send twice.
func classifySend(out string, err error) sendResult {
	var doc struct {
		TxHash string          `json:"txhash"`
		Code   json.RawMessage `json:"code"`
		RawLog string          `json:"raw_log"`
	}
	if json.Unmarshal([]byte(lastJSON(out)), &doc) != nil || doc.TxHash == "" {
		detail := lastLine(out)
		if err != nil && detail == "" {
			detail = err.Error()
		}
		return sendResult{class: sendUnknown, detail: detail}
	}
	code := int64(0)
	if len(doc.Code) > 0 {
		n, perr := strconv.ParseInt(strings.Trim(string(doc.Code), `"`), 10, 64)
		if perr != nil {
			return sendResult{class: sendUnknown, txhash: doc.TxHash, detail: "unreadable code"}
		}
		code = n
	}
	if code != 0 {
		return sendResult{class: sendRefused, txhash: doc.TxHash, detail: fmt.Sprintf("code %d: %s", code, clip(doc.RawLog, 200))}
	}
	return sendResult{class: sendAccepted, txhash: doc.TxHash}
}

// lastJSON is the JSON object that ends an output: dendrad may print a notice before its answer, and it prints a query
// indented over many lines but a transaction on one. The object starts at the last line that opens a brace and
// from which the rest of the output is valid JSON.
func lastJSON(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			continue
		}
		if rest := strings.TrimSpace(strings.Join(lines[i:], "\n")); json.Valid([]byte(rest)) {
			return rest
		}
	}
	return ""
}

func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return clip(strings.TrimSpace(lines[len(lines)-1]), 300)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
