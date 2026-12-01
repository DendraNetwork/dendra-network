package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// The balance check watches the udndr balance of two keys, each named by an address in the settings: the key of the
// accounts service (DENDRA_ALERT_ACCOUNTS_ADDRESS) and the client key of the project workload
// (DENDRA_ALERT_WORKLOAD_ADDRESS). A key is watched when its address and its threshold are both set; neither has a
// default, because a threshold is a safety criterion the owner states. The balance is read from the chain REST
// (DENDRA_ALERT_REST_URL), as an integer of any size.
//
// One alert per key: it fires while the balance is under the threshold (equal is not under) and while the balance
// cannot be read, never as a zero. The two states are two fingerprints of the same alert key, so a key that goes
// from low to unreadable is reported as changed and not as resolved.

const (
	setRESTURL      = "DENDRA_ALERT_REST_URL"
	setAccountsAddr = "DENDRA_ALERT_ACCOUNTS_ADDRESS"
	setAccountsMin  = "DENDRA_ALERT_ACCOUNTS_MIN_UDNDR"
	setWorkloadAddr = "DENDRA_ALERT_WORKLOAD_ADDRESS"
	setWorkloadMin  = "DENDRA_ALERT_WORKLOAD_MIN_UDNDR"
)

// balWatch is one key under watch.
type balWatch struct {
	label string   // "accounts" or "workload", as the alert names the key
	addr  string   // dendra1 address
	min   *big.Int // udndr; the balance must not be under it
}

var udndrAmountRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,40})$`)
var thresholdRE = regexp.MustCompile(`^[1-9][0-9]{0,40}$`)

// loadBalanceConfig reads the REST address and the two pairs. Each pair is optional but whole: an address with no
// threshold, a threshold with no address, a threshold that is not a whole number above zero and an address that
// is not a dendra1 bech32 address with a good checksum refuse the start, naming the setting.
func loadBalanceConfig(get func(string) string, c *config) error {
	c.restURL = strings.TrimRight(get(setRESTURL), "/")
	if !strings.HasPrefix(c.restURL, "http://") && !strings.HasPrefix(c.restURL, "https://") {
		return fmt.Errorf("%s must be an http or https URL (read %q)", setRESTURL, c.restURL)
	}
	for _, p := range []struct{ label, addrSet, minSet string }{
		{"accounts", setAccountsAddr, setAccountsMin}, {"workload", setWorkloadAddr, setWorkloadMin},
	} {
		addr, rawMin := get(p.addrSet), get(p.minSet)
		switch {
		case addr == "" && rawMin == "":
			continue
		case addr == "":
			return fmt.Errorf("%s is set but %s is not: set both or neither", p.minSet, p.addrSet)
		case rawMin == "":
			return fmt.Errorf("%s is set but %s is not: set both or neither", p.addrSet, p.minSet)
		}
		if !validBech32(addr, "dendra") {
			return fmt.Errorf("%s must be a dendra1 bech32 address with a valid checksum (read %q)", p.addrSet, clean(addr, 60))
		}
		if !thresholdRE.MatchString(rawMin) {
			return fmt.Errorf("%s must be a whole number of udndr above zero, written plainly (read %q)", p.minSet, clean(rawMin, 60))
		}
		m, _ := new(big.Int).SetString(rawMin, 10)
		c.balances = append(c.balances, balWatch{label: p.label, addr: addr, min: m})
	}
	return nil
}

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>uint(i))&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

// validBech32 tells whether s is a lowercase bech32 account address of a 20-byte key under the prefix hrp: the
// prefix, the separator 1, 32 characters of data, 6 of checksum, and a checksum that verifies.
func validBech32(s, hrp string) bool {
	rest, ok := strings.CutPrefix(s, hrp+"1")
	if !ok || len(rest) != 38 {
		return false
	}
	values := make([]byte, 0, len(hrp)*2+1+len(rest))
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]>>5)
	}
	values = append(values, 0)
	for i := 0; i < len(hrp); i++ {
		values = append(values, hrp[i]&31)
	}
	for i := 0; i < len(rest); i++ {
		d, ok := bech32Value(rest[i])
		if !ok {
			return false
		}
		values = append(values, d)
	}
	return bech32Polymod(values) == 1
}

// bech32Value is the 5-bit value of one character of the bech32 alphabet.
func bech32Value(c byte) (byte, bool) {
	for v := byte(0); v < 32; v++ { // the 32 characters of bech32Charset
		if bech32Charset[v] == c {
			return v, true
		}
	}
	return 0, false
}

// bigThousands writes a whole number with commas: 6000000 is "6,000,000".
func bigThousands(n *big.Int) string {
	s := n.String()
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// readUdndr reads the udndr balance of an address from the bank module of the REST. An answer with no balance, a
// balance of another denom or an amount that is not a whole number is unreadable: a missing field is not a zero.
func (a *app) readUdndr(ctx context.Context, addr string) (*big.Int, error) {
	var doc struct {
		Balance *struct {
			Denom  *string         `json:"denom"`
			Amount json.RawMessage `json:"amount"`
		} `json:"balance"`
	}
	if err := a.getJSON(ctx, a.cfg.restURL+"/cosmos/bank/v1beta1/balances/"+addr+"/by_denom?denom=udndr", &doc); err != nil {
		return nil, err
	}
	if doc.Balance == nil || doc.Balance.Denom == nil || len(doc.Balance.Amount) == 0 {
		return nil, fmt.Errorf("the bank answer lacks balance.denom or balance.amount")
	}
	if *doc.Balance.Denom != "udndr" {
		return nil, fmt.Errorf("the bank answered the denom %q, not udndr", clean(*doc.Balance.Denom, 30))
	}
	raw := strings.Trim(strings.TrimSpace(string(doc.Balance.Amount)), `"`)
	if !udndrAmountRE.MatchString(raw) {
		return nil, fmt.Errorf("balance.amount is not a whole number (read %q)", clean(raw, 50))
	}
	n, _ := new(big.Int).SetString(raw, 10)
	return n, nil
}

// checkBalances fires, for each key under watch, while its balance is under its threshold or cannot be read.
func (a *app) checkBalances(ctx context.Context) checkResult {
	if len(a.cfg.balances) == 0 {
		return checkResult{Note: "dormant: no key is watched (" + setAccountsAddr + " and " + setWorkloadAddr + " are unset)"}
	}
	var res checkResult
	var notes []string
	for _, w := range a.cfg.balances {
		key := "balance-" + w.label
		read := fmt.Sprintf("curl -s '%s/cosmos/bank/v1beta1/balances/%s/by_denom?denom=udndr'", a.cfg.restURL, w.addr)
		bal, err := a.readUdndr(ctx, w.addr)
		if err != nil {
			notes = append(notes, w.label+" ?")
			res.Findings = append(res.Findings, finding{Key: key, Fingerprint: "unreadable", Read: read,
				Text: fmt.Sprintf("The balance of the %s key %s is ?: it cannot be read (%s). The threshold is %s udndr.",
					w.label, w.addr, clean(err.Error(), 200), bigThousands(w.min))})
			continue
		}
		notes = append(notes, fmt.Sprintf("%s %s udndr (floor %s)", w.label, bigThousands(bal), bigThousands(w.min)))
		if bal.Cmp(w.min) < 0 {
			res.Findings = append(res.Findings, finding{Key: key, Fingerprint: "low", Read: read,
				Text: fmt.Sprintf("The %s key %s holds %s udndr, under its threshold of %s udndr.",
					w.label, w.addr, bigThousands(bal), bigThousands(w.min))})
		}
	}
	res.Note = strings.Join(notes, ", ")
	return res
}
