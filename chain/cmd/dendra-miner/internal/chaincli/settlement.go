package chaincli

import (
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// SettlementFeeCap is the most a settlement may pay in udndr: one million units of gas at the 0.0025 udndr the
// mainnet host expects (dendra/ops/hote/mainnet-host/dendra_host.sh::gas_prices_mainnet).
const SettlementFeeCap = 2500

// settlementGasAdjustment is the margin over the simulated gas, and the gas the broadcast then pays in full. The
// gateway settles the same message at the same margin, from a measured 108 000 units of gas
// (cmd/dendra-gateway/gas.go::privateSettleGasAdjustment); 1.6 would pay about 45 % more on every settlement.
const settlementGasAdjustment = "1.10"

// ErrRefusedUnsent allows another attempt after a transient refusal that could not take a fee.
var ErrRefusedUnsent = errors.New("settlement was not admitted, retry later")

// ErrSettlementRejected ends attempts for a job after a definite, free refusal.
var ErrSettlementRejected = errors.New("settlement was refused before inclusion")

// ErrSettlementSimulation identifies a refusal before a reservation or broadcast.
var ErrSettlementSimulation = errors.New("simulation refused")

var requiredSettlementFee = regexp.MustCompile(`required: ([0-9]{1,78}udndr)\b`)

func settlementPriceAdvice(price, reason string) string {
	minimum := "unavailable"
	if match := requiredSettlementFee.FindStringSubmatch(reason); match != nil {
		minimum = match[1]
	}
	return fmt.Sprintf("gas price %s, node's required fee %s, check the node's minimum gas price and set %s accordingly", price, minimum, GasPriceEnv)
}

var settlementGasEstimate = regexp.MustCompile(`(?m)^gas estimate: ([0-9]{1,18})$`)

// Only a failure to establish the connection proves the request did not reach the node.
// A timeout waiting for the reply, a reset or an unreadable response leaves admission unknown.
var settlementDialFailure = regexp.MustCompile(`^(Error: )?post failed: Post "[^"[:space:]]+": dial tcp( \S+: (connect: (connection refused|connection timed out|network is unreachable|no route to host)|i/o timeout)|: lookup \S+( on \S+)?: (no such host|[Tt]emporary failure in name resolution|server misbehaving|(read udp \S+: )?i/o timeout))$`)

// The SDK may print several passphrase prompts before its final keyring error.
// Only local diagnostics can release the reservation. A failed POST can lose its reply.
func settlementKeyFailure(stderr, id string) bool {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for _, line := range lines[:len(lines)-1] {
		switch line {
		case "incorrect passphrase", "EOF", "password must be at least 8 characters":
		default:
			return false
		}
	}
	last := strings.TrimPrefix(lines[len(lines)-1], "Error: ")
	return strings.HasPrefix(last, "failed to convert address field to address: ") ||
		strings.HasPrefix(last, "error retrieving key from keyring: ") ||
		strings.HasPrefix(last, "couldn't open keyring for ") ||
		last == "key with name "+id+" not found" || last == id+".info: key not found" ||
		last == "too many failed passphrase attempts" || last == "incorrect passphrase" ||
		last == "Specified keyring backend not available" || last == "unknown keyring backend"
}

// refusedUnsent classifies a readable, nonzero sync response. Other codes end this job's
// attempts, including an oversized transaction or gas exhaustion at the simulated limit.
func refusedUnsent(answer wire.Object, code uint64) error {
	if wire.Text(answer["codespace"]) == "sdk" {
		switch code {
		case 5, 13, 20, 32:
			return ErrRefusedUnsent
		}
	}
	return ErrSettlementRejected
}

// SettleAnswer simulates a settlement, then reserves a single paid broadcast before signing it. from is the
// bech32 address of the key c.ID: the SDK takes only an address under --dry-run (client/context.go::GetFromFields).
// approve is told the fee in udndr that the simulation implies and may refuse it; the caller checks the job and owns
// the durable reservation (claim). A hash is returned only after admission.
func (c *Chain) SettleAnswer(job, from string, approve func(fee uint64) error, claim func() error) (attempted bool, hash string, err error) {
	if c.ChainID != "dendra" || !strings.HasPrefix(from, "dendra1") {
		return false, "", ErrMessageRefused
	}
	price, err := GasPrice(c.ChainID, os.Getenv(GasPriceEnv))
	if err != nil {
		return false, "", err
	}
	args := []string{"tx", "jobs", "settle-semantic"}
	rest := append(c.KeyFlags(), "--chain-id", c.ChainID, "--yes", "--output", "json")
	if c.Home != "" {
		rest = append(rest, "--home", c.Home)
	}
	rest = append(rest, c.NodeFlags()...)
	pos := []string{"--", job, "0", "0"} // Reward and threshold are unused in optimistic mode.
	dry := append(append(append(args, "--from", from), rest...), "--dry-run", "--gas-adjustment", settlementGasAdjustment, "--gas-prices", price)
	_, stderr, err := Command(c.Input(), append(dry, pos...)...)
	if err != nil {
		reason := Cause(err, stderr)
		advice := settlementPriceAdvice(price, stderr)
		if strings.Contains(stderr, "insufficient funds") {
			// The SDK's dry run carries client/flags.DefaultGasLimit before it has an estimate.
			advice += fmt.Sprintf("; fund the signing account for the larger of the simulation fee (%s udndr) and the broadcast fee plus the signing reserve", settlementFee(price, 200000))
		}
		return false, "", fmt.Errorf("%w: %s; %s", ErrSettlementSimulation, reason, advice)
	}
	match := settlementGasEstimate.FindStringSubmatch(stderr)
	if len(match) == 0 {
		return false, "", fmt.Errorf("simulation returned no gas estimate")
	}
	gas, _ := strconv.ParseInt(match[1], 10, 64)
	fee := settlementFee(price, gas)
	if fee == nil {
		return false, "", ErrGasPrice
	}
	if gas <= 0 || fee.Sign() <= 0 || fee.Cmp(big.NewInt(SettlementFeeCap)) > 0 {
		return false, "", fmt.Errorf("estimated fee %s udndr is outside 1..%d udndr, check the gas price and estimate", fee, SettlementFeeCap)
	}
	lock := lockFor(c.ID)
	lock.Lock()
	defer lock.Unlock()
	if err := approve(fee.Uint64()); err != nil {
		return false, "", err
	}
	if err := claim(); err != nil {
		return false, "", err
	}
	// The broadcast signs with the key name; only the simulation needs the address.
	flags := []string{"--gas", match[1], "--fees", fee.String() + "udndr", "--broadcast-mode", "sync"}
	send := append(append(append(args, "--from", c.ID), rest...), flags...)
	out, stderr, err := Command(c.Input(), append(send, pos...)...)
	answer, code, ok := Transaction(out)
	if ok && code != 0 {
		if InMempoolCache(answer, code) {
			return true, "", fmt.Errorf("transaction already in the mempool cache (code %d), inclusion is unknown", code)
		}
		refusal := refusedUnsent(answer, code)
		if code == 13 && errors.Is(refusal, ErrRefusedUnsent) {
			return true, "", fmt.Errorf("%w (code %d): %s", refusal, code, settlementPriceAdvice(price, wire.Text(answer["raw_log"])))
		}
		return true, "", fmt.Errorf("%w (code %d)", refusal, code)
	}
	if err != nil {
		var exit *exec.ExitError
		if out == "" && errors.As(err, &exit) && exit.ExitCode() == 1 && settlementKeyFailure(stderr, c.ID) {
			return true, "", fmt.Errorf("%w: local keyring failed (exit 1), expected to sign as %q, check the key name, backend and passphrase before retry", ErrRefusedUnsent, c.ID)
		}
		if out == "" && ((errors.As(err, &exit) && settlementDialFailure.MatchString(strings.TrimSpace(stderr))) ||
			errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, exec.ErrNotFound)) {
			return true, "", fmt.Errorf("%w: %v", ErrRefusedUnsent, txProcessError(err, stderr))
		}
		return true, "", fmt.Errorf("broadcast result unknown: %w", txProcessError(err, stderr))
	}
	if !ok {
		return true, "", errors.New("broadcast response unreadable")
	}
	return true, wire.Text(answer["txhash"]), nil
}

func settlementFee(price string, gas int64) *big.Int {
	// Match the SDK's ceiling of gas times gas price with exact arithmetic.
	whole, fraction, _ := strings.Cut(strings.TrimSuffix(price, "udndr"), ".")
	rate, ok := new(big.Rat).SetString(whole + "." + fraction + "0")
	if !ok {
		return nil
	}
	cost := rate.Mul(rate, new(big.Rat).SetInt64(gas))
	fee := new(big.Int).Quo(cost.Num(), cost.Denom())
	if new(big.Int).Rem(cost.Num(), cost.Denom()).Sign() != 0 {
		fee.Add(fee, big.NewInt(1))
	}
	return fee
}
