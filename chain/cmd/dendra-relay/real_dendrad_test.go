package main

// The relay's signature path, replayed with the real `dendrad` (G101, on the relay's side). The miner's
// test internal/relay/relay_dendrad_test.go::TestRealDendradSignsSignBytes proves that `dendrad` signs the
// miner's relay.SignBytes; here the same binary signs deposits that this relay then judges over HTTP, so a
// divergence between what the CLI signs and what carrier.go::aminoDoc or canon.go::canonicalMessage rebuild
// (a field order, a space, an escape, a length prefix) turns the test red. The document and the canonical
// message the CLI signs are spelled out by hand here, never taken from the relay's code.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// realDendradEnv names the `dendrad` binary built from this tree; without it the test is skipped.
const realDendradEnv = "DENDRA_REAL_DENDRAD"

// realSigner is one key of a throwaway `test` keyring, and the binary that signs with it.
type realSigner struct {
	bin, home, keyDir, name, address, pub string
}

// runDendrad runs the binary with the throwaway home only: nothing of the developer's own is read.
func runDendrad(t *testing.T, bin, home string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	cmd.Dir = home
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("dendrad %s: %v\n%s", strings.Join(args[:2], " "), err, stderr)
	}
	return out
}

func newRealSigner(t *testing.T, bin, home, name string) *realSigner {
	t.Helper()
	keyDir := filepath.Join(home, "keyring")
	out := runDendrad(t, bin, home, "keys", "add", name, "--keyring-backend", "test", "--keyring-dir", keyDir, "--output", "json")
	var added struct {
		Address string `json:"address"`
		Pubkey  string `json:"pubkey"`
	}
	if err := json.Unmarshal(out, &added); err != nil || added.Address == "" {
		t.Fatalf("keys add answer unreadable: %v %q", err, out)
	}
	var pk struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(added.Pubkey), &pk); err != nil || pk.Key == "" {
		t.Fatalf("keys add public key unreadable: %v %q", err, added.Pubkey)
	}
	return &realSigner{bin: bin, home: home, keyDir: keyDir, name: name, address: added.Address, pub: pk.Key}
}

// handMessage is the canonical message of a write, spelled out field by field: four fields with a 4-byte
// big-endian length prefix (the domain, the kind, the key, the miner), the sha256 of the body, the height
// in 8 big-endian bytes.
func handMessage(kind, key string, body []byte, miner string, height uint64) []byte {
	var out []byte
	for _, f := range []string{"dendra/relay-write/v1", kind, key, miner} {
		out = binary.BigEndian.AppendUint32(out, uint32(len(f)))
		out = append(out, f...)
	}
	sum := sha256.Sum256(body)
	out = append(out, sum[:]...)
	return binary.BigEndian.AppendUint64(out, height)
}

// handDocument is the amino document `dendrad tx sign --sign-mode amino-json` signs for a relay write, as a
// literal.
func handDocument(memo, address string, account, sequence uint64) string {
	return fmt.Sprintf(`{"account_number":"%d","chain_id":"dendra/relay-write/v1","fee":{"amount":[],"gas":"200000"},"memo":"%s","msgs":[{"type":"cosmos-sdk/MsgSend","value":{"amount":[{"amount":"1","denom":"udndr"}],"from_address":"%s","to_address":"%s"}}],"sequence":"%d"}`,
		account, memo, address, address, sequence)
}

