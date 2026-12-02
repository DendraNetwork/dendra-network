package main

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// The gas of the gateway's transactions. The mainnet's nodes set a non-zero minimum gas price
// (node.minimum_gas_prices), and neither open-job nor settle-semantic is exempt from it
// (chain/app/free_work.go::freeWorkMiner): a transaction sent without a fee is refused at
// CheckTx. The gateway pays as the miner kit does: `--gas auto --gas-adjustment 1.6
// --gas-prices <price>` (chain/cmd/dendra-miner/internal/chaincli/chain.go::Chain.TxRetry),
// the price read from the same variable with the same grammar (chaincli/chain.go::GasPrice).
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

// gasFlags is what a signed transaction carries for its fee: nothing on the testnet without a
// price, the kit's three flags otherwise. A price the grammar refuses is an error, and the
// transaction is never sent (outcome (a) of the ledger).
func gasFlags(chainID, raw string) ([]string, error) {
	price, err := gasPrice(chainID, raw)
	if err != nil {
		return nil, err
	}
	if price == "" {
		return nil, nil
	}
	return []string{"--gas", "auto", "--gas-adjustment", "1.6", "--gas-prices", price}, nil
}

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
// kit's do (chaincli/chain.go::lockFor), so that two questions never race for one sequence.
var signing sync.Map // key name -> *sync.Mutex

func signLock(key string) *sync.Mutex {
	m, _ := signing.LoadOrStore(key, &sync.Mutex{})
	return m.(*sync.Mutex)
}
