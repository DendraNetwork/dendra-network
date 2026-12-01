package relay

// The relay signature, replayed with the real `dendrad` instead of a Python double (G101, idea i3 of the
// closed G73 sheet). The unit tests of relay_test.go sign with a key held in the test; here the signature
// comes out of `dendrad tx sign --sign-mode amino-json`, so a divergence between what the CLI signs and
// SignBytes (a field order, a space, an escape) turns the test red.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	dcrd "github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrdecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/ripemd160"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// realDendradEnv names the `dendrad` binary built from this tree; without it the test is skipped.
const realDendradEnv = "DENDRA_REAL_DENDRAD"

// realDendradOutEnv optionally names a file where the cases and the headers they produced are written, for the
// Python verifier of the relay (miner_equivalence/dendrad_real_bench.py).
const realDendradOutEnv = "DENDRA_REAL_DENDRAD_OUT"

// independentVerify checks a 64-byte compact signature over the SHA-256 of msg with the dcrd secp256k1
// library, not with relay.Verify nor the SDK key type: the second opinion of the equivalence rule.
func independentVerify(pub, sig, msg []byte) (bool, error) {
	if len(sig) != 64 {
		return false, fmt.Errorf("signature of %d bytes", len(sig))
	}
	pk, err := dcrd.ParsePubKey(pub)
	if err != nil {
		return false, err
	}
	var r, s dcrd.ModNScalar
	if r.SetByteSlice(sig[:32]) || s.SetByteSlice(sig[32:]) {
		return false, fmt.Errorf("signature scalar overflows the curve order")
	}
	if s.IsOverHalfOrder() {
		return false, fmt.Errorf("signature is high-S")
	}
	digest := sha256.Sum256(msg)
	return dcrdecdsa.NewSignature(&r, &s).Verify(digest[:], pk), nil
}

