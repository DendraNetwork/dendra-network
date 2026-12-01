package main

// Translated from test_relay_carrier.py and tests/test_relay_carrier_verifier.py.
//
// From test_relay_carrier.py: the carrier refuses a real chain-id, and the document captured from
// the signing binary on a live chain verifies when rebuilt under the dedicated chain-id and fails
// under the real one. From test_relay_carrier_verifier.py: the adapter that joins carrier and
// canon — an honest write is accepted, a lie about any signed field is refused, and absurd input
// answers false instead of panicking.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

// The document actually signed by the project's signing flow, captured from a live chain. The
// anchor is the real signature, never a forged one; the memo carries 6 bytes, which is why the
// verifier takes the memo as it is.
const (
	carrierGW     = "dendra1hdhn77237xc4zg90ujfslpkk5x24g2rjrq0zza"
	carrierPubB64 = "Ammp1WJTsaU9/bpBG7CxQED1WF5BAkrgZpmGSQe0s4ks"
	carrierSigB64 = "RrGimZ3FcHYSqrAiF225yuzvnhXc6AiobpalCPkdXOVdinukXzEeXoqdXz57bwpYnrcRzCIy/JBS0CQ8FlE7iw=="
	carrierAN     = "10"
	carrierSEQ    = "160"
	carrierMEMO   = "deadbeefcafe"
)

func carrierSignedDoc() map[string]any {
	return map[string]any{
		"body": map[string]any{
			"messages": []any{map[string]any{
				"@type":        "/cosmos.bank.v1beta1.MsgSend",
				"from_address": carrierGW,
				"to_address":   carrierGW,
				"amount":       []any{map[string]any{"denom": "udndr", "amount": "1"}},
			}},
			"memo": carrierMEMO,
		},
		"auth_info": map[string]any{
			"signer_infos": []any{map[string]any{
				"public_key": map[string]any{
					"@type": "/cosmos.crypto.secp256k1.PubKey",
					"key":   carrierPubB64,
				},
				"mode_info": map[string]any{"single": map[string]any{"mode": "SIGN_MODE_LEGACY_AMINO_JSON"}},
				"sequence":  carrierSEQ,
			}},
		},
		"signatures": []any{carrierSigB64},
	}
}

// carrierVerifies is the raw check the first suite runs: the signature over the document bytes.
func carrierVerifies(pub, sig64, doc []byte) bool {
	return (&secp256k1.PubKey{Key: pub}).VerifySignature(doc, sig64)
}

func TestCarrierRefusesARealChainID(t *testing.T) {
	// test_relay_carrier.py (1): the carrier refuses to build under a real chain-id.
	digest := make([]byte, 32)
	copy(digest, carrierMEMO)
	for _, cid := range []string{"dendra", "dendra-1", "cosmoshub-4", "", "dendra/relaywrite/v1"} {
		if _, err := aminoDocForDigest(digest, carrierGW, carrierAN, carrierSEQ, cid); err == nil {
			t.Fatalf("chain_id %q was accepted", cid)
		}
	}
	if _, err := aminoDocForDigest(digest, carrierGW, carrierAN, carrierSEQ, domainChainID); err != nil {
		t.Fatalf("the dedicated chain-id was refused: %v", err)
	}
	if !bytes.HasSuffix([]byte(domainChainID), []byte("/v1")) {
		t.Fatalf("the domain carries no version")
	}
}

