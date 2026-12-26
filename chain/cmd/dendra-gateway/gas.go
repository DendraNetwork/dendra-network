package main

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The gas of the gateway's transactions. The mainnet's nodes set a non-zero minimum gas price
// (node.minimum_gas_prices), and neither open-job nor settle-semantic is exempt from it
// (chain/x/jobs/keeper/free_work.go::Keeper.FreeWork): a transaction sent without a fee is refused at
// CheckTx. The gateway reads the price from the same variable with the same grammar as the
// kit (chaincli/chain.go::GasPrice).
// The kit's package is internal and is not imported; gas_test.go reads the kit's source and
// checks its pattern, its testnet id and its decimal bound against these.

const gasPriceEnv = "DENDRA_MIN_GAS_PRICES"

// gasTestnetChainID is the running testnet, whose nodes start at 0udndr: the one chain where an
// absent or zero price is allowed.
const gasTestnetChainID = "dendra-testnet"

// gasMaxDecimals bounds the fractional digits of a price, as the kit does.
const gasMaxDecimals = 18

var gasPricePattern = regexp.MustCompile(`^([0-9]+)(\.([0-9]+))?udndr$`)

var errGasPrice = errors.New("gas price refused")

// gasPrice validates the price for the chain: "" when no price is sent (the testnet only), the
// price itself otherwise. Outside the testnet the price is required, never defaulted, never zero.
func gasPrice(chainID, raw string) (string, error) {
	testnet := chainID == gasTestnetChainID
	if raw == "" {
		if testnet {
			return "", nil
		}
		return "", fmt.Errorf("%w: %s is not set for chain %q; outside the running testnet the price is required and never defaulted", errGasPrice, gasPriceEnv, chainID)
	}
	m := gasPricePattern.FindStringSubmatch(raw)
	if m == nil {
		return "", fmt.Errorf("%w: %s %q must be a plain decimal followed by udndr", errGasPrice, gasPriceEnv, raw)
	}
	if len(m[3]) > gasMaxDecimals {
		return "", fmt.Errorf("%w: %s %q has more than %d decimals", errGasPrice, gasPriceEnv, raw, gasMaxDecimals)
	}
	if strings.Trim(m[1]+m[3], "0") == "" {
		if testnet {
			return "", nil
		}
		return "", fmt.Errorf("%w: %s %q is zero, refused outside the running testnet", errGasPrice, gasPriceEnv, raw)
	}
	return raw, nil
}

const (
	publicGasAdjustment = "1.6"
	// At four million gas, this allows 64 changes to the live and held job scans at the
	// observed 7000 gas per change, with 32000 gas left for other changes. The private
	// quote expires in one block. Chain activity can exceed this operating envelope.
	privateOpenGasAdjustment = "1.12"
	// The usual optimistic settlement reads the anchored committee and one commit.
	// At 119250 gas, this leaves 11925 gas; a settlement that runs out pays its fee for nothing.
	privateSettleGasAdjustment = "1.10"
)

// gasFee is the fee a transaction with this gas pays at this price, rounded up as the SDK rounds
// it (gas times the decimal price, the ceiling): false for a gas at or below zero, a price the
// grammar refuses, and a fee beyond int64.
func gasFee(gas int64, price string) (int64, bool) {
	m := gasPricePattern.FindStringSubmatch(price)
	if gas <= 0 || m == nil {
		return 0, false
	}
	p, ok := new(big.Rat).SetString(m[1] + "." + m[3] + "0")
	if !ok {
		return 0, false
	}
	fee := new(big.Rat).Mul(p, new(big.Rat).SetInt64(gas))
	q, r := new(big.Int).QuoRem(fee.Num(), fee.Denom(), new(big.Int))
	if r.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() || q.Sign() <= 0 {
		return 0, false
	}
	return q.Int64(), true
}

var reGasEstimate = regexp.MustCompile(`(?m)^gas estimate: ([0-9]{1,18})\s*$`)

// gasEstimate reads the gas a dry run printed (client/tx/tx.go::BroadcastTx, "gas estimate: N",
// the simulated gas already times the adjustment): false when no such line is there.
func gasEstimate(out string) (int64, bool) {
	all := reGasEstimate.FindAllStringSubmatch(out, -1)
	if len(all) == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(all[len(all)-1][1], 10, 64)
	return n, err == nil && n > 0
}

// signing holds one lock per signing key: the transactions of one key go one at a time, as the
// kit's do (chaincli/chain.go::lockFor), so that two questions never race for one sequence. A public
// settlement carries none (unordered.go) and takes its turn all the same.
var signing sync.Map // key name -> *signingKey

type signingKey struct {
	sync.Mutex
	openings atomic.Int32 // openings that wait for the key or are being sent
	held     time.Time    // since when they go before the payments, 0 for none held back; under the lock
}

func signLock(key string) *signingKey {
	k, _ := signing.LoadOrStore(key, &signingKey{})
	return k.(*signingKey)
}