// sign has the real binary sign one deposit and answers the six headers a writer sends. Before the
// signature, the relay's own builders are compared with the hand-written forms, so a sabotage of either one
// is named rather than read as a refused signature.
func (s *realSigner) sign(t *testing.T, kind, key string, body []byte, miner string, height, account, sequence uint64) map[string]string {
	t.Helper()
	message := handMessage(kind, key, body, miner, height)
	sum := sha256.Sum256(message)
	memo := hex.EncodeToString(sum[:])
	if relayMessage, err := canonicalMessage(kind, key, body, miner, height); err != nil || string(relayMessage) != string(message) {
		t.Errorf("canon.go::canonicalMessage diverges from the canonical message spelled out by hand (err=%v)", err)
	}
	if doc, err := aminoDocForDigest(sum[:], s.address, strconv.FormatUint(account, 10), strconv.FormatUint(sequence, 10), domainChainID); err != nil || string(doc) != handDocument(memo, s.address, account, sequence) {
		t.Errorf("carrier.go::aminoDocForDigest diverges from the amino document:\n%s\n%s", doc, handDocument(memo, s.address, account, sequence))
	}
	unsigned := map[string]any{
		"body": map[string]any{"messages": []any{map[string]any{"@type": "/cosmos.bank.v1beta1.MsgSend", "from_address": s.address, "to_address": s.address,
			"amount": []any{map[string]any{"denom": "udndr", "amount": "1"}}}}, "memo": memo, "timeout_height": "0",
			"extension_options": []any{}, "non_critical_extension_options": []any{}},
		"auth_info":  map[string]any{"signer_infos": []any{}, "fee": map[string]any{"amount": []any{}, "gas_limit": "200000", "payer": "", "granter": ""}},
		"signatures": []any{},
	}
	b, _ := json.Marshal(unsigned)
	path := filepath.Join(s.home, "unsigned.json")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	out := runDendrad(t, s.bin, s.home, "tx", "sign", path, "--from", s.name, "--chain-id", "dendra/relay-write/v1",
		"--sign-mode", "amino-json", "--offline", "--account-number", strconv.FormatUint(account, 10),
		"--sequence", strconv.FormatUint(sequence, 10), "--keyring-backend", "test", "--keyring-dir", s.keyDir, "--output", "json")
	var signed struct {
		AuthInfo struct {
			SignerInfos []struct {
				PublicKey struct {
					Key string `json:"key"`
				} `json:"public_key"`
				ModeInfo struct {
					Single struct {
						Mode string `json:"mode"`
					} `json:"single"`
				} `json:"mode_info"`
			} `json:"signer_infos"`
		} `json:"auth_info"`
		Signatures []string `json:"signatures"`
	}
	if err := json.Unmarshal(out, &signed); err != nil || len(signed.AuthInfo.SignerInfos) != 1 || len(signed.Signatures) != 1 {
		t.Fatalf("signed document unreadable: %v %s", err, out)
	}
	info := signed.AuthInfo.SignerInfos[0]
	if info.ModeInfo.Single.Mode != "SIGN_MODE_LEGACY_AMINO_JSON" || info.PublicKey.Key != s.pub {
		t.Fatalf("signed with mode %q and key %q, want amino-json and %q", info.ModeInfo.Single.Mode, info.PublicKey.Key, s.pub)
	}
	// The header names are written as the miner writes them (internal/relay/relay.go::SignAt), never taken from
	// this package's constants: a renamed constant on the relay's side must turn this test red.
	return map[string]string{
		"X-Dendra-Miner": miner, "X-Dendra-Height": strconv.FormatUint(height, 10), "X-Dendra-Pubkey": info.PublicKey.Key,
		"X-Dendra-Sig": signed.Signatures[0], "X-Dendra-Acct": strconv.FormatUint(account, 10), "X-Dendra-Seq": strconv.FormatUint(sequence, 10),
	}
}

// copyHeaders is a copy the counter-cases alter without touching the honest set.
func copyHeaders(h map[string]string) map[string]string {
	c := make(map[string]string, len(h))
	for k, v := range h {
		c[k] = v
	}
	return c
}

// withHeader is a copy of h with one header replaced.
func withHeader(h map[string]string, name, value string) map[string]string {
	c := copyHeaders(h)
	c[name] = value
	return c
}

// otherHeight is a height the honest one is not, inside the 64-bit range.
func otherHeight(h uint64) string {
	if h == math.MaxUint64 {
		return strconv.FormatUint(h-1, 10)
	}
	return strconv.FormatUint(h+1, 10)
}

// TestRealDendradWritesThroughTheRelay: deposits signed by the real `dendrad` are accepted by this relay in
// enforce mode, on a miner's route (res) and on the payer's route of C37 (req, signature or token), and the
// same signatures are refused the moment one signed field changes.
func TestRealDendradWritesThroughTheRelay(t *testing.T) {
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
	home := t.TempDir()
	operator := newRealSigner(t, bin, home, "relay-operator")
	payer := newRealSigner(t, bin, home, "relay-payer")
	// The address the relay derives from the key the CLI returned is the keyring's.
	for _, s := range []*realSigner{operator, payer} {
		pub, err := base64.StdEncoding.DecodeString(s.pub)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := addressFromPubkey(pub, defaultHRP); err != nil || got != s.address {
			t.Fatalf("the relay derives %q from the key of %s, the keyring holds %q (err=%v)", got, s.name, s.address, err)
		}
	}

	t.Run("res", func(t *testing.T) { checkOperatorWrites(t, operator, payer) })
	t.Run("req", func(t *testing.T) { checkPayerWrites(t, operator, payer) })
}

