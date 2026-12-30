// Package units displays chain amounts in DNDR without losing fractional units.
package units

import (
	"strconv"
	"strings"
)

// PerDNDR converts displayed DNDR to the chain's integer unit.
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
