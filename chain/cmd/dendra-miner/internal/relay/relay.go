// Package relay is the miner's client of the relay: its queue listing, request reads, and signed deposits.
//
// Since step 0 of G73 a deposit is never sent unsigned. Before, a signing failure sent the deposit without
// signature headers ("relay deposit sent unsigned", relay.go::put), and so does the Python reference
// (relay_client.py::_signature): at the mainnet the relay requires the signature, so an unsigned deposit
// is only a refusal postponed. A signing failure is now a failed deposit, retried like any other.
package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// Domain is the chain id of a relay write: a document signed under it cannot be broadcast to any chain.
const Domain = "dendra/relay-write/v1"

// Client reads and writes the relay for one miner identity.
type Client struct {
	URL, ID string

	listingMu sync.Mutex
	listing   struct {
		url, id, etag string
		doc           wire.Object
	}
	fallbackURL   string
	recheckSuffix time.Time
}

// TokenFile is the optional credential in the miner's read-only secrets mount.
const TokenFile = "/run/dendra-secrets/relay-token"

// The optional mounted token belongs to the relay in the signed declaration.
var credential struct{ endpoint, token string }

// ConfigureToken loads the credential for the signed endpoint before workers start.
func ConfigureToken(path, endpoint string) error {
	credential.endpoint, credential.token = "", ""
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("relay token must be a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0o077 != 0 {
		return errors.New("relay token file changed while opening")
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return errors.New("relay token file unreadable or larger than 4096 bytes")
	}
	token := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if token == "" || strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return errors.New("relay token must contain one non-empty line of printable ASCII without spaces")
	}
	credential.endpoint, credential.token = strings.TrimRight(endpoint, "/"), token
	return nil
}

// Headers adds the token only for the endpoint that supplied the signed relay address.
func Headers(endpoint string) map[string]string {
	h := map[string]string{}
	if credential.token != "" && strings.TrimRight(endpoint, "/") == credential.endpoint {
		h["X-Dendra-Token"] = credential.token
	}
	return h
}

// relayDepositBound is the relay's own bound on a deposit (chain/cmd/dendra-relay/config.go::maxBody,
// 1 MiB): no item it stores is longer.
const relayDepositBound = 1 << 20

// MaxItem bounds the read of one relay item: twice relayDepositBound, so that an item the relay stored is
// always read whole, and an answer past it is refused (wire.ErrBodyBound) instead of read into memory.
// A listing keeps wire.MaxHTTPBody: its size grows with the queue, which the relay does not bound.
const MaxItem = 2 * relayDepositBound

func transportError(prefix, target string, status int, err error) error {
	if status != 0 && !errors.Is(err, wire.ErrRedirect) {
		return fmt.Errorf("%s: %s: reading response body (HTTP %d): %w", prefix, target, status, err)
	}
	var requestError *url.Error
	if errors.As(err, &requestError) {
		err = requestError.Err
	}
	return fmt.Errorf("%s: %s: %w", prefix, target, err)
}

// validator is what a listing request sends and reads beside the list itself.
type validator struct {
	tag  string // the ETag known before the request, then the one of the answer
	wait int    // seconds the relay may hold the request, 0 for none
	held bool   // the relay says it kept to that wait
}

// Relay transport errors report the URL and outcome without printing response data.
func (c *Client) readRelayObject(ctx context.Context, path string, limit int64, v *validator) (wire.Object, int, error) {
	target := c.URL + path
	headers := Headers(c.URL)
	known := v != nil && v.tag != ""
	if known {
		headers["If-None-Match"] = v.tag
		if v.wait > 0 {
			headers[live.WaitHeader] = live.Wait(v.wait)
		}
	}
	b, status, responseHeaders, err := call(ctx, "GET", target, nil, headers, 15*time.Second, limit, "")
	if err != nil {
		return nil, status, transportError("relay transport failed", target, status, err)
	}
	if known {
		v.held = v.wait > 0 && live.WaitSeconds(responseHeaders.Values(live.AppliedHeader)) > 0
		if status == http.StatusNotModified {
			return nil, status, nil
		}
	}
	if status < 200 || status >= 300 {
		return nil, status, fmt.Errorf("%w: %s", fmt.Errorf("relay returned HTTP %d", status), target)
	}
	d, err := wire.Parse(b)
	if err != nil || len(d) == 0 {
		return nil, status, errors.New("invalid relay JSON object")
	}
	if v != nil {
		v.tag = responseHeaders.Get("ETag")
	}
	return d, status, nil
}

// ReadListing reads the miner's queue as it is now.
func (c *Client) ReadListing() (wire.Object, error) {
	d, _, err := c.HoldListing(context.Background(), 0)
	return d, err
}

