package main

import (
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strings"
)

var decimalHeader = regexp.MustCompile(`^[+-]?[0-9]+(_[0-9]+)*$`)

// Distinguish invalid integer syntax from a height outside the unsigned 64-bit range.
func parseHeaderHeight(raw string) (uint64, string, error) {
	raw = strings.TrimSpace(raw)
	if !decimalHeader.MatchString(raw) {
		return 0, "", fmt.Errorf("invalid integer")
	}
	n, ok := new(big.Int).SetString(strings.ReplaceAll(raw, "_", ""), 10)
	if !ok {
		return 0, "", fmt.Errorf("invalid integer")
	}
	if n.Sign() < 0 || !n.IsUint64() {
		return 0, n.String(), nil
	}
	return n.Uint64(), "", nil
}

// parse_qs leaves broken percent escapes literal, then validates the decoded suffix.
func queryUnescape(raw string) string {
	var escaped strings.Builder
	isHex := func(c byte) bool {
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' && (i+2 >= len(raw) || !isHex(raw[i+1]) || !isHex(raw[i+2])) {
			escaped.WriteString("%25")
		} else {
			escaped.WriteByte(raw[i])
		}
	}
	decoded, _ := url.QueryUnescape(escaped.String())
	return strings.ToValidUTF8(decoded, "\ufffd")
}