func checkOperatorWrites(t *testing.T, operator, payer *realSigner) {
	t.Helper()
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	r.registry = newFakeRegistry(map[string]string{"dm1real": operator.address})
	srv := testServer(t, r)
	cases := []struct {
		key, body         string
		height, acct, seq uint64
	}{
		{"jobR1__dm1real", `{"ct":"00","nonce":"11"}`, 0, 7, 3},
		{"jobR2__dm1real", `{"answer":"<b>&amp;</b> \"quoted\" \u00fc"}`, 1, 4294967296, 99},
		{"jobR3__dm1real", `{"ct":"aa","in_tok":3,"out_tok":9,"kit_version":17}`, 123456, 7, 3},
		{"jobR4__dm1real", `{"ct":"bb"}`, 18446744073709551615, 0, 0},
	}
	accepted := 0
	for _, c := range cases {
		body := []byte(c.body)
		h := operator.sign(t, "res", c.key, body, "dm1real", c.height, c.acct, c.seq)
		// The counter-cases first: a refused deposit records no digest, so the honest one still passes.
		// A signed field changed, the key or the miner changed together with the header that names it: the
		// signature no longer verifies. The key or the header changed alone: the write no longer names the
		// signer's miner, refused before any signature is read. Each by its reason.
		job := strings.SplitN(c.key, "__", 2)[0]
		for _, cc := range []struct {
			name, key, why string
			body           []byte
			headers        map[string]string
		}{
			{"another sequence", c.key, reasonInvalidSignature, body, withHeader(h, "X-Dendra-Seq", strconv.FormatUint(c.seq+1, 10))},
			{"another account", c.key, reasonInvalidSignature, body, withHeader(h, "X-Dendra-Acct", strconv.FormatUint(c.acct+1, 10))},
			{"another height", c.key, reasonInvalidSignature, body, withHeader(h, "X-Dendra-Height", otherHeight(c.height))},
			{"another body", c.key, reasonInvalidSignature, append([]byte(c.body[:len(c.body)-1]), ' ', '}'), h},
			{"another key, same miner", job + "x__dm1real", reasonInvalidSignature, body, h},
			{"another miner in the key and the header", job + "__dm1other", reasonInvalidSignature, body, withHeader(h, "X-Dendra-Miner", "dm1other")},
			{"another miner in the key only", c.key + "x", "KEY_MISMATCH", body, h},
			{"another miner in the header only", c.key, "KEY_MISMATCH", body, withHeader(h, "X-Dendra-Miner", "dm1other")},
		} {
			if code, data, _ := postBody(t, srv.URL, "res/"+cc.key, cc.body, cc.headers); code != http.StatusUnauthorized || whyOf(t, data) != cc.why {
				t.Errorf("%s at height %d: %d %s, want 401 %s", cc.name, c.height, code, data, cc.why)
			}
		}
		code, data, _ := postBody(t, srv.URL, "res/"+c.key, body, h)
		if code != http.StatusOK {
			t.Errorf("the deposit signed by dendrad at height %d: %d %s", c.height, code, data)
			continue
		}
		accepted++
		if code, got, _ := getBody(t, srv.URL, "res/"+c.key, nil); code != http.StatusOK || string(got) != c.body {
			t.Errorf("the stored deposit reads back %d %q, want %q", code, got, c.body)
		}
		if code, data, _ := postBody(t, srv.URL, "res/"+c.key, body, h); code != http.StatusOK || !strings.Contains(string(data), `"held":true`) {
			t.Errorf("the exact replay at height %d: %d %s, want 200 and held", c.height, code, data)
		}
	}
	// signed_ok counts the signatures that verified: each honest deposit and its exact replay, which the
	// anti-replay stage sees only after the signature passed.
	if st := signatureStatsOf(t, r); st["signed_ok"] != float64(2*accepted) || accepted != len(cases) {
		t.Errorf("signed_ok=%v accepted=%d, want %d and %d", st["signed_ok"], accepted, 2*len(cases), len(cases))
	}
	// The same operator, writing for a miner the registry does not know, is refused although its signature
	// verifies. The height is the high-water already reached, so no regression stands in for the reason.
	body := []byte(`{"ct":"cc"}`)
	h := operator.sign(t, "res", "jobR5__dm1foreign", body, "dm1foreign", 18446744073709551615, 7, 3)
	if code, data, _ := postBody(t, srv.URL, "res/jobR5__dm1foreign", body, h); code != http.StatusUnauthorized || whyOf(t, data) != reasonUnknownMiner {
		t.Errorf("a miner the registry does not know: %d %s, want 401 %s", code, data, reasonUnknownMiner)
	}
	// Another key, its own signature valid, writing for a miner the registry gives to the operator.
	h = payer.sign(t, "res", "jobR6__dm1real", body, "dm1real", 5, 12, 0)
	if code, data, _ := postBody(t, srv.URL, "res/jobR6__dm1real", body, h); code != http.StatusUnauthorized || whyOf(t, data) != reasonForeignKey {
		t.Errorf("a key that is not the miner's operator: %d %s, want 401 %s", code, data, reasonForeignKey)
	}
}