func TestCarrierVerifiesTheCapturedSignature(t *testing.T) {
	// test_relay_carrier.py (2): the captured signature, rebuilt here.
	capPub, err := base64.StdEncoding.Strict().DecodeString(carrierPubB64)
	if err != nil {
		t.Fatal(err)
	}
	capSig, err := base64.StdEncoding.Strict().DecodeString(carrierSigB64)
	if err != nil {
		t.Fatal(err)
	}
	pub, sig, seq, err := signatureElements(carrierSignedDoc())
	if err != nil {
		t.Fatal(err)
	}
	if len(pub) != 33 || len(sig) != 64 {
		t.Fatalf("extracted %d key bytes and %d signature bytes", len(pub), len(sig))
	}
	if seq != carrierSEQ {
		t.Fatalf("the sequence returned is %q", seq)
	}
	got, err := addressFromPubkey(pub, "dendra")
	if err != nil {
		t.Fatal(err)
	}
	if got != carrierGW {
		t.Fatalf("the address derived from the key is %s, want the gateway %s", got, carrierGW)
	}
	if !bytes.Equal(capPub, pub) || !bytes.Equal(capSig, sig) {
		t.Fatalf("signature_elements did not return the captured key and signature")
	}
	doc, err := aminoDoc(carrierMEMO, carrierGW, carrierAN, carrierSEQ, domainChainID, "1", "udndr")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(doc, []byte(carrierMEMO)) {
		t.Fatalf("the rebuilt document does not carry the real memo")
	}
	// The captured signature verifies under the dedicated chain-id. The signing flow produces
	// low-S signatures, which the chain verifier requires; that is the one behaviour this test
	// pins against the captured bytes.
	if !carrierVerifies(pub, sig, doc) {
		t.Fatalf("the captured signature does not verify on the rebuilt document")
	}
	// And the production path puts the 32-byte digest in the memo.
	d32, err := hex.DecodeString(carrierMEMO + string(bytes.Repeat([]byte("0"), 52)))
	if err != nil {
		t.Fatal(err)
	}
	prodDoc, err := aminoDocForDigest(d32, carrierGW, carrierAN, carrierSEQ, domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	wantMemo := "\"memo\":\"" + carrierMEMO + string(bytes.Repeat([]byte("0"), 52)) + "\""
	if !bytes.Contains(prodDoc, []byte(wantMemo)) {
		t.Fatalf("the production path does not put the 32-byte digest in the memo: %s", prodDoc)
	}
}

func TestCarrierDomainSeparationIsArithmetic(t *testing.T) {
	// test_relay_carrier.py (3): the same signature under the real chain-id fails, and one altered
	// signed field breaks it.
	doc, err := aminoDoc(carrierMEMO, carrierGW, carrierAN, carrierSEQ, domainChainID, "1", "udndr")
	if err != nil {
		t.Fatal(err)
	}
	capSig, _ := base64.StdEncoding.Strict().DecodeString(carrierSigB64)
	capPub, _ := base64.StdEncoding.Strict().DecodeString(carrierPubB64)
	var generic map[string]any
	if err := json.Unmarshal(doc, &generic); err != nil {
		t.Fatal(err)
	}
	mutated := func(field string, val any) []byte {
		d2 := map[string]any{}
		for k, v := range generic {
			d2[k] = v
		}
		d2[field] = val
		b, _ := marshalCompact(d2)
		return b
	}
	if carrierVerifies(capPub, capSig, mutated("chain_id", "dendra")) {
		t.Fatalf("the signature verified under the real chain-id: the document is broadcastable")
	}
	for _, c := range []struct {
		field string
		val   any
	}{
		{"account_number", "11"}, {"sequence", "161"}, {"memo", string(bytesOf('0', 64))},
	} {
		if carrierVerifies(capPub, capSig, mutated(c.field, c.val)) {
			t.Fatalf("%s altered and the signature still verified", c.field)
		}
	}
}

func TestCarrierRefusedShapes(t *testing.T) {
	// test_relay_carrier.py (4): malformed documents are refused by name.
	digest := make([]byte, 32)
	if _, err := aminoDocForDigest(bytesOf(0, 31), carrierGW, carrierAN, carrierSEQ, domainChainID); err == nil {
		t.Fatalf("a 31-byte digest was accepted")
	}
	if _, err := aminoDocForDigest(digest, "not-an-address", carrierAN, carrierSEQ, domainChainID); err == nil {
		t.Fatalf("an invalid address was accepted")
	}
	if _, err := aminoDoc(carrierMEMO, carrierGW, carrierAN, "abc", domainChainID, "1", "udndr"); err == nil {
		t.Fatalf("a non-numeric sequence was accepted")
	}
	if _, err := memoDigest(map[string]any{"body": map[string]any{"memo": "zz"}}); err == nil {
		t.Fatalf("a non-hexadecimal memo was accepted")
	}
	if _, err := memoDigest(map[string]any{"body": map[string]any{"memo": "abcd"}}); err == nil {
		t.Fatalf("a memo of the wrong size was accepted")
	}
	if _, err := memoDigest(map[string]any{"body": map[string]any{}}); err == nil {
		t.Fatalf("a document without a memo was accepted")
	}
	wrongMode := carrierSignedDoc()
	wrongMode["auth_info"] = map[string]any{"signer_infos": []any{map[string]any{
		"public_key": map[string]any{"key": carrierPubB64},
		"mode_info":  map[string]any{"single": map[string]any{"mode": "SIGN_MODE_DIRECT"}},
		"sequence":   carrierSEQ,
	}}}
	if _, _, _, err := signatureElements(wrongMode); err == nil {
		t.Fatalf("the direct mode was accepted")
	}
	two := carrierSignedDoc()
	two["signatures"] = []any{carrierSigB64, carrierSigB64}
	twoAI := two["auth_info"].(map[string]any)
	twoAI["signer_infos"] = []any{
		twoAI["signer_infos"].([]any)[0], twoAI["signer_infos"].([]any)[0]}
	if _, _, _, err := signatureElements(two); err == nil {
		t.Fatalf("two signers were accepted")
	}
	short := carrierSignedDoc()
	short["signatures"] = []any{base64.StdEncoding.EncodeToString(bytesOf(0, 70))}
	if _, _, _, err := signatureElements(short); err == nil {
		t.Fatalf("a 70-byte signature was accepted")
	}
}

// carrierKeyPair is one ephemeral key of the verifier suite.
func carrierKeyPair() (*secp256k1.PrivKey, []byte) {
	sk := secp256k1.GenPrivKey()
	return sk, sk.PubKey().Bytes()
}

// carrierSignDoc signs an amino document and returns the compact r||s form the wire carries.
func carrierSignDoc(sk *secp256k1.PrivKey, doc []byte) []byte {
	sig, _ := sk.Sign(doc)
	return sig
}

// carrierWrite produces (message, signature) exactly as an honest writer would.
func carrierWrite(sk *secp256k1.PrivKey, pub []byte, kind, key string, body []byte, miner string, height uint64,
	acct, seq, chainID string) ([]byte, []byte, error) {
	message, err := canonicalMessage(kind, key, body, miner, height)
	if err != nil {
		return nil, nil, err
	}
	address, err := addressFromPubkey(pub, defaultHRP)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(message)
	doc, err := aminoDocForDigest(sum[:], address, acct, seq, chainID)
	if err != nil {
		return nil, nil, err
	}
	return message, carrierSignDoc(sk, doc), nil
}

func TestCarrierVerifierAcceptsAnHonestWrite(t *testing.T) {
	// test_relay_carrier_verifier.py::test_an_honest_write_is_accepted.
	sk, pub := carrierKeyPair()
	message, sig, err := carrierWrite(sk, pub, "res", "j1__dm1abcdef", []byte(`{"result":"ok"}`), "dm1abcdef", 4242,
		"10", "160", domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	if !carrierVerifier("10", "160", domainChainID)(pub, message, sig) {
		t.Fatalf("the honest write was refused")
	}
}

func TestCarrierVerifierRefusesALyingField(t *testing.T) {
	// test_relay_carrier_verifier.py::test_lying_about_a_signed_field_invalidates_the_signature.
	// Each case changes one field that entered the signed document, which is what makes those
	// fields self-authenticating and why they can travel from the client unchecked.
	const kind, key, miner = "res", "j1__dm1abcdef", "dm1abcdef"
	var height uint64 = 4242
	body := []byte(`{"result":"ok"}`)
	sk, pub := carrierKeyPair()
	honest, sig, err := carrierWrite(sk, pub, kind, key, body, miner, height, "10", "160", domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	for name, changed := range map[string]struct {
		kind, key, miner string
		body             []byte
		height           uint64
	}{
		"another body":   {kind, key, miner, []byte(`{"result":"cheat"}`), height},
		"another key":    {kind, "j1__dm1other", miner, body, height},
		"another miner":  {kind, key, "dm1other", body, height},
		"another height": {kind, key, miner, body, height + 1},
		"another kind":   {"reveal", key, miner, body, height},
	} {
		forged, err := canonicalMessage(changed.kind, changed.key, changed.body, changed.miner, changed.height)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(honest, forged) {
			t.Fatalf("%s yields the same message: the case measures nothing", name)
		}
		if carrierVerifier("10", "160", domainChainID)(pub, forged, sig) {
			t.Fatalf("%s: the lie verified", name)
		}
	}
}

func TestCarrierVerifierAccountAndSequence(t *testing.T) {
	// test_relay_carrier_verifier.py::test_account_number_and_sequence_cannot_be_lied_about.
	// They travel from the client, and that is safe because a wrong value refuses itself.
	sk, pub := carrierKeyPair()
	message, sig, err := carrierWrite(sk, pub, "res", "j1__dm1abcdef", []byte(`{"result":"ok"}`), "dm1abcdef", 4242,
		"10", "160", domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	if carrierVerifier("11", "160", domainChainID)(pub, message, sig) {
		t.Fatalf("a wrong account number verified")
	}
	if carrierVerifier("10", "161", domainChainID)(pub, message, sig) {
		t.Fatalf("a wrong sequence verified")
	}
}

func TestCarrierVerifierDedicatedChainID(t *testing.T) {
	// test_relay_carrier_verifier.py::test_the_dedicated_chain_id_is_what_makes_the_document_unbroadcastable.
	sk, pub := carrierKeyPair()
	message, sig, err := carrierWrite(sk, pub, "res", "j1__dm1abcdef", []byte(`{"result":"ok"}`), "dm1abcdef", 4242,
		"10", "160", domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	if !carrierVerifier("10", "160", domainChainID)(pub, message, sig) {
		t.Fatalf("the honest write under the dedicated chain-id was refused")
	}
	address, _ := addressFromPubkey(pub, defaultHRP)
	if _, err := aminoDocForDigest(bytesOf(0, 32), address, "10", "160", "dendra"); err == nil {
		t.Fatalf("the builder accepted a real chain-id: the guard sits upstream of any signature")
	}
}

func TestCarrierVerifierSomeonesElseKey(t *testing.T) {
	// test_relay_carrier_verifier.py::test_someone_elses_key_does_not_pass.
	sk, pub := carrierKeyPair()
	_, otherPub := carrierKeyPair()
	message, sig, err := carrierWrite(sk, pub, "res", "j1__dm1abcdef", []byte(`{"result":"ok"}`), "dm1abcdef", 4242,
		"10", "160", domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	if carrierVerifier("10", "160", domainChainID)(otherPub, message, sig) {
		t.Fatalf("another key passed")
	}
}

func TestCarrierVerifierAbsurdInputAnswersFalse(t *testing.T) {
	// test_relay_carrier_verifier.py::test_absurd_input_returns_False_and_NEVER_raises.
	// The verifier runs on input that has not been authenticated yet: a panic here turns a
	// malformed signature, which anyone can send, into a fault of the relay itself.
	verif := carrierVerifier("10", "160", domainChainID)
	for name, args := range map[string][3][]byte{
		"no key":                {nil, []byte("whatever"), bytesOf(0, 64)},
		"no signature":          {bytesOf(2, 33), []byte("whatever"), nil},
		"truncated signature":   {bytesOf(2, 33), []byte("whatever"), bytesOf(0, 63)},
		"key of the wrong size": {bytesOf(2, 10), []byte("whatever"), bytesOf(0, 64)},
		"meaningless signature": {bytesOf(2, 33), []byte("whatever"), bytesOf(0xff, 64)},
	} {
		if verif(args[0], args[1], args[2]) {
			t.Fatalf("%s was accepted", name)
		}
	}
}