// independentAddress is the bech32 address of a compressed key: ripemd160(sha256(pub)), written with the
// prefix of the keyring's address.
func independentAddress(t *testing.T, pub []byte, like string) string {
	t.Helper()
	hrp, _, err := bech32.DecodeAndConvert(like)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pub)
	h := ripemd160.New()
	h.Write(sum[:])
	address, err := bech32.ConvertAndEncode(hrp, h.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// realCase is one write the real `dendrad` signs, and the headers it came back with.
type realCase struct {
	Kind     string            `json:"kind"`
	Key      string            `json:"key"`
	ID       string            `json:"id"`
	Body     string            `json:"body"`
	Height   uint64            `json:"height"`
	Account  uint64            `json:"account"`
	Sequence uint64            `json:"sequence"`
	Address  string            `json:"address"`
	Headers  map[string]string `json:"headers"`
}

// TestRealDendradSignsSignBytes: `dendrad` signs exactly relay.SignBytes, at height 0 (Sign) and at a non-zero
// height (SignAt), and the key it returns is the keyring's.
func TestRealDendradSignsSignBytes(t *testing.T) {
	bin := os.Getenv(realDendradEnv)
	if bin == "" {
		t.Skipf("%s is not set: no real dendrad to sign with (build ./cmd/dendrad and name it to run this test)", realDendradEnv)
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(bin); err != nil || st.IsDir() {
		t.Fatalf("%s=%s is not a file: %v", realDendradEnv, bin, err)
	}
	// A throwaway home and keyring: the real binary never reads or writes the developer's own.
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyDir := filepath.Join(home, "keyring")
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	chain := &chaincli.Chain{ID: "relay-miner", Backend: "test", KeyDir: keyDir}

	out, _, err := chaincli.Command("", "keys", "add", chain.ID, "--keyring-backend", "test", "--keyring-dir", keyDir, "--output", "json")
	if err != nil {
		t.Fatal("keys add:", err)
	}
	var added struct {
		Address string `json:"address"`
		Pubkey  string `json:"pubkey"`
	}
	if err := json.Unmarshal([]byte(out), &added); err != nil || added.Address == "" {
		t.Fatalf("keys add answer unreadable: %v %q", err, out)
	}
	shown, _, err := chaincli.Command("", "keys", "show", chain.ID, "-a", "--keyring-backend", "test", "--keyring-dir", keyDir)
	if err != nil {
		t.Fatal("keys show:", err)
	}
	if got := trimLine(shown); got != added.Address {
		t.Fatalf("keys show -a is %q, keys add said %q", got, added.Address)
	}

	cases := []realCase{
		{Kind: "res", Key: "job-0001__relay-miner", ID: chain.ID, Body: `{"ct":"00","nonce":"11"}`, Height: 0, Account: 7, Sequence: 3},
		{Kind: "res", Key: "job-0002__relay-miner", ID: chain.ID, Body: `{"ct":"aa","in_tok":3,"out_tok":9,"kit_version":17}`, Height: 123456, Account: 7, Sequence: 3},
		{Kind: "hw-detail/dendra-mainnet", Key: "dm1abc", ID: chain.ID, Body: `{"cards":[]}`, Height: 18446744073709551615, Account: 0, Sequence: 0},
		{Kind: "res", Key: "job-0003__relay-miner", ID: chain.ID, Body: `{"answer":"<b>&amp;</b> \"quoted\" \u00fc"}`, Height: 1, Account: 4294967296, Sequence: 99},
	}
	for i := range cases {
		c := &cases[i]
		name := c.Kind + "/" + strconv.FormatUint(c.Height, 10)
		t.Run(name, func(t *testing.T) {
			s := &Signer{Chain: chain, Address: added.Address, Dir: home, account: []uint64{c.Account, c.Sequence}}
			var headers map[string]string
			var err error
			if c.Height == 0 {
				headers, err = s.Sign(c.Kind, c.Key, []byte(c.Body))
			} else {
				headers, err = s.SignAt(c.Kind, c.Key, []byte(c.Body), c.Height)
			}
			if err != nil {
				// SignAt verifies with Verify before returning: a refusal here is the divergence itself.
				t.Fatal("signature by the real dendrad refused:", err)
			}
			c.Address, c.Headers = added.Address, headers
			if headers["X-Dendra-Height"] != strconv.FormatUint(c.Height, 10) || headers["X-Dendra-Miner"] != chain.ID ||
				headers["X-Dendra-Acct"] != strconv.FormatUint(c.Account, 10) || headers["X-Dendra-Seq"] != strconv.FormatUint(c.Sequence, 10) {
				t.Fatalf("headers do not carry the signed values: %v", headers)
			}
			pub, perr := base64.StdEncoding.DecodeString(headers["X-Dendra-Pubkey"])
			sig, serr := base64.StdEncoding.DecodeString(headers["X-Dendra-Sig"])
			if perr != nil || serr != nil {
				t.Fatalf("headers are not base64: %v %v", perr, serr)
			}
			memo, err := CanonicalDigestAt(c.Kind, c.Key, c.ID, []byte(c.Body), c.Height)
			if err != nil {
				t.Fatal(err)
			}
			// (a) the package's own verification, called again here on the produced headers.
			if err := Verify(pub, sig, memo, added.Address, c.Account, c.Sequence); err != nil {
				t.Fatal("relay.Verify refused the real signature:", err)
			}
			// (b) the same bytes, by a library that is neither the package's code nor the SDK's key type. The
			// expected document is also spelled out here by hand, so SignBytes is judged against a literal.
			msg, err := SignBytes(memo, added.Address, c.Account, c.Sequence)
			if err != nil {
				t.Fatal(err)
			}
			literal := fmt.Sprintf(`{"account_number":"%d","chain_id":"dendra/relay-write/v1","fee":{"amount":[],"gas":"200000"},"memo":"%s","msgs":[{"type":"cosmos-sdk/MsgSend","value":{"amount":[{"amount":"1","denom":"udndr"}],"from_address":"%s","to_address":"%s"}}],"sequence":"%d"}`,
				c.Account, memo, added.Address, added.Address, c.Sequence)
			if string(msg) != literal {
				t.Fatalf("SignBytes diverges from the amino document:\n%s\n%s", msg, literal)
			}
			ok, err := independentVerify(pub, sig, msg)
			if err != nil || !ok {
				t.Fatalf("independent secp256k1 verification of sha256(SignBytes) failed: ok=%v err=%v", ok, err)
			}
			// The control: the same signature must not verify over a document with another sequence or another
			// height, or the check above would prove nothing.
			other, _ := SignBytes(memo, added.Address, c.Account, c.Sequence+1)
			if ok, _ := independentVerify(pub, sig, other); ok {
				t.Fatal("independent verification accepted another sequence")
			}
			otherMemo, _ := CanonicalDigestAt(c.Kind, c.Key, c.ID, []byte(c.Body), c.Height+1)
			otherDoc, _ := SignBytes(otherMemo, added.Address, c.Account, c.Sequence)
			if ok, _ := independentVerify(pub, sig, otherDoc); ok {
				t.Fatal("independent verification accepted another height")
			}
			// The key is the keyring's: it derives the address, computed by hand.
			if got := independentAddress(t, pub, added.Address); got != added.Address {
				t.Fatalf("the returned key derives %s, the keyring holds %s", got, added.Address)
			}
			if want := base64.StdEncoding.EncodeToString(pub); added.Pubkey == "" || !jsonHasKey(added.Pubkey, want) {
				t.Fatalf("the returned key is not the one keys add created: %s vs %s", want, added.Pubkey)
			}
		})
	}
	if t.Failed() {
		return
	}
	if path := os.Getenv(realDendradOutEnv); path != "" {
		b, err := json.MarshalIndent(cases, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func trimLine(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// jsonHasKey reports whether the {"key": ...} document keys add prints carries key.
func jsonHasKey(doc, key string) bool {
	var d struct {
		Key string `json:"key"`
	}
	return json.Unmarshal([]byte(doc), &d) == nil && d.Key == key
}