// HoldListing reads the miner's queue and lets the relay keep the request up to seconds while the queue is the one of
// the last reading, so that a new question is told at once. held says that the relay kept to it: the caller may ask again
// without a pause of its own. A relay that does not know the preference answers at once and says nothing.
func (c *Client) HoldListing(ctx context.Context, seconds int) (d wire.Object, held bool, err error) {
	c.listingMu.Lock()
	defer c.listingMu.Unlock()
	// A slow suffix probe and its fallback share the time before pending deposits run.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	path := ListingPath(c.ID)
	target := c.URL + path
	if c.fallbackURL != target || !time.Now().Before(c.recheckSuffix) {
		v := validator{wait: seconds}
		d, status, err := c.readListing(ctx, path, &v)
		if !ListingSuffixRefused(status) {
			if err == nil {
				c.fallbackURL = ""
			}
			return d, v.held && err == nil, err
		}
		const retrySuffixAfter = 10 * time.Minute
		if c.fallbackURL != target {
			fmt.Fprintf(os.Stderr, "relay refused the miner suffix (HTTP %d): %s. Using /list and retrying the suffix in %s.\n",
				status, target, retrySuffixAfter)
		}
		c.fallbackURL = target
		c.recheckSuffix = time.Now().Add(retrySuffixAfter)
	}
	d, _, err = c.readListing(ctx, "/list", &validator{})
	return d, false, err
}

func (c *Client) readListing(ctx context.Context, path string, v *validator) (wire.Object, int, error) {
	target := c.URL + path
	if c.listing.url == target && c.listing.id == c.ID {
		v.tag = c.listing.etag
	}
	d, status, err := c.readRelayObject(ctx, path, wire.MaxHTTPBody, v)
	if err != nil {
		return nil, status, err
	}
	if status == http.StatusNotModified {
		return copyListing(c.listing.doc), status, nil
	}
	d, err = listingForMiner(d, "__"+c.ID)
	if err != nil {
		return nil, status, err
	}
	c.listing.url, c.listing.id, c.listing.etag, c.listing.doc = target, c.ID, v.tag, nil
	if v.tag != "" {
		c.listing.doc = copyListing(d)
	}
	return d, status, nil
}

func listingForMiner(d wire.Object, suffix string) (wire.Object, error) {
	if _, ok := d["req"].([]any); !ok {
		return nil, errors.New("missing request queue")
	}
	if _, ok := d["res"].([]any); !ok {
		return nil, errors.New("missing response queue")
	}
	d = OnlyListing(d, suffix)
	if d == nil {
		return nil, errors.New("invalid relay queue")
	}
	return d, nil
}

func copyListing(d wire.Object) wire.Object {
	out := make(wire.Object, len(d))
	for kind, list := range d {
		out[kind] = slices.Clone(list.([]any))
	}
	return out
}

// ListingPath requests only the queue for id.
func ListingPath(id string) string { return "/list?suffix=" + url.QueryEscape("__"+id) }

// ListingSuffixRefused identifies relays that may only support the unfiltered route.
func ListingSuffixRefused(status int) bool { return status == 400 || status == 404 || status == 405 }

func (c *Client) Listing() wire.Object {
	d, _ := c.ReadListing()
	return d
}

// OnlyListing keeps the keys that end with suffix; a listing of the wrong shape is no listing.
func OnlyListing(d wire.Object, suffix string) wire.Object {
	if len(d) == 0 {
		return nil
	}
	out := wire.Object{}
	for kind, value := range d {
		list, ok := value.([]any)
		if !ok {
			return nil
		}
		filtered := []any{}
		for _, v := range list {
			if k, ok := v.(string); ok && strings.HasSuffix(k, suffix) {
				filtered = append(filtered, k)
			}
		}
		out[kind] = filtered
	}
	return out
}

// ReadItem distinguishes a missing artifact from a failed read. The relay uses a separate
// 404 envelope for unknown routes, which can also come from a misconfigured proxy.
func ReadItem(endpoint, kind, key string) (wire.Object, int) {
	target := strings.TrimRight(endpoint, "/") + "/" + kind + "/" + url.PathEscape(key)
	b, status, err := Call("GET", target, nil, Headers(endpoint), 10*time.Second, MaxItem)
	if err != nil {
		fmt.Fprintln(os.Stderr, transportError("relay transport failed", target, status, err))
		return nil, 0
	}
	doc, err := wire.Parse(b)
	switch status {
	case 404:
		if err == nil && doc["error"] == "not found" {
			return nil, 404
		}
	case 200:
		if err == nil && doc != nil && doc["error"] == nil {
			return doc, 200
		}
	case 401, 403:
		fmt.Fprintf(os.Stderr, "relay returned HTTP %d: %s\n", status, target)
		return nil, status
	}
	fmt.Fprintf(os.Stderr, "relay item unreadable (HTTP %d): %s\n", status, target)
	return nil, 0
}

