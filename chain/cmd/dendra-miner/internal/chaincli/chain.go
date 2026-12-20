package chaincli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Chain is one identity's view of the chain through the CLI: reads for everyone, transactions for its ID.
type Chain struct {
	Node, ChainID, ID, KeyDir, Backend, Pass, Home string
	// CommitKit supplies the daemon's kit flags or postpones a commit while its epoch is unread.
	CommitKit func() ([]string, error)
}

// NodeFlags points a call at the configured node.
func (c *Chain) NodeFlags() []string {
	if c.Node != "" {
		return []string{"--node", c.Node}
	}
	return nil
}

// KeyFlags names the keyring a signing call opens.
func (c *Chain) KeyFlags() []string {
	f := []string{"--keyring-backend", c.Backend}
	if c.KeyDir != "" {
		f = append(f, "--keyring-dir", c.KeyDir)
	}
	return f
}

// Input is what a signing call reads on stdin: the passphrase twice, or nothing.
func (c *Chain) Input() string {
	if c.Pass == "" {
		return ""
	}
	return c.Pass + "\n" + c.Pass + "\n"
}

// Read runs a read-only command, inserting the node flags before a "--" terminator.
func (c *Chain) Read(args ...string) (wire.Object, error) {
	i := len(args)
	for n, arg := range args {
		if arg == "--" {
			i = n
			break
		}
	}
	all := append(append(append([]string{}, args[:i]...), c.NodeFlags()...), args[i:]...)
	out, _, err := Command("", all...)
	if err != nil {
		return nil, err
	}
	return wire.Parse([]byte(out))
}

// Query runs `query jobs <sub>`; a get-miner that the node answers NotFound is {"absent": true}.
func (c *Chain) Query(sub string, pos ...string) (wire.Object, error) {
	args := []string{"query", "jobs", sub, "--output", "json"}
	args = append(args, c.NodeFlags()...)
	args = append(args, "--")
	args = append(args, pos...)
	out, stderr, err := Command("", args...)
	if err != nil {
		if sub == "get-miner" && strings.HasPrefix(strings.TrimPrefix(stderr, "Error: "), "rpc error: code = NotFound") {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return wire.Object{"absent": true}, nil
			}
		}
		return nil, err
	}
	return wire.Parse([]byte(out))
}

// Messages limits Tx and TxRetry to these jobs messages (G73 section 7). The paid settlement has
// its own entry point, SettleAnswer, to cap the fee and reserve a single broadcast.
var Messages = map[string]bool{
	"create-miner": true, "update-miner": true, "rotate-miner-keys": true, "delete-miner": true,
	"declare-judge": true, "create-commit": true, "prove-availability": true, "adjudicate-dispute": true,
	"claim-subsidy": true, "set-served-models": true, "add-stake": true,
	// unbond-stake is signed by the `stake` verb alone, for the creator of the miner, on the operator's request from the
	// app (stake_cli_test.go::TestStakeMessagesAreTheStakeVerbsOnly): no task of the daemon withdraws a stake.
	"unbond-stake": true,
}

// WorkMessages are the messages the chain exempts from fees within a quota (R153,
// x/jobs/keeper/free_work.go::freeWorkMiner): registration, the served models, the judge declaration,
// commitments (answers, verdicts, markers) and presence. The kit sends them without a fee first; past the
// quota, or when the chain does not grant the exemption (a judge declaration with missed draws, a gas above
// free_tx_max_gas), the node refuses them with code 13 and the kit sends them once more, paying
// (TxRetry). fees_test.go::TestWorkMessagesAreTheChainsExemption reads the chain's list from its source.
var WorkMessages = map[string]bool{"create-miner": true, "create-commit": true, "prove-availability": true,
	"set-served-models": true, "declare-judge": true}

// GasPriceEnv names the minimum gas price the kit pays at: the same variable as the node's, with the same
// grammar (docker/entrypoint-chain.sh::dendra_min_gas_prices, G51, R116).
const GasPriceEnv = "DENDRA_MIN_GAS_PRICES"

// testnetChainID is the running testnet, whose nodes start at 0udndr (chain/app/epoch_guard.go,
// epoch14GenesisChainID; docker/entrypoint-chain.sh::dendra_min_gas_prices).
const testnetChainID = "dendra-testnet"

// ErrGasPrice is a refusal of the gas price: malformed, zero outside the running testnet, or not declared
// where one is required.
var ErrGasPrice = errors.New("gas price")

var gasPricePattern = regexp.MustCompile(`^([0-9]+)(\.([0-9]+))?udndr$`)

