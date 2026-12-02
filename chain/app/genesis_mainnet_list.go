package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// The conversion list of the Final Testnet Season (one point is one DNDR, credited at genesis), read for the
// mainnet genesis. The season service writes it (services/final_season_payout.py::season_list) and
// publishes it with its SHA-256; the genesis credits each address exactly its paid_udndr, with no claim and no
// later transfer. The reader refuses rather than repairs: a list it cannot take as published is a decision for a
// person, never something to round, merge or skip.

// conversionListSchema is the schema the season service writes (final_season_payout.py::season_list).
const conversionListSchema = 2

// conversionListKeys is every top-level key of a schema 2 list. A key outside it is refused: the reader does not
// know what an unknown key would mean for the amounts, and a list that grew one is a new schema.
var conversionListKeys = []string{
	"amendments", "last_day", "paid_udndr", "payer", "payments", "rankings_sha256", "rankings_total_paid_udndr",
	"schema", "season_end_height", "set_aside_udndr", "total_amended_udndr", "total_paid_udndr",
	"total_set_aside_udndr",
}

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// positiveInteger is the only spelling of an amount: digits, no sign, no leading zero, no fraction or exponent.
	positiveInteger = regexp.MustCompile(`^[1-9][0-9]*$`)
)

// ConversionEntry is one address of the list and the udndr it is credited.
type ConversionEntry struct {
	Address string
	Amount  sdkmath.Int
}

// ConversionList is a list read and checked by ReadConversionList, its entries in the order of their addresses.
type ConversionList struct {
	Entries []ConversionEntry
	Total   sdkmath.Int
	// Payer is the testnet account that sent the season's payments. It is never credited in the mainnet genesis.
	Payer string
}

// ReadConversionList checks the list against its published SHA-256 and announced total, then reads it.
//
// It refuses: a digest that is not 64 lower-case hex characters or that the bytes do not give; a document that
// is not a schema 2 list, has a key twice or a key outside the schema; an address that is not a canonical
// account address of this chain's prefix; an address twice; the season's payer; an amount that is not a positive integer or exceeds capU; a total in the file, a sum of the entries or an
// announced total that differ from each other; a sum above capU; an empty list.
func ReadConversionList(raw []byte, wantSHA256, announcedTotal string, capU sdkmath.Int) (*ConversionList, error) {
	if !sha256Hex.MatchString(wantSHA256) {
		return nil, fmt.Errorf("conversion list: the digest %q is not a SHA-256 written as 64 lower-case hex characters", wantSHA256)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != wantSHA256 {
		return nil, fmt.Errorf("conversion list: its bytes have SHA-256 %s, not the published %s", got, wantSHA256)
	}
	announced, err := parsePositiveAmount(announcedTotal)
	if err != nil {
		return nil, fmt.Errorf("conversion list: announced total: %w", err)
	}
	if !capU.IsPositive() {
		return nil, fmt.Errorf("conversion list: the cap %s is not a positive amount", capU)
	}

	top, err := decodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("conversion list: %w", err)
	}
	if err := exactKeys(top, conversionListKeys); err != nil {
		return nil, fmt.Errorf("conversion list: %w", err)
	}
	var schema json.Number
	if err := decodeNumber(top["schema"], &schema); err != nil || schema.String() != fmt.Sprint(conversionListSchema) {
		return nil, fmt.Errorf("conversion list: schema is %s, and this reader reads schema %d only", string(top["schema"]), conversionListSchema)
	}
	var payer string
	if err := json.Unmarshal(top["payer"], &payer); err != nil {
		return nil, fmt.Errorf("conversion list: payer is not a string: %w", err)
	}
	if err := canonicalAccountAddress(payer); err != nil {
		return nil, fmt.Errorf("conversion list: payer: %w", err)
	}
	var inFile json.Number
	if err := decodeNumber(top["total_paid_udndr"], &inFile); err != nil {
		return nil, fmt.Errorf("conversion list: total_paid_udndr: %w", err)
	}
	fileTotal, err := parsePositiveAmount(inFile.String())
	if err != nil {
		return nil, fmt.Errorf("conversion list: total_paid_udndr: %w", err)
	}

	paid, err := decodeObject(top["paid_udndr"])
	if err != nil {
		return nil, fmt.Errorf("conversion list: paid_udndr: %w", err)
	}
	if len(paid) == 0 {
		return nil, errors.New("conversion list: paid_udndr is empty, and a mainnet genesis credits the season's list")
	}
	// One account has one canonical spelling, so the duplicate keys decodeObject refuses are the duplicate
	// accounts.
	list := &ConversionList{Total: sdkmath.ZeroInt(), Payer: payer}
	for addr, v := range paid {
		if err := canonicalAccountAddress(addr); err != nil {
			return nil, fmt.Errorf("conversion list: %w", err)
		}
		if addr == payer {
			return nil, fmt.Errorf("conversion list: %s is the season's payer, and the genesis credits no season payout account", addr)
		}
		var n json.Number
		if err := decodeNumber(v, &n); err != nil {
			return nil, fmt.Errorf("conversion list: amount of %s: %w", addr, err)
		}
		amt, err := parsePositiveAmount(n.String())
		if err != nil {
			return nil, fmt.Errorf("conversion list: amount of %s: %w", addr, err)
		}
		if amt.GT(capU) {
			return nil, fmt.Errorf("conversion list: %s is credited %s udndr, above the cap of %s", addr, amt, capU)
		}
		list.Entries = append(list.Entries, ConversionEntry{Address: addr, Amount: amt})
		list.Total = list.Total.Add(amt)
	}
	sort.Slice(list.Entries, func(i, j int) bool { return list.Entries[i].Address < list.Entries[j].Address })
	if !list.Total.Equal(fileTotal) {
		return nil, fmt.Errorf("conversion list: the entries sum to %s udndr and total_paid_udndr says %s", list.Total, fileTotal)
	}
	if !list.Total.Equal(announced) {
		return nil, fmt.Errorf("conversion list: the entries sum to %s udndr and the announced total is %s", list.Total, announced)
	}
	if list.Total.GT(capU) {
		return nil, fmt.Errorf("conversion list: the entries sum to %s udndr, above the cap of %s", list.Total, capU)
	}
	return list, nil
}

