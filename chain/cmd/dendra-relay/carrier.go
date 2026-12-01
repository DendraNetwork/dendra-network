package main

// The carrier of a signed write: an amino document under a dedicated chain-id.
//
// The document is signed offline and never broadcast, and a dedicated chain-id is what keeps a
// captured document from becoming a denial of service against the signer's next real transaction:
// the chain recomputes the bytes under its own chain-id, the signature stops matching, and unlike
// a wrong sequence number it never becomes valid again. The carrier refuses to build under a real
// chain-id, since the caller is trusted with everything except the one parameter that makes the
// carrier safe.
//
// The signer's address is derived from the key, never transported, and the signature verifies over
// the sha256 of the document bytes, in the compact r||s form the project's signing flow produces.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

const domainChainID = "dendra/relay-write/v1"

// carrierMarker is the marker a chain-id must carry. It tests what the value is, so adding a
// network cannot need a change here, where a list of refused chain-ids would be forgotten.
const carrierMarker = "/relay-write/"

// errInvalidCarrier marks every refused document shape.
var errInvalidCarrier = errors.New("invalid carrier")

// invalidCarrier wraps a message in the carrier refusal.
func invalidCarrier(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errInvalidCarrier, fmt.Sprintf(format, args...))
}

// checkChainID refuses a chain-id without the marker.
func checkChainID(chainID string) error {
	if chainID == "" {
		return invalidCarrier("chain_id is empty or not a string")
	}
	if !bytes.Contains([]byte(chainID), []byte(carrierMarker)) {
		return invalidCarrier("chain_id %q does not carry %q — refused. A document signed under a "+
			"real chain-id is broadcastable: it consumes the account sequence and makes its next "+
			"transaction fail. That is the denial of service this carrier exists to prevent.",
			chainID, carrierMarker)
	}
	return nil
}

// aminoDoc builds the exact bytes the signing flow signs, with a free-form memo. Keys are sorted
// and separators compact, so one comma out of place would stop a signature from verifying. The
// verifier takes the memo as it is: rebuilding whatever it is given is what lets it judge a
// document it did not produce itself.
func aminoDoc(note, address, accountNumber, sequence, chainID, amount, denom string) ([]byte, error) {
	if err := checkChainID(chainID); err != nil {
		return nil, err
	}
	if !isDigits(accountNumber) {
		return nil, invalidCarrier("account_number is not numeric: %q", accountNumber)
	}
	if !isDigits(sequence) {
		return nil, invalidCarrier("sequence is not numeric: %q", sequence)
	}
	if !bytes.Contains([]byte(address), []byte("1")) {
		return nil, invalidCarrier("invalid address: %q", address)
	}
	doc := map[string]any{
		"account_number": accountNumber,
		"chain_id":       chainID,
		"fee":            map[string]any{"amount": []any{}, "gas": "200000"},
		"memo":           note,
		"msgs": []any{map[string]any{
			"type": "cosmos-sdk/MsgSend",
			"value": map[string]any{
				"amount":       []any{map[string]any{"amount": amount, "denom": denom}},
				"from_address": address,
				"to_address":   address,
			},
		}},
		"sequence": sequence,
	}
	return marshalCompact(doc)
}

// aminoDocForDigest is the document of a real write: the memo is the digest, 32 bytes, in
// hexadecimal. The 32-byte rule is imposed here, in the builder, so the verifier stays able to
// rebuild any document it is handed.
func aminoDocForDigest(digest []byte, address, accountNumber, sequence, chainID string) ([]byte, error) {
	if len(digest) != 32 {
		return nil, invalidCarrier("digest of %d bytes, 32 expected", len(digest))
	}
	return aminoDoc(hex.EncodeToString(digest), address, accountNumber, sequence, chainID, "1", "udndr")
}

// isDigits answers for non-empty ASCII digits, the only form the headers carry.
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// marshalCompact writes JSON with sorted keys, compact separators and no HTML escaping, the exact
// form the signatures are computed over.
func marshalCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	// Encode appends a newline; the document bytes stop at the JSON.
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// memoDigest extracts the digest from a signed document's memo, 32 hex-encoded bytes.
func memoDigest(signedDoc map[string]any) ([]byte, error) {
	body, ok := signedDoc["body"].(map[string]any)
	if !ok {
		return nil, invalidCarrier("document without a readable memo")
	}
	memo, ok := body["memo"].(string)
	if !ok {
		return nil, invalidCarrier("document without a readable memo")
	}
	b, err := hex.DecodeString(memo)
	if err != nil {
		return nil, invalidCarrier("non-hexadecimal memo: %.40q", memo)
	}
	if len(b) != 32 {
		return nil, invalidCarrier("memo of %d bytes, 32 expected", len(b))
	}
	return b, nil
}

