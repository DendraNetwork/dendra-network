package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/gogoproto/proto"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

type memoryTransport func(http.ResponseWriter, *http.Request)

func (serve memoryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	serve(w, r)
	return w.Result(), nil
}

type resumeCase struct {
	name  string
	ok    bool
	sends int
}

const resumeJobID = "dev0123456789abcdef0123"

func TestResumeSettlement(t *testing.T) {
	for _, test := range []resumeCase{
		{"resume", true, 1},
		{"explicit gas price", true, 1},
		{"old journal", true, 1},
		{"foreign legacy opening", false, 0},
		{"foreign journal owner", false, 0},
		{"missing from journal", false, 0},
		{"already paid", true, 0},
		// The first node reports a payment. An honest retry still settles the verified answer.
		{"reported payment then open escrow", true, 1},
		{"old payment report then open escrow", true, 1},
		{"paid with unchanged settlement sequence", false, 0},
		{"paid without receipt", false, 0},
		{"false paid", false, 0},
		{"wrong payer", false, 0},
		{"wrong fee", false, 0},
		{"wrong chain", false, 0},
		{"wrong model", false, 0},
		{"missing job", false, 0},
		{"unverified", false, 0},
		{"stale sequence", false, 0},
		{"spent budget", false, 0},
		{"identical retry after a failed broadcast", true, 2},
		{"unknown settlement", false, 0},
		{"sequence proof", true, 1},
		{"sequence proof uses the attempt sequence", true, 1},
		{"sequence proof same hash", false, 0},
		{"sequence proof forged signature", false, 0},
		// The other transaction consumed the sequence, so this opening owes no fee for the replaced attempt.
		{"sequence proof spent budget", false, 0},
		{"sequence proof job paid during lookup", false, 0},
		{"malformed fee", false, 0},
		{"missing sequence", false, 0},
		{"missing account number", false, 0},
		{"torn journal", false, 0},
		{"false open", false, 0},
		{"unconfirmed payment", false, 1},
		{"prior failure", true, 1},
		{"held at same sequence", true, 1},
		{"earlier fees exhaust budget", false, 0},
		{"earlier success", false, 0},
		{"receipt without payment", false, 1},
		{"payment without advance", false, 1},
		{"unreadable final account", false, 1},
		{"sequence moved before signature", false, 0},
		{"opening failed", false, 0},
		{"settlement failed", false, 1},
		{"refunded", false, 0},
	} {
		t.Run(test.name, func(t *testing.T) { checkResume(t, test) })
	}
}

type resumeNode struct {
	t                                   *testing.T
	tc, addr, hash, proofHash, sentHash string
	key                                 *secp256k1.PrivKey
	proofRaw, legacyRaw, dropped        []byte
	sends, reads, accounts, seq         int
	paid, reported, searched            bool
}