// GasPrice is the price a paying transaction of chainID carries, read from raw (the value of GasPriceEnv).
// The empty answer with no error is the zero price of the running testnet: no fee is sent. raw must be a
// plain decimal followed by udndr, at most 18 decimals, no sign, blank, exponent or list. Zero in any
// spelling is the testnet's alone. Outside the testnet an empty raw is a refusal, never a default: the
// mainnet price is the one its genesis decides (G1), and a kit that guessed it would either be refused by
// every node or overpay.
func GasPrice(chainID, raw string) (string, error) {
	testnet := chainID == testnetChainID
	if raw == "" {
		if testnet {
			return "", nil
		}
		return "", fmt.Errorf("%w: %s is not set for chain %q, which requires a declared gas price", ErrGasPrice, GasPriceEnv, chainID)
	}
	m := gasPricePattern.FindStringSubmatch(raw)
	if m == nil {
		return "", fmt.Errorf("%w: %s %q must be a plain decimal followed by udndr", ErrGasPrice, GasPriceEnv, raw)
	}
	if len(m[3]) > 18 {
		return "", fmt.Errorf("%w: %s %q has more than 18 decimals", ErrGasPrice, GasPriceEnv, raw)
	}
	if strings.Trim(m[1]+m[3], "0") == "" {
		if testnet {
			return "", nil
		}
		return "", fmt.Errorf("%w: %s %q is zero, but chain %q requires a positive gas price", ErrGasPrice, GasPriceEnv, raw, chainID)
	}
	return raw, nil
}

// insufficientFee says whether a broadcast answer is the ante's fee refusal: code 13 of the sdk codespace
// (sdkerrors.ErrInsufficientFee, app/ante.go::validatorMinGasPriceFee), on a well-formed answer.
func insufficientFee(out string) bool {
	d, code, ok := Transaction(out)
	return ok && code == 13 && wire.Text(d["codespace"]) == "sdk"
}

var signing sync.Map // identity -> *sync.Mutex

