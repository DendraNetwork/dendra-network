package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// The relay carries the sealed request to the miner and the sealed answer back. It is assumed
// hostile: nothing it returns is trusted beyond what authenticates under a key the client holds, and an
// answer that carries the prompt's own nonce is the prompt handed back, not an answer (seal.OpenAnswer).
//
// A request is deposited signed with the key that paid for the job (the relay's second way in):
// the signature names the payer, and the relay checks on the chain that the job is open, that its
// escrow covers the request price, and that the miner the key files the request under is in the
// committee the chain drew.

const (
	relayWriteChainID = "dendra/relay-write/v1"
	relayWriteDomain  = "dendra/relay-write/v1"

	hdrMiner  = "X-Dendra-Miner"
	hdrHeight = "X-Dendra-Height"
	hdrPubkey = "X-Dendra-Pubkey"
	hdrSig    = "X-Dendra-Sig"
	hdrAcct   = "X-Dendra-Acct"
	hdrSeq    = "X-Dendra-Seq"

	maxRelayBody = 8 << 20
)

// canonicalRelayMessage is the exact message the signature covers:
//
//	lp(domain) | lp(kind) | lp(key) | lp(miner_id) | sha256(body)[32] | U64BE(height)
//
// with lp a 4-byte big-endian length prefix, never a separator.
func canonicalRelayMessage(kind, key string, body []byte, minerID string, height uint64) []byte {
	lp := func(b []byte) []byte {
		out := make([]byte, 4+len(b))
		binary.BigEndian.PutUint32(out, uint32(len(b)))
		copy(out[4:], b)
		return out
	}
	digest := sha256.Sum256(body)
	out := lp([]byte(relayWriteDomain))
	out = append(out, lp([]byte(kind))...)
	out = append(out, lp([]byte(key))...)
	out = append(out, lp([]byte(minerID))...)
	out = append(out, digest[:]...)
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], height)
	return append(out, h[:]...)
}

// aminoCarrier is the document the signature is made over: a self-transfer of 1 udndr under a
// chain id no chain accepts, whose memo is the digest of the canonical message. Keys sorted,
// compact, no HTML escaping: one comma out of place and the relay refuses the signature.
func aminoCarrier(digest []byte, address string, acct account) ([]byte, error) {
	doc := map[string]any{
		"account_number": strconv.FormatUint(acct.Number, 10),
		"chain_id":       relayWriteChainID,
		"fee":            map[string]any{"amount": []any{}, "gas": "200000"},
		"memo":           hex.EncodeToString(digest),
		"msgs": []any{map[string]any{
			"type": "cosmos-sdk/MsgSend",
			"value": map[string]any{
				"amount":       []any{map[string]any{"amount": "1", "denom": denom}},
				"from_address": address,
				"to_address":   address,
			},
		}},
		"sequence": strconv.FormatUint(acct.Sequence, 10),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// relayWriteHeaders signs one deposit over the exact body that will be sent.
func relayWriteHeaders(key *secp256k1.PrivKey, kind, objKey string, body []byte, minerID string, height uint64, acct account) (map[string]string, error) {
	addr, err := addressOf(key)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(canonicalRelayMessage(kind, objKey, body, minerID, height))
	doc, err := aminoCarrier(digest[:], addr, acct)
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(doc)
	if err != nil || len(sig) != 64 {
		return nil, errors.New("the deposit could not be signed")
	}
	return map[string]string{
		hdrMiner:  minerID,
		hdrHeight: strconv.FormatUint(height, 10),
		hdrPubkey: base64.StdEncoding.EncodeToString(key.PubKey().Bytes()),
		hdrSig:    base64.StdEncoding.EncodeToString(sig),
		hdrAcct:   strconv.FormatUint(acct.Number, 10),
		hdrSeq:    strconv.FormatUint(acct.Sequence, 10),
	}, nil
}

// relay is the client of one relay.
type relay struct {
	base string
	http *http.Client
}

// requestPrice is the price the relay asks for a signed request, 0 when it asks none (signing is
// off or no price is set: a signed request would be refused).
func (r *relay) requestPrice(ctx context.Context) (int64, error) {
	body, status, err := r.fetch(ctx, http.MethodGet, "/request-price", nil, nil, 4096)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return 0, fmt.Errorf("the relay answered %d to its request price", status)
	}
	var doc struct {
		Price json.RawMessage `json:"request_price_udndr"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Price) == 0 {
		return 0, errors.New("the relay's request price is not a document of the expected shape")
	}
	if string(doc.Price) == "null" {
		return 0, nil
	}
	var u uintString
	if err := u.UnmarshalJSON(doc.Price); err != nil || u == 0 || u > 1<<62 {
		return 0, errors.New("the relay's request price is not a positive whole number")
	}
	return int64(u), nil
}

// depositStatus is what a deposit came to: delivered, or refused with the relay's reason.
type depositStatus int

const (
	depositOK      depositStatus = iota // written
	depositExists                       // the store is write-once: an earlier copy is there and counts as delivered
	depositRefused                      // anything else
)

// deposit posts one sealed request, signed. The reason of a refusal is returned for the user.
func (r *relay) deposit(ctx context.Context, kind, objKey string, body []byte, headers map[string]string) (depositStatus, string) {
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		h[k] = v
	}
	resp, status, err := r.fetch(ctx, http.MethodPost, "/"+kind+"/"+url.PathEscape(objKey), body, h, 4096)
	if err != nil {
		return depositRefused, err.Error()
	}
	switch {
	case status == http.StatusConflict:
		return depositExists, ""
	case status >= 200 && status < 300:
		return depositOK, ""
	}
	return depositRefused, fmt.Sprintf("the relay answered %d: %s", status, strings.TrimSpace(string(resp)))
}

// sealedAnswer is the answer the relay holds for one (job, miner).
type sealedAnswer struct {
	Nonce  []byte
	CT     []byte
	InTok  int64 // telemetry the miner declares; never used as money
	OutTok int64
	Proof  seal.ProofField // of the words, for verifyEngagement
}

// answer reads the sealed answer; nil with no error when there is none yet.
func (r *relay) answer(ctx context.Context, objKey string) (*sealedAnswer, error) {
	body, status, err := r.fetch(ctx, http.MethodGet, "/res/"+url.PathEscape(objKey), nil, nil, maxRelayBody)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("the relay answered %d for the answer", status)
	}
	var doc struct {
		Nonce  string          `json:"nonce"`
		CT     string          `json:"ct"`
		InTok  *int64          `json:"in_tok"`
		OutTok *int64          `json:"out_tok"`
		Proof  seal.ProofField `json:"proof"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("the relay's answer is not a document of the expected shape")
	}
	nonce, err1 := hex.DecodeString(doc.Nonce)
	ct, err2 := hex.DecodeString(doc.CT)
	if err1 != nil || err2 != nil || len(nonce) == 0 || len(ct) == 0 {
		return nil, errors.New("the relay's answer is not hexadecimal")
	}
	out := &sealedAnswer{Nonce: nonce, CT: ct, Proof: doc.Proof}
	if doc.InTok != nil {
		out.InTok = *doc.InTok
	}
	if doc.OutTok != nil {
		out.OutTok = *doc.OutTok
	}
	return out, nil
}

func (r *relay) fetch(ctx context.Context, method, path string, body []byte, headers map[string]string, limit int64) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, rd)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(out)) > limit {
		return nil, 0, fmt.Errorf("the relay answered more than %d bytes", limit)
	}
	return out, resp.StatusCode, nil
}
