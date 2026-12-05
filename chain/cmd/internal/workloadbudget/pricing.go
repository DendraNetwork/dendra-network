package workloadbudget

import (
	"math"
	"math/big"
	"unicode/utf8"
)

// QuestionFee prices each side per million tokens, rounds each up and applies the registry floor.
func QuestionFee(inTok, outMax, floor, priceIn, priceOut int64) (int64, bool) {
	if floor <= 0 || priceIn <= 0 || priceOut <= 0 || inTok <= 0 || outMax <= 0 {
		return 0, false
	}
	million := big.NewInt(1_000_000)
	ceilPart := func(tokens, price int64) *big.Int {
		n := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(price))
		n.Add(n, big.NewInt(999_999))
		return n.Quo(n, million)
	}
	fee := new(big.Int).Add(ceilPart(inTok, priceIn), ceilPart(outMax, priceOut))
	if min := big.NewInt(floor); fee.Cmp(min) < 0 {
		fee = min
	}
	if !fee.IsInt64() || fee.Int64() <= 0 || fee.Int64() == math.MaxInt64 {
		return 0, false
	}
	return fee.Int64(), true
}

// PromptTokens estimates the input count of the flattened chat prompt.
func PromptTokens(prompt string) int64 { return max(1, int64(utf8.RuneCountInString(prompt))/4) }