// Get reads one request, or nil.
func (c *Client) Get(key string) wire.Object {
	d, _ := c.ReadRequest(key)
	return d
}

func (c *Client) ReadRequest(key string) (wire.Object, error) {
	d, _, err := c.readRelayObject(context.Background(), "/req/"+url.PathEscape(key), MaxItem, nil)
	return d, err
}

// Put deposits one sealed response. It reports success only for a 2xx answer to a signed deposit.
func (c *Client) Put(key string, body wire.Object, kit *uint64, s *Signer) bool {
	return c.PutResponse(key, body, kit, s) == nil
}

// PutResponse keeps response bodies and signing material out of delivery diagnostics.
func (c *Client) PutResponse(key string, body wire.Object, kit *uint64, s *Signer) error {
	return c.PutResponseContext(context.Background(), key, body, kit, s)
}

// PutResponseContext keeps the deposit inside the caller's delivery window.
func (c *Client) PutResponseContext(ctx context.Context, key string, body wire.Object, kit *uint64, s *Signer) error {
	declared := wire.Object{}
	for k, v := range body {
		declared[k] = v
	}
	if _, ok := declared["kit_version"]; !ok && kit != nil {
		declared["kit_version"] = *kit
	}
	b, err := json.Marshal(declared)
	if err != nil {
		return errors.New("sealed response could not be encoded")
	}
	h := Headers(c.URL)
	signed, err := s.Sign("res", key, b)
	if err != nil {
		return errors.New("sealed response signing failed")
	}
	for k, v := range signed {
		h[k] = v
	}
	target := c.URL + "/res/" + url.PathEscape(key)
	_, status, _, err := call(ctx, "POST", target, b, h, 30*time.Second, MaxItem, "")
	if err != nil {
		return transportError("sealed response transport failed", target, status, err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("sealed response deposit returned HTTP %d: %s", status, target)
	}
	return nil
}

// CanonicalDigest is the hexadecimal digest of one relay write at height 0, the memo of the signed document.
func CanonicalDigest(kind, key, id string, body []byte) (string, error) {
	return CanonicalDigestAt(kind, key, id, body, 0)
}

// CanonicalDigestAt is the digest of one relay write claiming the chain height height
// (modea/relay_canon.py::digest: the height closes the message as eight bytes, big-endian).
func CanonicalDigestAt(kind, key, id string, body []byte, height uint64) (string, error) {
	var message bytes.Buffer
	for _, s := range []string{Domain, kind, key, id} {
		if len(s) > 65535 {
			return "", errors.New("relay field exceeds cap")
		}
		if err := binary.Write(&message, binary.BigEndian, uint32(len(s))); err != nil {
			return "", err
		}
		message.WriteString(s)
	}
	h := sha256.Sum256(body)
	message.Write(h[:])
	if err := binary.Write(&message, binary.BigEndian, height); err != nil {
		return "", err
	}
	return wire.Digest(message.Bytes()), nil
}

// Signer signs relay writes for one identity. It takes only a 32-byte digest, under Domain only: it is the
// relay signer of the security review (G73 section 7), separate from the chain signer and without a generic sign.
type Signer struct {
	Chain   *chaincli.Chain
	Address string
	Dir     string
	account []uint64
}

// Sign returns the signature headers of one write at height 0, after verifying the signature locally.
func (s *Signer) Sign(kind, key string, body []byte) (map[string]string, error) {
	return s.SignAt(kind, key, body, 0)
}

// SignAt signs one write claiming the chain height height, which the relay reads as its anti-replay bound
// (hw_sender.py signs its report at the node's height).
func (s *Signer) SignAt(kind, key string, body []byte, height uint64) (map[string]string, error) {
	if s == nil || s.Chain == nil {
		return nil, errors.New("no relay signer")
	}
	c := s.Chain
	if s.account == nil {
		d, err := c.Read("query", "auth", "account", s.Address, "--output", "json")
		if err != nil {
			return nil, err
		}
		a := wire.Obj(d["account"])
		if a == nil {
			a = d
		}
		for _, field := range []string{"value", "base_account"} {
			if r := wire.Obj(a[field]); r != nil {
				a = r
			}
		}
		an, ok := wire.UintValue(a["account_number"])
		if !ok {
			return nil, errors.New("account number unreadable")
		}
		seq, ok := wire.ZeroUint(a, "sequence")
		if !ok {
			return nil, errors.New("account sequence unreadable")
		}
		s.account = []uint64{an, seq}
	}
	memo, err := CanonicalDigestAt(kind, key, c.ID, body, height)
	if err != nil {
		return nil, err
	}
	doc := wire.Object{
		"body":      wire.Object{"messages": []any{wire.Object{"@type": "/cosmos.bank.v1beta1.MsgSend", "from_address": s.Address, "to_address": s.Address, "amount": []any{wire.Object{"denom": "udndr", "amount": "1"}}}}, "memo": memo, "timeout_height": "0", "extension_options": []any{}, "non_critical_extension_options": []any{}},
		"auth_info": wire.Object{"signer_infos": []any{}, "fee": wire.Object{"amount": []any{}, "gas_limit": "200000", "payer": "", "granter": ""}}, "signatures": []any{},
	}
	b, _ := json.Marshal(doc)
	f, err := os.CreateTemp(s.Dir, "relay-sign-*.json")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err = f.Write(b); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	args := []string{"tx", "sign", path, "--from", c.ID, "--chain-id", "dendra/relay-write/v1", "--sign-mode", "amino-json", "--offline", "--account-number", strconv.FormatUint(s.account[0], 10), "--sequence", strconv.FormatUint(s.account[1], 10)}
	args = append(args, c.KeyFlags()...)
	args = append(args, "--output", "json")
	out, _, err := chaincli.Command(c.Input(), args...)
	if err != nil {
		return nil, err
	}
	signed, err := wire.Parse([]byte(out))
	if err != nil {
		return nil, err
	}
	a := wire.Obj(signed["auth_info"])
	infos, _ := a["signer_infos"].([]any)
	signatures, _ := signed["signatures"].([]any)
	if len(infos) != 1 || len(signatures) != 1 {
		return nil, errors.New("invalid signed relay document")
	}
	info := wire.Obj(infos[0])
	pk := wire.Text(wire.Obj(info["public_key"])["key"])
	sig := wire.Text(signatures[0])
	pub, pe := base64.StdEncoding.DecodeString(pk)
	signature, se := base64.StdEncoding.DecodeString(sig)
	if pe != nil || se != nil || len(pub) != 33 || len(signature) != 64 {
		return nil, errors.New("invalid relay signature elements")
	}
	if mode := wire.Text(wire.Obj(wire.Obj(info["mode_info"])["single"])["mode"]); mode != "SIGN_MODE_LEGACY_AMINO_JSON" {
		return nil, fmt.Errorf("relay signature mode %q is not amino-json", mode)
	}
	if err := Verify(pub, signature, memo, s.Address, s.account[0], s.account[1]); err != nil {
		return nil, err
	}
	return map[string]string{"X-Dendra-Miner": c.ID, "X-Dendra-Height": strconv.FormatUint(height, 10), "X-Dendra-Pubkey": pk, "X-Dendra-Sig": sig, "X-Dendra-Acct": strconv.FormatUint(s.account[0], 10), "X-Dendra-Seq": strconv.FormatUint(s.account[1], 10)}, nil
}

// SignBytes are the bytes `dendrad tx sign --sign-mode amino-json` signs for a relay write, as the relay
// rebuilds them (modea/relay_carrier.py::document_amino_note): sorted keys, compact, integers as strings.
func SignBytes(memo, address string, account, sequence uint64) ([]byte, error) {
	doc := map[string]any{
		"account_number": strconv.FormatUint(account, 10),
		"chain_id":       Domain,
		"fee":            map[string]any{"amount": []any{}, "gas": "200000"},
		"memo":           memo,
		"msgs": []any{map[string]any{"type": "cosmos-sdk/MsgSend", "value": map[string]any{
			"amount":       []any{map[string]any{"amount": "1", "denom": "udndr"}},
			"from_address": address, "to_address": address}}},
		"sequence": strconv.FormatUint(sequence, 10),
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

// Verify checks a relay signature the way the relay will: the key derives the identity's address, and the
// signature (low-S) verifies over the rebuilt document. Before step 0 only the lengths were checked.
func Verify(pub, signature []byte, memo, address string, account, sequence uint64) error {
	hrp, want, err := bech32.DecodeAndConvert(address)
	if err != nil {
		return fmt.Errorf("identity address unreadable: %w", err)
	}
	key := &secp256k1.PubKey{Key: pub}
	got, err := bech32.ConvertAndEncode(hrp, key.Address())
	if err != nil {
		return err
	}
	if again, _ := bech32.ConvertAndEncode(hrp, want); got != again {
		return errors.New("relay signature key is not the identity's key")
	}
	msg, err := SignBytes(memo, address, account, sequence)
	if err != nil {
		return err
	}
	if !key.VerifySignature(msg, signature) {
		return errors.New("relay signature does not verify")
	}
	return nil
}