func newResumeNode(t *testing.T, c *cli, tc string) *resumeNode {
	t.Helper()
	jid := resumeJobID
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := writeKeyFile(filepath.Join(c.home, "key.json"), key, goodPass)
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("A", 64)
	history := "opening escrow_udndr=1000 model=text chain=dendra-local max_udndr=2000\nopen-signed tx=" + hash + " seq=0 fee_udndr=500 limit=500\nopened fee_udndr=1000\nverified miner1\n"
	owner := addr
	if tc == "foreign journal owner" {
		owner = bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey))
	}
	var legacyRaw []byte
	if tc == "old journal" || tc == "foreign legacy opening" {
		signer := key
		if tc == "foreign legacy opening" {
			signer = secp256k1.GenPrivKey()
		}
		pub := signer.PubKey().(*secp256k1.PubKey)
		legacyRaw, err = buildTx([]sdk.Msg{openJobMsg(bech32Of(pub), jid, 1000, "text")}, 100000,
			sdk.NewCoins(sdk.NewInt64Coin("udndr", 500)), pub, signer, "dendra-local", account{Number: 7}, 500)
		if err != nil {
			t.Fatal(err)
		}
		history = strings.Replace(history, hash, fmt.Sprintf("%X", sha256.Sum256(legacyRaw)), 1)
		hash = fmt.Sprintf("%X", sha256.Sum256(legacyRaw))
	} else {
		history = strings.Replace(history, "opening ", "opening client="+owner+" ", 1)
	}
	var proofRaw []byte
	var proofHash string
	if strings.HasPrefix(tc, "sequence proof") {
		sign := func(msg sdk.Msg) []byte {
			t.Helper()
			raw, err := buildTx([]sdk.Msg{msg}, 160000, sdk.NewCoins(sdk.NewInt64Coin("udndr", 160)), key.PubKey().(*secp256k1.PubKey), key, "dendra-local", account{Number: 7, Sequence: 1}, 0)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		pending := sign(settleMsg(addr, jid, 1000, settleThresholdBps))
		proofRaw = sign(openJobMsg(addr, "other", 1000, "text"))
		switch tc {
		case "sequence proof same hash":
			proofRaw = pending
		case "sequence proof forged signature":
			var tx txtypes.TxRaw
			if err := proto.Unmarshal(proofRaw, &tx); err != nil {
				t.Fatal(err)
			}
			tx.Signatures[0][0] ^= 1
			proofRaw, err = proto.Marshal(&tx)
			if err != nil {
				t.Fatal(err)
			}
		case "sequence proof spent budget":
			history = strings.Replace(history, "max_udndr=2000", "max_udndr=1819", 1)
		}
		proofHash = fmt.Sprintf("%X", sha256.Sum256(proofRaw))
		history += fmt.Sprintf("settle-signed tx=%x seq=1 fee_udndr=160 limit=0\n", sha256.Sum256(pending))
	}

	writeResumeHistory(t, c.home, tc, history)
	reported := tc == "reported payment then open escrow"
	paid := reported || tc == "already paid" || tc == "paid with unchanged settlement sequence" || tc == "paid without receipt"
	seq := 1
	if tc == "stale sequence" {
		seq = 0
	}
	if reported || proofHash != "" || tc == "unknown settlement" || tc == "already paid" || tc == "prior failure" || tc == "earlier success" || tc == "earlier fees exhaust budget" {
		seq = 2
	}
	if tc == "sequence proof uses the attempt sequence" {
		seq = 3
	}

	return &resumeNode{t: t, tc: tc, key: key, addr: addr, hash: hash, proofHash: proofHash, legacyRaw: legacyRaw, proofRaw: proofRaw, seq: seq, reported: reported, paid: paid}
}