// canonicalAccountAddress refuses anything but the one spelling of an account address of this chain: bech32 of
// the account prefix, 20 bytes, lower case, re-encoding to the same string. bech32 also reads an upper-case
// string, and two spellings of one account would pass a duplicate check made on strings.
func canonicalAccountAddress(addr string) error {
	hrp, bz, err := bech32.DecodeAndConvert(addr)
	if err != nil {
		return fmt.Errorf("%q is not a bech32 address: %w", addr, err)
	}
	if hrp != AccountAddressPrefix {
		return fmt.Errorf("%q has the prefix %q, not %q", addr, hrp, AccountAddressPrefix)
	}
	if len(bz) != 20 {
		return fmt.Errorf("%q holds %d bytes, and an account address holds 20", addr, len(bz))
	}
	again, err := bech32.ConvertAndEncode(hrp, bz)
	if err != nil || again != addr {
		return fmt.Errorf("%q is not written in its canonical form %q", addr, again)
	}
	return nil
}

// parsePositiveAmount reads an amount in udndr: 0 < amount, written in plain digits.
func parsePositiveAmount(s string) (sdkmath.Int, error) {
	if !positiveInteger.MatchString(s) {
		return sdkmath.Int{}, fmt.Errorf("%q is not a positive integer written in plain digits", s)
	}
	// Bounded by uint64, the width of every udndr counter of the chain, so no sum of amounts can overflow the
	// arbitrary-precision integers that add them.
	n, ok := sdkmath.NewIntFromString(s)
	if !ok || !n.IsUint64() {
		return sdkmath.Int{}, fmt.Errorf("%q is not an amount that fits 64 bits", s)
	}
	return n, nil
}

// decodeObject reads one JSON object into its members and refuses a key written twice, which encoding/json
// would otherwise resolve silently to the last value.
func decodeObject(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("not JSON: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("not JSON: %w", err)
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("not a JSON object")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("value of %q: %w", key, err)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("the key %q is written twice", key)
		}
		out[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("not JSON: %w", err)
	}
	// Nothing may follow the object, valid JSON or not: another reader of the same bytes would refuse them.
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the JSON object")
	}
	return out, nil
}

// exactKeys refuses an object that lacks one of want or carries a key outside it, naming every such key.
func exactKeys(obj map[string]json.RawMessage, want []string) error {
	wanted := map[string]bool{}
	var missing, extra []string
	for _, k := range want {
		wanted[k] = true
		if _, ok := obj[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range obj {
		if !wanted[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("missing key(s) %v, unknown key(s) %v", missing, extra)
	}
	return nil
}

// decodeNumber reads a JSON number and refuses any other JSON value, a numeric string included.
func decodeNumber(raw json.RawMessage, n *json.Number) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	v, ok := tok.(json.Number)
	if !ok {
		return fmt.Errorf("%s is not a JSON number", string(raw))
	}
	*n = v
	return nil
}
