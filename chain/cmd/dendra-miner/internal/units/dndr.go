// Package units writes amounts the way the kit shows them (R277): in DNDR, with the decimals the amount needs, never
// in udndr. The chain counts 1 DNDR as 1 000 000 udndr; the udndr is written only in a technical log line, in
// parentheses after the DNDR (Technical).
package units

import (
	"strconv"
	"strings"
)

// PerDNDR is the number of udndr in one DNDR (the chain's six decimals, R277).
const PerDNDR = 1_000_000

// DNDR writes an amount of udndr as DNDR: the whole part, then the decimals that are not zero, then " DNDR".
// 20000000 is "20 DNDR", 18000 is "0.018 DNDR", 1 is "0.000001 DNDR", 0 is "0 DNDR".
func DNDR(udndr uint64) string {
	whole := strconv.FormatUint(udndr/PerDNDR, 10)
	frac := udndr % PerDNDR
	if frac == 0 {
		return whole + " DNDR"
	}
	f := strconv.FormatUint(frac, 10)
	f = strings.Repeat("0", 6-len(f)) + f
	return whole + "." + strings.TrimRight(f, "0") + " DNDR"
}

// Technical is DNDR followed by the udndr in parentheses, for a technical log line only.
func Technical(udndr uint64) string {
	return DNDR(udndr) + " (" + strconv.FormatUint(udndr, 10) + " udndr)"
}