func writeResumeHistory(t *testing.T, home, tc, history string) {
	t.Helper()
	jid := resumeJobID
	switch tc {
	case "reported payment then open escrow", "old payment report then open escrow", "already paid", "paid with unchanged settlement sequence", "prior failure", "earlier success", "earlier fees exhaust budget":
		history += "settle-signed tx=" + strings.Repeat("C", 64) + " seq=1 fee_udndr=160 limit=0\n"
		if tc == "earlier fees exhaust budget" {
			history = strings.Replace(history, "max_udndr=2000", "max_udndr=1661", 1)
		}
	case "old journal":
		history = strings.Replace(history, "verified miner1", "settle-pending settlement not sent", 1)
	case "unverified":
		history = strings.Replace(history, "verified miner1", "delivered miner1", 1)
	case "spent budget":
		history = strings.Replace(history, "2000", "1501", 1)
	case "identical retry after a failed broadcast":
		history = strings.Replace(history, "max_udndr=2000", "max_udndr=1819", 1)
	case "wrong chain":
		history = strings.Replace(history, "dendra-local", "other-chain", 1)
	case "malformed fee":
		history = strings.Replace(history, "fee_udndr=500", "fee_udndr=?", 1)
	case "missing sequence":
		history = strings.Replace(history, " seq=0", "", 1)
	case "unknown settlement", "held at same sequence":
		history += "settle-signed tx=" + strings.Repeat("B", 64) + " seq=1 fee_udndr=1 limit=0\n"
	case "false open":
		history += "settled the chain's record of the job says it is paid\n"
	}
	if tc == "old payment report then open escrow" {
		history += "settled payment confirmed\n"
	}
	log := ""
	for _, line := range strings.Split(strings.TrimSpace(history), "\n") {
		log += "2026-01-01T00:00:00Z " + jid + " " + line + "\n"
	}
	if tc == "missing from journal" {
		log = strings.ReplaceAll(log, jid, "dev11111111111111111111")
	}
	if tc == "torn journal" {
		log += "2026-01-01T00:00:00Z " + jid + " settle-pending partial"
	}
	if err := os.WriteFile(filepath.Join(home, "journal.log"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
}

func (node *resumeNode) serve(w http.ResponseWriter, r *http.Request) {
	t, tc, addr, jid := node.t, node.tc, node.addr, resumeJobID
	hash, legacyRaw, proofHash, proofRaw, key := node.hash, node.legacyRaw, node.proofHash, node.proofRaw, node.key
	var reply any
	switch p := r.URL.Path; {
	case p == "/network-info.txt":
		fmt.Fprintln(w, "CHAIN_ID=dendra-local")
		return
	case strings.HasSuffix(p, "/node_info"):
		reply = map[string]any{"default_node_info": map[string]string{"network": "dendra-local"}}
	case strings.Contains(p, "/account_info/"):
		node.accounts++
		if tc == "unreadable final account" && node.sends > 0 {
			http.Error(w, "unreadable", 500)
			return
		}
		if tc == "sequence moved before signature" && node.accounts == 2 {
			node.seq++
		}
		info := map[string]any{"address": addr, "account_number": "7", "sequence": node.seq}
		if tc == "missing account number" {
			delete(info, "account_number")
		}
		reply = map[string]any{"info": info}
	case strings.Contains(p, "/job/"):
		node.reads++
		if tc == "missing job" {
			http.NotFound(w, r)
			return
		}
		payer, fee, model, state := addr, 1000, "text", "open"
		if node.paid || tc == "false paid" && node.reads == 1 {
			state = "open+paid"
		}
		if tc == "wrong payer" {
			payer = "other"
		}
		if tc == "wrong fee" {
			fee++
		}
		if tc == "refunded" {
			state = "open+expired+refunded"
		}
		if tc == "wrong model" {
			model = "other"
		}
		reply = map[string]any{"job": map[string]any{"job_id": jid, "client": payer, "fee": fee, "state": state, "model_id": model}}
	case len(legacyRaw) > 0 && strings.HasSuffix(p, "/blocks/20"):
		reply = map[string]any{"block": map[string]any{"header": map[string]string{"height": "20"}, "data": map[string]any{"txs": [][]byte{legacyRaw}}}}
	case strings.HasSuffix(p, "/config"):
		if tc == "explicit gas price" {
			http.Error(w, "no node price", 500)
			return
		}
		reply = map[string]string{"minimum_gas_price": "0.001udndr"}
	case strings.HasSuffix(p, "/simulate"):
		reply = map[string]any{"gas_info": map[string]string{"gas_used": "100000"}}
	case proofHash != "" && strings.HasSuffix(p, "/txs") && r.Method == "GET":
		node.searched = true
		if tc == "sequence proof job paid during lookup" {
			node.paid = true
		}
		if got := r.URL.Query().Get("query"); got != fmt.Sprintf("tx.acc_seq='%s/1'", addr) {
			t.Fatalf("wrong sequence query: %s", got)
		}
		reply = map[string]any{"total": "1", "tx_responses": []any{map[string]any{"txhash": proofHash, "code": 0, "height": "30"}}}
	case node.searched && strings.EqualFold(filepath.Base(p), proofHash):
		signer := map[string]any{"public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": key.PubKey().Bytes()}, "sequence": "1"}
		reply = map[string]any{
			"tx_response": map[string]any{"txhash": proofHash, "code": 0, "height": "30"},
			"tx":          map[string]any{"auth_info": map[string]any{"signer_infos": []any{signer}}},
		}
	case node.searched && strings.HasSuffix(p, "/cosmos/base/tendermint/v1beta1/blocks/30"):
		reply = map[string]any{"block": map[string]any{"header": map[string]string{"height": "30"}, "data": map[string]any{"txs": [][]byte{proofRaw}}}}
	case strings.HasSuffix(p, "/txs") && r.Method == "POST":

		node.broadcast(w, r)
		return
	case strings.HasSuffix(p, "/"+strings.Repeat("C", 64)) && !node.reported && strings.Contains(tc, "then open escrow"):
		http.NotFound(w, r)
		return
	case strings.HasSuffix(p, "/"+strings.Repeat("C", 64)) || strings.HasSuffix(p, "/"+hash) || node.sentHash != "" && strings.HasSuffix(p, "/"+node.sentHash):
		if tc == "unconfirmed payment" && node.sentHash != "" {
			http.Error(w, "unreadable", 500)
			return
		}
		code := 0
		if (tc == "prior failure" || tc == "earlier fees exhaust budget") && strings.HasSuffix(p, strings.Repeat("C", 64)) || tc == "opening failed" && strings.HasSuffix(p, hash) || tc == "settlement failed" && strings.HasSuffix(p, node.sentHash) && node.sentHash != "" {
			code = 5
		}
		reply = map[string]any{"tx_response": map[string]any{"txhash": filepath.Base(p), "code": code, "height": "20"}}
	default:
		http.NotFound(w, r)
		return
	}
	jsonOut(w, 200, reply)
}

func (node *resumeNode) broadcast(w http.ResponseWriter, r *http.Request) {
	t, tc, addr, jid := node.t, node.tc, node.addr, resumeJobID
	node.sends++
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(body["tx_bytes"])
	if err != nil {
		t.Fatal(err)
	}
	if tc == "identical retry after a failed broadcast" {
		if node.sends == 1 {
			node.dropped = raw
			http.Error(w, "broadcast failed", http.StatusBadGateway)
			return
		}
		if !bytes.Equal(raw, node.dropped) {
			t.Fatal("retry changed the signed transaction")
		}
	}
	tx, err := decodeTx(raw)
	if err != nil || len(tx.GetMsgs()) != 1 {
		t.Fatal("invalid settlement transaction")
	}
	msg, ok := tx.GetMsgs()[0].(*jobstypes.MsgSettleSemantic)
	if !ok || msg.Creator != addr || msg.JobId != jid || msg.Reward != 1000 {
		t.Fatal("signed the wrong settlement")
	}
	node.sentHash = fmt.Sprintf("%X", sha256.Sum256(raw))
	node.paid = tc != "receipt without payment"
	if tc != "payment without advance" {
		node.seq++
	}

	jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": node.sentHash, "code": 0}})
}

func checkResume(t *testing.T, test resumeCase) {
	t.Helper()
	tc, jid := test.name, resumeJobID
	c := newCLI(t)
	node := newResumeNode(t, c, tc)
	hc := &http.Client{Transport: memoryTransport(node.serve)}
	var stdout, stderr bytes.Buffer
	e := &env{configDir: c.configDir, stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr, now: time.Now, httpClient: hc}
	args := append([]string{"settle"}, c.common()...)
	if tc == "explicit gas price" {
		args = append(args, "--gas-price", "0.001udndr")
	}
	args = append(args, "--info-url", "http://127.0.0.1/network-info.txt", jid)
	code := run(args, e)
	if node.reported {
		if code != 0 || node.sends != 0 {
			t.Fatalf("reported payment: status %d, sends %d: %s", code, node.sends, &stderr)
		}
		log, err := os.ReadFile(filepath.Join(c.home, "journal.log"))
		if err != nil || !strings.Contains(string(log), "payment reported by the node") || strings.Contains(string(log), "payment confirmed") {
			t.Errorf("payment evidence: %s, %v", log, err)
		}
		node.reported, node.paid, node.seq = false, false, 1
		code = run(args, e)
	}
	if tc == "identical retry after a failed broadcast" {
		journal, err := os.ReadFile(filepath.Join(c.home, "journal.log"))
		entry := fmt.Sprintf("settle-signed tx=%X seq=1 fee_udndr=160 ", sha256.Sum256(node.dropped))
		if err != nil || code == 0 || node.sends != 1 || !bytes.Contains(journal, []byte(entry)) {
			t.Fatalf("expected a journaled attempt and a failed broadcast, got status %d and %d sends: %s", code, node.sends, &stderr)
		}
		stderr.Reset()
		code = run(args, e)
	}

	checkResumeOutput(t, test, node, c, code, stdout.String(), stderr.String())
	if test.ok && (run(args, e) != 0 || node.sends != test.sends) {
		t.Fatalf("repeat sent or failed: %s", &stderr)
	}
	if test.ok {
		log, err := os.ReadFile(filepath.Join(c.home, "journal.log"))
		if err != nil || strings.Count(string(log), " settled ") != 1 {
			t.Fatal("confirmed settlement was not recorded exactly once")
		}
	}
}

func checkResumeOutput(t *testing.T, test resumeCase, node *resumeNode, c *cli, code int, stdout, stderr string) {
	t.Helper()
	tc, jid := test.name, resumeJobID
	if tc == "unreadable final account" && !strings.Contains(stderr, "500") {
		t.Fatal("the failed account read was reported as an unchanged sequence")
	}
	if tc == "paid with unchanged settlement sequence" {
		log, err := os.ReadFile(filepath.Join(c.home, "journal.log"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(log), " settled ") {
			t.Fatal("payment was recorded at an unchanged settlement sequence")
		}
	}
	if tc == "wrong model" && (!strings.Contains(stderr, `"other"`) || !strings.Contains(stderr, `"text"`) || !strings.Contains(stderr, "nothing sent")) {
		t.Fatalf("the refusal did not identify the model mismatch and action: %s", stderr)
	}
	if tc == "unreadable final account" && (!strings.Contains(stderr, node.sentHash) || !strings.Contains(stderr, "settle "+jid)) {
		t.Fatalf("the receipt could not be checked; expected the transaction hash and next command: %s", stderr)
	}
	if (code == 0) != test.ok || node.sends != test.sends {
		t.Fatalf("status %d sends %d: %s", code, node.sends, stderr)
	}
	if node.proofHash != "" && !node.searched {
		t.Fatal("the sequence proof was not checked")
	}
	wantError := map[string]string{
		"sequence proof same hash":              "receipt is unresolved",
		"sequence proof forged signature":       "signature is invalid for this account",
		"sequence proof job paid during lookup": "the escrow is no longer open",
		"sequence proof spent budget":           "is left",
	}[tc]
	if wantError != "" && !strings.Contains(stderr, wantError) {
		t.Fatalf("want %q, got %s", wantError, stderr)
	}
	if tc == "resume" || tc == "already paid" {
		action := "sent settlement"
		if tc == "already paid" {
			action = "nothing sent"
		}
		line := stdout
		if !strings.Contains(line, "node reports") || !strings.Contains(line, "settlement block bytes were not checked") || strings.Contains(line, "no further action needed") {
			t.Fatalf("expected the source and limit of the payment confirmation, got %q", line)
		}
		if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 || !strings.Contains(line, "open+paid") || !strings.Contains(line, action) {
			t.Fatalf("expected one line with the record and action, got %q", line)
		}
	}
	if tc == "receipt without payment" && (!strings.Contains(stderr, "open") || !strings.Contains(stderr, "paid") || !strings.Contains(stderr, "settle ")) {
		t.Fatalf("expected the state read, expected payment and retry command, got %q", stderr)
	}
}

func TestSettlementFeeLimitReservesTheLargestFeePerSequence(t *testing.T) {
	h := settlementHistory{left: 500, attempts: []signedEntry{
		{seq: 1, fee: 100}, {seq: 1, fee: 200}, {seq: 1, fee: 150},
		{seq: 2, fee: 140}, {seq: 3, fee: 160},
	}}
	// A replacement at sequence 3 can use all 160 remaining udndr.
	if limit, err := h.feeLimit(3); err != nil || limit != 160 {
		t.Fatalf("want 160 udndr at sequence 3, got %d: %v", limit, err)
	}
	h.left--
	if _, err := h.feeLimit(3); err == nil {
		t.Fatal("accepted signed fees one udndr above the budget")
	}
}

func TestQuestionBudgetCap(t *testing.T) {
	if amt, err := parseDNDR("4611686018427.387904"); err != nil || amt != 1<<62 {
		t.Fatal("the cap was refused")
	}
	if _, err := parseDNDR("4611686018427.387905"); err == nil {
		t.Fatal("an amount above the cap passed")
	}
}

func TestVerifiedAnswerSurvivesProcessExit(t *testing.T) {
	// RFC 7748, Alice's X25519 scalar.
	raw, err := hex.DecodeString("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	if err != nil {
		t.Fatal(err)
	}
	sk, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	price := int64(1000)
	f := &fakeNet{t: t, declaredChain: "dendra-fake", nodeChain: "dendra-fake", minGas: "0.001udndr", optimistic: true, enforced: true,
		committeeK: 1, models: []fakeModel{{"text", 1000, 100, 200}}, miners: []*fakeMiner{{"miner1", sk, hex.EncodeToString(sk.PublicKey().Bytes())}}, relayPrice: &price,
		accts: map[string]*fakeAcct{}, jobs: map[string]*fakeJob{}, commits: map[string]fakeCommit{}, results: map[string]map[string]any{}, txs: map[string]seenTx{}, simCalls: map[string]int{}, height: 100}
	f.fund(pinned12Addr, udndrPerDNDR*10)
	c := newCLI(t)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeKeyFile(filepath.Join(c.home, "key.json"), key, goodPass); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	sims := 0
	jp := filepath.Join(c.home, "journal.log")
	crash := errors.New("fixture process exit")
	hc := &http.Client{Transport: memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			r.Body = http.NoBody
		}
		if strings.HasSuffix(r.URL.Path, "/simulate") {
			sims++
			if sims == 2 {
				panic(crash)
			}
		}
		f.serve(w, r)
	})}
	e := &env{configDir: c.configDir, stdin: strings.NewReader("fixture question"), stdout: &output, stderr: &output, httpClient: hc, now: time.Now}
	common := append(c.common(), "--info-url", "http://127.0.0.1/network-info.txt")
	func() {
		defer func() {
			if r := recover(); r != crash {
				t.Fatalf("ask did not stop at settlement simulation: %v, %s", r, &output)
			}
		}()
		run(append([]string{"ask", "--max-dndr", "1"}, common...), e)
	}()
	log, err := os.ReadFile(jp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), " verified miner1\n") || strings.Contains(string(log), " settle-signed ") || len(f.opens) != 1 {
		t.Fatal("the verified answer was not recorded before signing")
	}
	if !strings.Contains(string(log), "client="+pinned12Addr) {
		t.Fatal("the opening does not name its signer in the journal")
	}
	jid := f.opens[0].jid
	if code := run(append(append([]string{"settle"}, common...), jid), e); code != 0 || !strings.Contains(f.jobs[jid].state, "+paid") || len(f.broadcasts) != 2 {
		t.Fatalf("resume failed: %s", &output)
	}
}

