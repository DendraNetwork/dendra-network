package main

// The device client (cmd/dendra-device) signs its deposits with its own code. This test feeds the
// vector it produced (cmd/dendra-device/testdata/relay_write_vector.json, written by
// cmd/dendra-device/relay_test.go::TestRelayWriteVectorIsTheOneTheRelayReads) to the relay's own
// message builder and verifier, so neither side can drift from the other unseen.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"testing"
)

type deviceVector struct {
	Kind     string            `json:"kind"`
	Key      string            `json:"key"`
	MinerID  string            `json:"miner_id"`
	Body     string            `json:"body"`
	Height   uint64            `json:"height"`
	Account  uint64            `json:"account_number"`
	Sequence uint64            `json:"sequence"`
	Message  string            `json:"message_hex"`
	Carrier  string            `json:"carrier"`
	Headers  map[string]string `json:"headers"`
}

func loadDeviceVector(t *testing.T) deviceVector {
	t.Helper()
	raw, err := os.ReadFile("../dendra-device/testdata/relay_write_vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v deviceVector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDeviceDepositIsWhatTheRelayVerifies(t *testing.T) {
	v := loadDeviceVector(t)
	msg, err := canonicalMessage(v.Kind, v.Key, []byte(v.Body), v.MinerID, v.Height)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(msg) != v.Message {
		t.Fatalf("the relay's canonical message differs from the device's:\n relay  %x\n device %s", msg, v.Message)
	}
	pub, err := base64.StdEncoding.DecodeString(v.Headers[headerPubkey])
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(v.Headers[headerSig])
	if err != nil {
		t.Fatal(err)
	}
	acct, seq := strconv.FormatUint(v.Account, 10), strconv.FormatUint(v.Sequence, 10)
	if v.Headers[headerAcct] != acct || v.Headers[headerSeq] != seq || v.Headers[headerMiner] != v.MinerID ||
		v.Headers[headerHeight] != strconv.FormatUint(v.Height, 10) {
		t.Fatalf("headers %v do not carry the account, sequence, miner and height", v.Headers)
	}
	// The carrier document the device signed is the one the relay rebuilds from the same fields.
	address, err := addressFromPubkey(pub, defaultHRP)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(msg)
	doc, err := aminoDocForDigest(sum[:], address, acct, seq, domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(doc, []byte(v.Carrier)) {
		t.Fatalf("carrier documents differ:\n relay  %s\n device %s", doc, v.Carrier)
	}
	verify := carrierVerifier(acct, seq, domainChainID)
	if !verify(pub, msg, sig) {
		t.Fatal("the relay's verifier refuses the device's signature")
	}
	// The same signature must not pass for another body, height, account or sequence.
	other, _ := canonicalMessage(v.Kind, v.Key, []byte(v.Body+" "), v.MinerID, v.Height)
	if verify(pub, other, sig) {
		t.Error("the signature verifies for another body")
	}
	later, _ := canonicalMessage(v.Kind, v.Key, []byte(v.Body), v.MinerID, v.Height+1)
	if verify(pub, later, sig) {
		t.Error("the signature verifies for another height")
	}
	if carrierVerifier(strconv.FormatUint(v.Account+1, 10), seq, domainChainID)(pub, msg, sig) ||
		carrierVerifier(acct, strconv.FormatUint(v.Sequence+1, 10), domainChainID)(pub, msg, sig) {
		t.Error("the signature verifies for another account number or sequence")
	}
}