func lockFor(id string) *sync.Mutex {
	m, _ := signing.LoadOrStore(id, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// ErrMessageRefused is the answer to a message outside Messages, or a call under the relay domain.
var ErrMessageRefused = errors.New("transaction refused before signing")

// Tx signs one message, retrying a broadcast that reports a sequence mismatch.
// Its callers infer the broadcast outcome from the returned output.
func (c *Chain) Tx(sub string, pos []string, flags []string) (string, error) {
	out, err := c.TxRetry(sub, pos, flags, func(out string) bool {
		return strings.Contains(out, "account sequence mismatch")
	})
	if _, failed := err.(*TxProcessError); failed {
		err = nil
	}
	return out, err
}

// TxRetry signs one message, up to six times while retry says so. All transactions of one identity in
// this process are serialized, so the daemon, the judge and presence never race for a sequence.
// The final attempt's output remains available for checking the broadcast even on a TxProcessError.
//
// The fee (G51, R153): a work message goes out without a fee, and the first answer that is the ante's fee
// refusal sends it once more at the gas price of GasPrice; any other message pays from its first attempt.
// The fee is `--gas-prices` over the simulated gas: the CLI rounds gas times price up, as the ante does.
// A paying message with no price where one is required is refused before the CLI runs; a work message
// refused for its fee without one comes back with the node's answer and an error naming the price.
func (c *Chain) TxRetry(sub string, pos, flags []string, retry func(string) bool) (string, error) {
	if !Messages[sub] {
		return "", fmt.Errorf("%w: %q is not a miner message", ErrMessageRefused, sub)
	}
	if c.ChainID == "" || strings.Contains(c.ChainID, "/relay-write/") {
		return "", fmt.Errorf("%w: chain id %q", ErrMessageRefused, c.ChainID)
	}
	if sub == "create-commit" && c.CommitKit != nil && !slices.Contains(flags, "--kit-version") {
		kitFlags, err := c.CommitKit()
		if err != nil {
			return "", err
		}
		flags = append(slices.Clone(flags), kitFlags...)
	}
	price, priceErr := GasPrice(c.ChainID, os.Getenv(GasPriceEnv))
	pay := !WorkMessages[sub]
	if pay && priceErr != nil {
		return "", fmt.Errorf("%w: %s pays a fee: %w", ErrMessageRefused, sub, priceErr)
	}
	argv := func(pay bool) []string {
		args := append([]string{"tx", "jobs", sub}, flags...)
		if pay && price != "" {
			args = append(args, "--gas-prices", price)
		}
		args = append(args, "--from", c.ID)
		args = append(args, c.KeyFlags()...)
		args = append(args, "--chain-id", c.ChainID, "--gas", "auto", "--gas-adjustment", "1.6", "--yes", "--output", "json")
		if c.Home != "" {
			args = append(args, "--home", c.Home)
		}
		args = append(args, c.NodeFlags()...)
		args = append(args, "--")
		return append(args, pos...)
	}
	lock := lockFor(c.ID)
	lock.Lock()
	defer lock.Unlock()
	var out, stderr string
	var runErr error
	for attempt := 0; attempt < 6; attempt++ {
		out, stderr, runErr = Command(c.Input(), argv(pay)...)
		if runErr != nil {
			out += stderr
		}
		if !pay && insufficientFee(out) {
			if priceErr != nil {
				return out, fmt.Errorf("%s refused for its fee past the free quota: %w", sub, priceErr)
			}
			if price != "" {
				pay = true
				continue
			}
		}
		if !retry(out) {
			break
		}
		time.Sleep(time.Duration((1 + 0.8*float64(attempt)) * float64(time.Second)))
	}
	if runErr != nil {
		return out, txProcessError(runErr, stderr)
	}
	return out, nil
}

// Transaction reads a broadcast answer: the document, its code, and whether both are well formed.
func Transaction(out string) (wire.Object, uint64, bool) {
	d, err := wire.Parse([]byte(out))
	if err != nil || !wire.HashPattern.MatchString(wire.Text(d["txhash"])) {
		return nil, 0, false
	}
	code, ok := wire.ZeroUint(d, "code")
	return d, code, ok && code <= 0xffffffff
}

// InMempoolCache identifies the SDK response for a transaction the node has already seen.
func InMempoolCache(d wire.Object, code uint64) bool {
	return (code == 19 && wire.Text(d["codespace"]) == "sdk") || strings.Contains(strings.ToLower(wire.Text(d["raw_log"])), "already in mempool cache")
}

// Fate waits for a broadcast that the mempool accepted to land in a block: its height, and whether it
// executed with code 0.
func (c *Chain) Fate(out string) (uint64, bool) {
	d, code, ok := Transaction(out)
	if !ok || code != 0 {
		return 0, false
	}
	hash := wire.Text(d["txhash"])
	for attempt := 0; attempt < 24; attempt++ {
		r, err := c.Read("query", "tx", hash, "--output", "json")
		if err == nil && strings.EqualFold(wire.Text(r["txhash"]), hash) {
			h, hok := wire.ZeroUint(r, "height")
			rc, cok := wire.ZeroUint(r, "code")
			if hok && h > 0 && h <= 0x7fffffffffffffff && cok && rc <= 0xffffffff {
				return h, rc == 0
			}
		}
		time.Sleep(2 * time.Second)
	}
	return 0, false
}

// Matches says whether the chain holds expected as the result commitment of key.
func (c *Chain) Matches(key, expected string) bool {
	if expected == "" {
		return false
	}
	d, err := c.Query("get-commit", key)
	if err != nil {
		return false
	}
	r := wire.Obj(d["commit"])
	if r == nil {
		return false
	}
	v, ok := r["resultCommit"]
	if !ok {
		v = r["result_commit"]
	}
	return wire.Text(v) == expected
}

// Status is the node's sync information, or nil.
func (c *Chain) Status() wire.Object {
	d, err := c.Read("status")
	if err != nil {
		return nil
	}
	if s := wire.Obj(d["sync_info"]); s != nil {
		return s
	}
	return wire.Obj(d["SyncInfo"])
}

// ErrChainID is a refusal of the chain identity.
var ErrChainID = errors.New("chain identity")

// PinChainID returns the chain id transactions are signed for. It is the configured one (the kit's network
// file, or DENDRA_CHAIN_ID where a bench still drives the miner by environment); the node only confirms
// it. Not configured is a refusal, and so is a node that names another network. Before step 0 the node's
// answer alone was enough (loop.go::openMiner), so whoever answered on the RPC chose what the miner signed
// for (M2 of the kit security audit). The Python reference (modea/chain_id.py) still accepts the node
// alone: a named difference of the equivalence bench.
func PinChainID(configured, fromNode string) (string, error) {
	configured, fromNode = strings.TrimSpace(configured), strings.TrimSpace(fromNode)
	if configured == "" {
		return "", fmt.Errorf("%w not configured: the network file names it, the node only confirms it", ErrChainID)
	}
	if strings.Contains(configured, "/relay-write/") {
		return "", fmt.Errorf("%w %q is the relay signing domain", ErrChainID, configured)
	}
	if fromNode != "" && fromNode != configured {
		return "", fmt.Errorf("%w mismatched: configured %q, node serves %q", ErrChainID, configured, fromNode)
	}
	return configured, nil
}