func TestSettlementJournalRequiresCompleteEvidence(t *testing.T) {
	const jid = "dev0123456789abcdef0123"
	opening := "opening escrow_udndr=1 model=text chain=dendra-local max_udndr=200"
	signed := "open-signed tx=" + strings.Repeat("A", 64) + " seq=0 fee_udndr=1"
	opened := "opened fee_udndr=1"
	for name, steps := range map[string][]string{
		"empty confirmation":          {opening, signed, opened, "verified "},
		"verification before opening": {"verified miner1", opening, signed, opened},
		"unsigned verification":       {opening, opened, "verified miner1", signed},
		"premature signature":         {opening, signed, strings.Replace(signed, "open-signed", "settle-signed", 1)},
		"duplicate budget":            {opening + " max_udndr=201", signed},
		"duplicate opening":           {opening, signed, opening},
		"duplicate signature":         {opening, signed, signed},
		"missing budget":              {"opening escrow_udndr=1 model=text chain=dendra-local", signed},
		"missing model":               {"opening escrow_udndr=1 chain=dendra-local max_udndr=200", signed},
		"missing chain":               {"opening escrow_udndr=1 model=text max_udndr=200", signed},
		"above cap":                   {strings.Replace(opening, "200", "4611686018427387905", 1), signed},
		"empty escrow":                {strings.Replace(opening, "escrow_udndr=1", "escrow_udndr=0", 1), signed},
		"escrow over budget":          {strings.Replace(opening, "escrow_udndr=1", "escrow_udndr=201", 1), signed},
		"fees over budget":            {opening, strings.Replace(signed, "fee_udndr=1", "fee_udndr=201", 1)},
		"missing signature":           {opening},
		"missing hash":                {opening, "open-signed seq=0 fee_udndr=1"},
		// A payment report needs a signed settlement before it can affect recovery.
		"payment report without attempt": {opening, signed, opened, "settled " + reportedPayment},
	} {
		t.Run(name, func(t *testing.T) {
			j := journal{path: filepath.Join(t.TempDir(), "journal.log"), now: time.Now}
			for _, step := range steps {
				stage, detail, _ := strings.Cut(step, " ")
				if err := j.note(jid, stage, detail); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := j.settlement(jid); err == nil {
				t.Fatal("incomplete or conflicting journal evidence passed")
			}
		})
	}
}
