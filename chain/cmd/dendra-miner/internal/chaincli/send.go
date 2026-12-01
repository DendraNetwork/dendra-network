package chaincli

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// sendAddress is the form of a recipient of SendBalance: a lowercase dendra1 address of the 20 bytes of a key or
// the 32 of a derived account. The checksum and the module accounts are the caller's
// (config.go::PayoutAddressWhy), read before the plan is shown.
var sendAddress = regexp.MustCompile(`^dendra1[02-9ac-hj-np-z]{38,90}$`)

// SendBalance is the one transfer of funds the kit signs: `dendra-miner sweep`, run by the owner, moves what this
// machine's key holds beyond the stake to the wallet of the settings file (R278). It is not a message of Messages
// and Tx never sends it: no task of the daemon moves funds (sweep_cli_test.go::TestSendBalanceIsTheSweepsOnly).
// It signs `tx bank send` from this identity's key to one address, of amount udndr, paying its fee at GasPrice from
// the first attempt; a recipient that is not an address, an amount of zero, or a chain without the price it
// requires is refused before the CLI runs.
func (c *Chain) SendBalance(from, to string, amount uint64) (string, error) {
	if !sendAddress.MatchString(to) || to == from {
		return "", fmt.Errorf("%w: the recipient %q is not another dendra1 address", ErrMessageRefused, to)
	}
	if amount == 0 {
		return "", fmt.Errorf("%w: an amount of zero", ErrMessageRefused)
	}
	if c.ChainID == "" || strings.Contains(c.ChainID, "/relay-write/") || c.ID == "" {
		return "", fmt.Errorf("%w: chain id %q, key %q", ErrMessageRefused, c.ChainID, c.ID)
	}
	price, err := GasPrice(c.ChainID, os.Getenv(GasPriceEnv))
	if err != nil {
		return "", fmt.Errorf("%w: a transfer pays a fee: %w", ErrMessageRefused, err)
	}
	args := []string{"tx", "bank", "send"}
	if price != "" {
		args = append(args, "--gas-prices", price)
	}
	args = append(args, c.KeyFlags()...)
	args = append(args, "--chain-id", c.ChainID, "--gas", "auto", "--gas-adjustment", "1.6", "--yes", "--output", "json")
	if c.Home != "" {
		args = append(args, "--home", c.Home)
	}
	args = append(args, c.NodeFlags()...)
	args = append(args, "--", c.ID, to, strconv.FormatUint(amount, 10)+"udndr")
	lock := lockFor(c.ID)
	lock.Lock()
	defer lock.Unlock()
	o, e, err := Command(c.Input(), args...)
	if err != nil {
		return o + e, err
	}
	return o, nil
}