// signatureElements reads (pubkey, signature, sequence) from the signed JSON document. Exactly one
// signer and one signature: a multi-signer document makes no sense here, and taking the first would
// be choosing blindly. Only the amino-json sign mode is verifiable without a chain stack.
func signatureElements(signedDoc map[string]any) (pub, sig []byte, sequence string, err error) {
	authInfo, ok := signedDoc["auth_info"].(map[string]any)
	if !ok {
		return nil, nil, "", invalidCarrier("unexpected structure")
	}
	infosAny, ok := authInfo["signer_infos"].([]any)
	if !ok {
		return nil, nil, "", invalidCarrier("unexpected structure")
	}
	sigsAny, ok := signedDoc["signatures"].([]any)
	if !ok {
		return nil, nil, "", invalidCarrier("unexpected structure")
	}
	if len(infosAny) != 1 || len(sigsAny) != 1 {
		return nil, nil, "", invalidCarrier("%d signer(s) and %d signature(s) — exactly 1 and 1 required",
			len(infosAny), len(sigsAny))
	}
	si, ok := infosAny[0].(map[string]any)
	if !ok {
		return nil, nil, "", invalidCarrier("unexpected structure")
	}
	mode := ""
	if mi, ok := si["mode_info"].(map[string]any); ok {
		if single, ok := mi["single"].(map[string]any); ok {
			mode, _ = single["mode"].(string)
		}
	}
	if mode != "SIGN_MODE_LEGACY_AMINO_JSON" {
		return nil, nil, "", invalidCarrier("mode %q — only SIGN_MODE_LEGACY_AMINO_JSON is verifiable without a chain stack; "+
			"`direct` would require protobuf, which is the dependency being avoided here", mode)
	}
	pubKeyObj, _ := si["public_key"].(map[string]any)
	pubB64, _ := pubKeyObj["key"].(string)
	sigB64, _ := sigsAny[0].(string)
	pub, err = base64.StdEncoding.Strict().DecodeString(pubB64)
	if err != nil {
		return nil, nil, "", invalidCarrier("key or signature is not base64")
	}
	sig, err = base64.StdEncoding.Strict().DecodeString(sigB64)
	if err != nil {
		return nil, nil, "", invalidCarrier("key or signature is not base64")
	}
	if len(pub) != 33 {
		return nil, nil, "", invalidCarrier("public key of %d bytes, 33 expected (compressed secp256k1)", len(pub))
	}
	if len(sig) != 64 {
		return nil, nil, "", invalidCarrier("signature of %d bytes, 64 expected — a chain signature is a compact r||s,"+
			" not DER; without conversion, a valid signature fails verification", len(sig))
	}
	if seq, ok := si["sequence"].(string); ok {
		sequence = seq
	} else if seqf, ok := si["sequence"].(float64); ok {
		sequence = fmt.Sprintf("%d", int64(seqf))
	}
	return pub, sig, sequence, nil
}

// addressFromPubkey derives the bech32 address of a compressed secp256k1 key with the chain's own
// derivation, then encodes it under hrp. Deriving it at verification removes a field to lie about:
// a value that can be recomputed is not a value to carry.
func addressFromPubkey(pub []byte, hrp string) (string, error) {
	if len(pub) != 33 {
		return "", fmt.Errorf("public key of %d bytes, 33 expected", len(pub))
	}
	addr := (&secp256k1.PubKey{Key: append([]byte(nil), pub...)}).Address()
	return bech32.ConvertAndEncode(hrp, addr)
}

// addressMatchesPubkey is the binding check the tests hold: does this key derive this address?
func addressMatchesPubkey(pub []byte, address string) bool {
	derived, err := addressFromPubkey(pub, hrpOf(address))
	if err != nil {
		return false
	}
	return derived == address
}

// hrpOf reads the human-readable part of a bech32 address, everything before its last "1".
func hrpOf(address string) string {
	i := bytes.LastIndexByte([]byte(address), '1')
	if i < 0 {
		return ""
	}
	return address[:i]
}

// carrierVerifier returns the verify_signature the write verdict injects: it rebuilds the amino
// document from the presented key, the digest of the canonical message, and the account and
// sequence from the headers, then checks the signature with the chain's own secp256k1 verifier.
// Every anomaly answers false: an exception escaping here would turn a malformed signature, which
// anyone can send, into a fault of the relay itself.
func carrierVerifier(accountNumber, sequence, chainID string) func(pub, message, sig []byte) bool {
	return func(pub, message, sig []byte) bool {
		defer func() { _ = recover() }()
		address, err := addressFromPubkey(pub, defaultHRP)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(message)
		doc, err := aminoDocForDigest(sum[:], address, accountNumber, sequence, chainID)
		if err != nil {
			return false
		}
		key := &secp256k1.PubKey{Key: append([]byte(nil), pub...)}
		// VerifySignature hashes the document with sha256 and checks the compact r||s form; the
		// chain's own guard against malleable signatures comes with it.
		return key.VerifySignature(doc, sig)
	}
}

// digestDocument is the sha256 of an amino document, what an offline signer asks a machine to
// remember of one document.
func digestDocument(docAmino []byte) []byte {
	sum := sha256.Sum256(docAmino)
	return sum[:]
}
