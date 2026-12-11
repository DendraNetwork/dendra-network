package main

import (
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
)

// The amounts of the service, in code and nowhere else: none is read from a request, and the money ones are not
// settings either, so an operator's typo cannot turn the service into a faucet.
const (
	// openAmountUdndr is what one opening sends (R273 e): 1 udndr, enough for the account to exist.
	openAmountUdndr int64 = 1
	// maxOpenAmountUdndr is the cap the amount is checked against at the start: 0 < amount <= cap.
	maxOpenAmountUdndr int64 = 1
	// dailyCap is the number of openings of one UTC day, for everyone together (R340: no limit per client). It only
	// keeps a day's sends under the floor the key must hold; the chain's own registration cap is lower.
	dailyCap = 195
	// lostPerSource is the number of sends that reach no block one client bucket may cause in one UTC day (an IPv4
	// address, or the /64 of an IPv6 one). Without it, one caller repeating them uses up the day's broadcasts.
	lostPerSource = 8
	// maxBroadcastsPerDay bounds the transactions of one day, refused and released ones included: a send that keeps
	// failing at a fee cannot drain the key, even while the cap's places are given back.
	maxBroadcastsPerDay = 2 * dailyCap
	// sendGas is the gas limit of the one transfer: 89 932 gas used, measured on a disposable chain for a transfer of
	// 1 udndr to an address without an account (dendra/ops/hote/mainnet-host/accounts/accounts_disposable_test.sh, which
	// prints it and turns red at the limit).
	sendGas int64 = 100000
	// maxFeeUdndr bounds the fee of one send, whatever the gas price the operator writes.
	maxFeeUdndr int64 = 5000
	// timeoutBlocks is how far past the current height a send stays valid. The service waits for that height before
	// it sends again, so one transaction is settled (in a block, or dead) before the next is signed.
	timeoutBlocks uint64 = 12
)

type config struct {
	listen       string
	keyName      string
	keyringDir   string
	node         string
	chainID      string
	gasPrice     *big.Rat
	feeUdndr     int64
	minBalance   int64
	dataDir      string
	trustedProxy net.IP
	maxBody      int64
	dendrad      string
}

// The values of the contract with the front that have a default: the listening address, and the largest body
// (server.go::maxBodyBytes, 1 KiB, which DENDRA_ACCOUNTS_MAX_BODY_BYTES may only lower). The proxy X-Forwarded-For is
// read from has none (loadConfig).
const defaultListen = "127.0.0.1:8661"

// defaultMinBalanceUdndr is the floor the owner decided (R276): 0.1 DNDR. Below it the service does not start.
const defaultMinBalanceUdndr int64 = 100000

// secretNames are variables that would carry the key itself. The key lives in its keyring folder, mounted read-only;
// a key in the environment shows in `docker inspect` and in every child process, so the service refuses to start
// beside one rather than ignore it.
var secretNames = []string{"DENDRA_ACCOUNTS_MNEMONIC", "DENDRA_ACCOUNTS_PRIVKEY", "DENDRA_ACCOUNTS_PRIVATE_KEY",
	"DENDRA_ACCOUNTS_KEY_HEX", "DENDRA_ACCOUNTS_SEED"}