func checkPayerWrites(t *testing.T, operator, payer *realSigner) {
	t.Helper()
	// C37: the payer's signature alone, or the token alone, and nothing else.
	c37 := newC37Tables([]string{"dm1honest", "dm1third"})
	reg := newFakeRegistry(map[string]string{"dm1honest": operator.address})
	jobsTable := map[string]string{}
	for jid := range c37.feeds {
		jobsTable[jid] = payer.address
	}
	token := strings.Repeat("t", 32)
	_, srv := accessRelay(t, "enforce", reg, token, func(r *relay) {
		r.cfg.requestPrice = 1000
		r.jobs = newFakeJobs(jobsTable)
		r.jobDocReader = c37.readJob
		r.committeeReader = c37.readCommittee
	})
	body := []byte(`{"client_eph_pk":"aa","nonce":"bb","ct":"p"}`)
	hp := payer.sign(t, "req", "jobPaid1__dm1honest", body, "dm1honest", 10, 12, 0)
	for _, c := range []struct {
		name, path string
		headers    map[string]string
		token      bool
		code       int
		why        string
	}{
		{"payer, another sequence", "req/jobPaid1__dm1honest", withHeader(hp, "X-Dendra-Seq", "1"), false, http.StatusUnauthorized, reasonInvalidSignature},
		{"payer, another account", "req/jobPaid1__dm1honest", withHeader(hp, "X-Dendra-Acct", "13"), false, http.StatusUnauthorized, reasonInvalidSignature},
		{"payer, another height", "req/jobPaid1__dm1honest", withHeader(hp, "X-Dendra-Height", "11"), false, http.StatusUnauthorized, reasonInvalidSignature},
		{"payer, another kind", "res/jobPaid1__dm1honest", hp, false, http.StatusUnauthorized, reasonInvalidSignature},
		{"signed by the payer", "req/jobPaid1__dm1honest", hp, false, http.StatusOK, ""},
		{"payer, the exact replay", "req/jobPaid1__dm1honest", hp, false, http.StatusUnauthorized, "REPLAY"},
		{"token alone", "req/jobPaid2__dm1honest", nil, true, http.StatusOK, ""},
		{"neither", "req/jobPaid3__dm1honest", nil, false, http.StatusUnauthorized, "unsigned"},
		{"signed by the operator", "req/jobPaid3__dm1honest", operator.sign(t, "req", "jobPaid3__dm1honest", body, "dm1honest", 11, 7, 3), false, http.StatusUnauthorized, "FOREIGN_CLIENT"},
		{"underpaid", "req/jobLow__dm1honest", payer.sign(t, "req", "jobLow__dm1honest", body, "dm1honest", 12, 12, 0), false, http.StatusUnauthorized, "UNDERPAID"},
		{"settled job", "req/jobSettled__dm1honest", payer.sign(t, "req", "jobSettled__dm1honest", body, "dm1honest", 13, 12, 0), false, http.StatusUnauthorized, "JOB_NOT_OPEN"},
		{"unassigned miner", "req/jobPaid4__dm1invented", payer.sign(t, "req", "jobPaid4__dm1invented", body, "dm1invented", 14, 12, 0), false, http.StatusUnauthorized, "UNASSIGNED_MINER"},
		// An unknown route takes the token policy: refused before any signature is read, whatever it carries.
		{"unknown route, signed", "req", payer.sign(t, "req", "jobPaid5__dm1honest", body, "dm1honest", 15, 12, 0), false, http.StatusUnauthorized, "token"},
	} {
		h := copyHeaders(c.headers)
		if c.token {
			h["X-Dendra-Token"] = token
		}
		code, data, _ := postBody(t, srv.URL, c.path, body, h)
		bad := code != c.code
		switch {
		case c.why == "token":
			bad = bad || !strings.Contains(string(data), "unauthorized (X-Dendra-Token)")
		case c.why != "":
			bad = bad || whyOf(t, data) != c.why
		}
		if bad {
			t.Errorf("%s: %d %s, want %d %s", c.name, code, data, c.code, c.why)
		}
	}
}

// TestCarrierRefusesASignatureOverTheRawMessage: the only signed form is the amino document that commits to the
// message's digest. A signature over the canonical message itself, or over its digest, is what a key could have
// produced for something else, and authorises no write (needs no dendrad).
func TestCarrierRefusesASignatureOverTheRawMessage(t *testing.T) {
	sk, pub := carrierKeyPair()
	message, honest, err := carrierWrite(sk, pub, "res", "j1__dm1abcdef", []byte(`{"result":"ok"}`), "dm1abcdef", 4242,
		"10", "160", domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	verify := carrierVerifier("10", "160", domainChainID)
	if !verify(pub, message, honest) {
		t.Fatal("the witness: the honest write was refused")
	}
	sum := sha256.Sum256(message)
	for name, signed := range map[string][]byte{"the raw message": message, "its digest": sum[:]} {
		if verify(pub, message, carrierSignDoc(sk, signed)) {
			t.Errorf("a signature over %s was accepted", name)
		}
	}
}
