package selftest

import (
	"math/big"
	"time"
)

func Placement(endpoint, model string, wait time.Duration) (*big.Int, *big.Int, string) {
	return Guard{}.placement(endpoint, model, wait)
}