// loadConfig reads the settings. Nothing that touches the chain or the per-client cap has a default: a missing value
// stops. The one money setting, the floor, defaults to the owner's decision (R276).
func loadConfig(env func(string) string) (config, error) {
	var c config
	for _, name := range secretNames {
		if env(name) != "" {
			return c, fmt.Errorf("%s is set: the service key lives in its keyring folder (DENDRA_ACCOUNTS_KEYRING_DIR), never in the environment", name)
		}
	}
	need := func(name string) (string, error) {
		v := strings.TrimSpace(env(name))
		if v == "" {
			return "", fmt.Errorf("%s is required", name)
		}
		return v, nil
	}
	var err error
	if c.listen = strings.TrimSpace(env("DENDRA_ACCOUNTS_LISTEN")); c.listen == "" {
		c.listen = defaultListen
	}
	if c.keyName, err = need("DENDRA_ACCOUNTS_KEY"); err != nil {
		return c, err
	}
	if c.keyringDir, err = need("DENDRA_ACCOUNTS_KEYRING_DIR"); err != nil {
		return c, err
	}
	if c.node, err = need("DENDRA_NODE"); err != nil {
		return c, err
	}
	if c.chainID, err = need("DENDRA_CHAIN_ID"); err != nil {
		return c, err
	}
	if c.dataDir, err = need("DENDRA_ACCOUNTS_DATA_DIR"); err != nil {
		return c, err
	}
	price, err := need("DENDRA_ACCOUNTS_GAS_PRICE")
	if err != nil {
		return c, err
	}
	if c.gasPrice, err = parseGasPrice(price); err != nil {
		return c, err
	}
	if c.feeUdndr, err = feeFor(sendGas, c.gasPrice); err != nil {
		return c, err
	}
	mb := strings.TrimSpace(env("DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR"))
	if mb == "" {
		mb = strconv.FormatInt(defaultMinBalanceUdndr, 10)
	}
	if c.minBalance, err = strconv.ParseInt(mb, 10, 64); err != nil || c.minBalance <= 0 {
		return c, fmt.Errorf("DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR=%q is not a whole number above zero", mb)
	}
	if floor := dayCost(c.feeUdndr); c.minBalance < floor {
		return c, fmt.Errorf("DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR=%d is below one full day of openings (%s for transfers and gas)",
			c.minBalance, dndr(floor))
	}
	// X-Forwarded-For is read from one address only, and that address has no default: it decides which client a
	// request counts for, a criterion of the per-client cap, so a missing value stops. Behind Docker's port publishing
	// the front's connections come from the gateway address of the container's network, never from 127.0.0.1
	// (compose.yml).
	p, err := need("DENDRA_ACCOUNTS_TRUSTED_PROXY")
	if err != nil {
		return c, fmt.Errorf("%v: the one address X-Forwarded-For is read from (the front's)", err)
	}
	if c.trustedProxy = net.ParseIP(p); c.trustedProxy == nil {
		return c, fmt.Errorf("DENDRA_ACCOUNTS_TRUSTED_PROXY=%q is not one IP address", p)
	}
	c.maxBody = maxBodyBytes
	if v := strings.TrimSpace(env("DENDRA_ACCOUNTS_MAX_BODY_BYTES")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > maxBodyBytes {
			return c, fmt.Errorf("DENDRA_ACCOUNTS_MAX_BODY_BYTES=%q is outside 0 < bytes <= %d", v, maxBodyBytes)
		}
		c.maxBody = n
	}
	if c.dendrad = strings.TrimSpace(env("DENDRA_ACCOUNTS_DENDRAD")); c.dendrad == "" {
		c.dendrad = "dendrad"
	}
	if !validAmount(openAmountUdndr) {
		return c, fmt.Errorf("the opening amount %d is outside 0 < amount <= %d", openAmountUdndr, maxOpenAmountUdndr)
	}
	return c, nil
}

// parseGasPrice reads the price of one unit of gas in udndr, written as the node writes it (0.0025udndr). Zero, a
// negative number or another denomination is refused: the mainnet's nodes refuse a transaction without a fee.
func parseGasPrice(s string) (*big.Rat, error) {
	num, ok := strings.CutSuffix(s, "udndr")
	if !ok {
		return nil, fmt.Errorf("DENDRA_ACCOUNTS_GAS_PRICE=%q is not a price in udndr (0.0025udndr)", s)
	}
	r, ok := new(big.Rat).SetString(num)
	if !ok || r.Sign() <= 0 || strings.ContainsAny(num, "/eE") {
		return nil, fmt.Errorf("DENDRA_ACCOUNTS_GAS_PRICE=%q is not a decimal price above zero", s)
	}
	return r, nil
}

// feeFor is the fee of gas units at a price, rounded up (the node refuses a fee below gas x price), bounded by
// maxFeeUdndr.
func feeFor(gas int64, price *big.Rat) (int64, error) {
	f := new(big.Rat).Mul(new(big.Rat).SetInt64(gas), price)
	q := new(big.Int).Quo(f.Num(), f.Denom())
	if new(big.Rat).SetInt(q).Cmp(f) < 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() || q.Int64() <= 0 || q.Int64() > maxFeeUdndr {
		return 0, fmt.Errorf("a send of %d gas at %s udndr costs %s udndr, outside 0 < fee <= %d", gas, price.FloatString(6), q.String(), maxFeeUdndr)
	}
	return q.Int64(), nil
}

// dayCost is what a full day of openings costs the key: the floor below which the service does not start.
func dayCost(fee int64) int64 {
	return dailyCap*openAmountUdndr + maxBroadcastsPerDay*fee
}

// validAmount is the rule 0 < amount <= cap for the one amount the service sends, checked at every start.
func validAmount(udndr int64) bool { return 0 < udndr && udndr <= maxOpenAmountUdndr }

// dndr writes an amount in DNDR first, the udndr in brackets (the owner's rule): 100000 is "0.1 DNDR (100000 udndr)".
func dndr(udndr int64) string {
	sign := ""
	if udndr < 0 {
		sign, udndr = "-", -udndr
	}
	whole, frac := udndr/1000000, udndr%1000000
	s := strconv.FormatInt(whole, 10)
	if frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	return fmt.Sprintf("%s%s DNDR (%d udndr)", sign, s, udndr)
}
