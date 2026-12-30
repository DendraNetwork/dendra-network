package chaincli

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Check the address shape locally. The chain checks the checksum and module accounts.
var sendAddress = regexp.MustCompile(`^dendra1[02-9ac-hj-np-z]{38,90}$`)

// SendBalance validates the destination, amount and fee before signing the owner's sweep.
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
	args := []string{"tx", "bank", "send", "--gas-prices", price}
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
