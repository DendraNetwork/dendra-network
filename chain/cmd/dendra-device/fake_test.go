package main

import (
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A fake network on one loopback server, standing for the public front: network-info, the node's
// REST under /rest, the relay under /relay, and a fake miner behind the relay. The fake chain
// checks what a real node checks of a transaction: it decodes the bytes, recomputes the sign
// bytes for its own chain id, the account number and the sequence, verifies the signature, and
// charges the fee against the gas price. The fake relay checks the signed request the way the real
// relay does, and keeps what it was sent, so a test can look for the prompt in it.

type fakeModel struct {
	id                string
	minFee, pIn, pOut uint64
}

type fakeMiner struct {
	id  string
	sk  *ecdh.PrivateKey
	pub string // hex, as anchored on chain; a test may replace it
}

type fakeAcct struct{ num, seq, bal uint64 }

type fakeJob struct {
	id, creator, model, state string
	fee                       uint64
	committee                 []string
}

// fakeSalt is the salt of the commitments of the fake miners.
const fakeSalt = "5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de"

type fakeCommit struct{ result, answerHash, model, weights string }

type seenTx struct {
	msgs   []sdk.Msg
	raw    []byte
	fee    uint64
	hash   string
	height int
	code   uint64 // the result code of its execution in a block
	log    string
}

// pendingTx is a transaction that passed CheckTx and waits in the mempool for a block.
type pendingTx struct {
	tx   sdk.Tx
	raw  []byte
	addr string
	fee  uint64
	hash string
	seq  uint64 // the sequence it was signed at
	// limit is the timeout height it carries, 0 for none: the chain's ante handler refuses it in any
	// block above (x/auth/ante/basic.go::TxTimeoutHeightDecorator)
	limit uint64
}

// openTruth is what the network itself knows of an open-job transaction it accepted: kept apart
// from the client's journal, so a bench can judge the client against it. Its fate is not stored: it
// is read at the end from the network's own records (f.txs, f.jobs).
type openTruth struct {
	hash, jid, addr string
	seq, limit      uint64
	// closedBefore is the set of jobs the client's journal showed as opened (read under its own
	// proof) at the moment this transaction arrived.
	closedBefore map[string]bool
}

type fakeNet struct {
	t   *testing.T
	mu  sync.Mutex
	srv *httptest.Server

	declaredChain string // what network-info says
	nodeChain     string // what the node serves
	jobModel      string // the model the node gives to every job, instead of the one it was opened with
	minGas        string
	optimistic    bool
	enforced      bool
	models        []fakeModel
	relayPrice    *int64
	committeeK    int // how many members the chain returns
	notReadyPolls int // committee polls that fail before the seed is revealed

	miners  []*fakeMiner
	accts   map[string]*fakeAcct
	jobs    map[string]*fakeJob
	commits map[string]fakeCommit
	results map[string]map[string]any // the answers the fake miners filed at the relay, by key
	txs     map[string]seenTx
	height  int

	// behaviour of the miners
	answerMode  string                                        // "", "wrongkey", "nocommit", "badhash", "othermodel", "garbage", "reflect", "otherwords", "nohash", "padded"
	proof       func(jid string, key, promptNonce []byte) any // the field of the proof; nil is an older miner
	relayRefuse string                                        // a reason: the relay refuses every deposit with 401 and this text
	dropReply   bool                                          // the node processes a broadcast and the answer is lost on the way back
	// a lying node: it relays and includes the transaction but answers the broadcast with a CheckTx
	// refusal (code 5) for the kinds named here, or loses the answer to a settlement every time
	lieAtCheck        func(settle bool) bool
	dropSettleReplies bool
	onAccountRead     func()
	heightFn          func() int             // overrides the height the node reports (a bench's lie)
	opens             []openTruth            // every open-job transaction the network accepted, in order
	snapshotOpened    func() map[string]bool // set by a bench: the jobs the client's journal shows as opened
	// more lies and hazards of the fuzz bench (fuzz_test.go)
	onRequest     func() // called under the lock at every REST request
	ignorePending bool   // CheckTx judges the sequence without the transactions waiting in the mempool
	hideJobs      bool   // job records are answered "not found"
	hideTxs       bool   // transactions are answered "not found"
	seqLie        int64  // added to the sequence the node reports for an account
	sentUdndr     uint64 // fees, and escrows, of the transactions that passed CheckTx
	// the mempool: with blockAfter > 0 a transaction that passes CheckTx waits for a block, which comes
	// after that many more requests to the node (0: the block comes at once); with holdBlocks no block
	// comes until the test calls mine
	blockAfter     int
	holdBlocks     bool
	mempool        []pendingTx
	blockIn        int
	simGas         func(settle bool) uint64 // the gas the node's simulation claims; default 100000
	settleFailsTx  bool                     // the settlement is included and fails in its block
	settleNoEffect bool                     // the settlement is included with code 0 and the job is not paid
	recordFeeDelta uint64                   // the job's recorded escrow is lower than what was sent
	simCalls       map[string]int           // simulations by kind: "open", "settle"
	accepted       int                      // transactions that passed CheckTx
	restPaths      []string                 // every REST path asked, in order

	// observations
	posts         []relayPost
	broadcasts    []seenTx
	paths         []string
	relayPubAsked bool
	polls         int
}

type relayPost struct {
	key     string
	body    []byte
	headers http.Header
}

func newFakeNet(t *testing.T) *fakeNet {
	f := fakeNetwork(t)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func fakeNetwork(t *testing.T) *fakeNet {
	t.Helper()
	f := &fakeNet{t: t, declaredChain: "dendra-fake", nodeChain: "dendra-fake", minGas: "0.0025udndr",
		optimistic: true, enforced: true, committeeK: 1, simCalls: map[string]int{},
		models: []fakeModel{{"fake-model", 1000, 100_000, 200_000}},
		accts:  map[string]*fakeAcct{}, jobs: map[string]*fakeJob{}, commits: map[string]fakeCommit{}, results: map[string]map[string]any{}, txs: map[string]seenTx{}, height: 100}
	price := int64(1000)
	f.relayPrice = &price
	for i := 0; i < 3; i++ {
		sk, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		f.miners = append(f.miners, &fakeMiner{id: fmt.Sprintf("miner%d", i+1), sk: sk, pub: hex.EncodeToString(sk.PublicKey().Bytes())})
	}
	return f
}

func (f *fakeNet) infoURL() string { return f.srv.URL + "/network-info.txt" }

func (f *fakeNet) fund(addr string, amount uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accts[addr] = &fakeAcct{num: uint64(7 + len(f.accts)), seq: 0, bal: amount}
}

func (f *fakeNet) balance(addr string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.accts[addr]; a != nil {
		return a.bal
	}
	return 0
}

func (f *fakeNet) job(id string) *fakeJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j := f.jobs[id]; j != nil {
		c := *j
		return &c
	}
	return nil
}

func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (f *fakeNet) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	p := r.URL.Path
	switch {
	case p == "/network-info.txt":
		fmt.Fprintf(w, "# a network\nCHAIN_ID=%s\nKIT_VERSION=8\nREQUEST_PRICE_UDNDR=1000\nSEEDS=abc@host:26656\n", f.declaredChain)
	case strings.HasPrefix(p, "/relay/"):
		f.serveRelay(w, r, strings.TrimPrefix(p, "/relay"), body)
	case strings.HasPrefix(p, "/rest/"):
		f.serveREST(w, r, strings.TrimPrefix(p, "/rest"), body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeNet) serveREST(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	defer f.tick()
	f.restPaths = append(f.restPaths, p)
	if f.onRequest != nil {
		f.onRequest()
	}
	switch {
	case p == "/cosmos/base/tendermint/v1beta1/node_info":
		jsonOut(w, 200, map[string]any{"default_node_info": map[string]any{"network": f.nodeChain}})
	case p == "/cosmos/base/tendermint/v1beta1/blocks/latest":
		jsonOut(w, 200, map[string]any{"block": map[string]any{"header": map[string]any{"height": strconv.Itoa(f.reportedHeight())}}})
	case p == "/cosmos/base/node/v1beta1/config":
		jsonOut(w, 200, map[string]any{"minimum_gas_price": f.minGas})
	case strings.HasPrefix(p, "/cosmos/auth/v1beta1/account_info/"):
		addr := strings.TrimPrefix(p, "/cosmos/auth/v1beta1/account_info/")
		if f.onAccountRead != nil {
			f.onAccountRead() // under the lock, before the answer: a block may land just before the read
		}
		a := f.accts[addr]
		if a == nil {
			jsonOut(w, 404, map[string]any{"message": "account not found"})
			return
		}
		jsonOut(w, 200, map[string]any{"info": map[string]any{"address": addr, "account_number": strconv.FormatUint(a.num, 10), "sequence": strconv.FormatUint(uint64(max(0, int64(a.seq)+f.seqLie)), 10)}})
	case strings.HasPrefix(p, "/cosmos/bank/v1beta1/balances/"):
		addr := strings.TrimSuffix(strings.TrimPrefix(p, "/cosmos/bank/v1beta1/balances/"), "/by_denom")
		amt := uint64(0)
		if a := f.accts[addr]; a != nil {
			amt = a.bal
		}
		jsonOut(w, 200, map[string]any{"balance": map[string]any{"denom": "udndr", "amount": strconv.FormatUint(amt, 10)}})
	case p == "/dendra/jobs/v1/params":
		mode := "0"
		if f.optimistic {
			mode = "1"
		}
		jsonOut(w, 200, map[string]any{"params": map[string]any{"verification_mode": mode, "enforce_model_registry": f.enforced}})
	case p == "/dendra/modelregistry/v1/current_models":
		var work []any
		for _, m := range f.models {
			work = append(work, map[string]any{"model": map[string]any{"id": m.id, "kind": "MODEL_KIND_TEXT",
				"min_job_fee_udndr": strconv.FormatUint(m.minFee, 10), "price_in_per_mtok_udndr": strconv.FormatUint(m.pIn, 10),
				"price_out_per_mtok_udndr": strconv.FormatUint(m.pOut, 10)}})
		}
		jsonOut(w, 200, map[string]any{"height": "50", "work": work})
	case p == "/dendra/jobs/v1/miner":
		var rows []any
		for _, m := range f.miners {
			rows = append(rows, map[string]any{"miner_id": m.id, "enc_pubkey": m.pub})
		}
		jsonOut(w, 200, map[string]any{"miner": rows, "pagination": map[string]any{"next_key": nil}})
	case strings.HasPrefix(p, "/dendra/jobs/v1/miner/"):
		id := strings.TrimPrefix(p, "/dendra/jobs/v1/miner/")
		for _, m := range f.miners {
			if m.id == id {
				jsonOut(w, 200, map[string]any{"miner": map[string]any{"miner_id": m.id, "enc_pubkey": m.pub}})
				return
			}
		}
		jsonOut(w, 404, map[string]any{"message": "not found"})
	case strings.HasPrefix(p, "/dendra/jobs/v1/assigned_committee/"):
		jid := strings.TrimPrefix(p, "/dendra/jobs/v1/assigned_committee/")
		j := f.jobs[jid]
		f.polls++
		if j == nil || f.polls <= f.notReadyPolls {
			jsonOut(w, 500, map[string]any{"message": "seed not revealed"})
			return
		}
		jsonOut(w, 200, map[string]any{"members": j.committee})
	case strings.HasPrefix(p, "/dendra/jobs/v1/job/"):
		j := f.jobs[strings.TrimPrefix(p, "/dendra/jobs/v1/job/")]
		if j == nil || f.hideJobs {
			jsonOut(w, 404, map[string]any{"message": "not found"})
			return
		}
		jsonOut(w, 200, map[string]any{"job": map[string]any{"job_id": j.id, "client": j.creator, "fee": strconv.FormatUint(j.fee, 10), "state": j.state, "model_id": cmp.Or(f.jobModel, j.model)}})
	case strings.HasPrefix(p, "/dendra/jobs/v1/commit/"):
		c, ok := f.commits[strings.TrimPrefix(p, "/dendra/jobs/v1/commit/")]
		if !ok {
			jsonOut(w, 404, map[string]any{"message": "not found"})
			return
		}
		jsonOut(w, 200, map[string]any{"commit": map[string]any{"result_commit": c.result, "answer_hash": c.answerHash, "model_id": c.model, "weights_hash": c.weights}})
	case p == "/cosmos/tx/v1beta1/simulate" && r.Method == http.MethodPost:
		f.simulate(w, body)
	case p == "/cosmos/tx/v1beta1/txs" && r.Method == http.MethodPost:
		f.broadcast(w, body)
	case strings.HasPrefix(p, "/cosmos/tx/v1beta1/txs/"):
		h := strings.ToUpper(strings.TrimPrefix(p, "/cosmos/tx/v1beta1/txs/"))
		rec, ok := f.txs[h]
		if !ok || f.hideTxs {
			jsonOut(w, 404, map[string]any{"message": "tx not found"})
			return
		}
		jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": h, "code": rec.code, "raw_log": rec.log}})
	default:
		jsonOut(w, 404, map[string]any{"message": "no such route " + p})
	}
}

func decodeTx(raw []byte) (sdk.Tx, error) {
	cfg, err := txConfig()
	if err != nil {
		return nil, err
	}
	return cfg.TxDecoder()(raw)
}

func (f *fakeNet) simulate(w http.ResponseWriter, body []byte) {
	var req struct {
		TxBytes string `json:"tx_bytes"`
	}
	if json.Unmarshal(body, &req) != nil {
		jsonOut(w, 400, map[string]any{"message": "bad body"})
		return
	}
	raw, _ := base64.StdEncoding.DecodeString(req.TxBytes)
	tx, err := decodeTx(raw)
	if err != nil {
		jsonOut(w, 400, map[string]any{"message": err.Error()})
		return
	}
	// A simulation of a settlement fails while the chain would refuse it.
	isSettle := false
	for _, m := range tx.GetMsgs() {
		if s, ok := m.(*jobstypes.MsgSettleSemantic); ok {
			isSettle = true
			if err := f.settleCheck(s); err != nil {
				f.simCalls["settle"]++
				jsonOut(w, 400, map[string]any{"message": err.Error()})
				return
			}
		}
	}
	kind := "open"
	if isSettle {
		kind = "settle"
	}
	f.simCalls[kind]++
	used := uint64(100000)
	if f.simGas != nil {
		used = f.simGas(isSettle)
	}
	jsonOut(w, 200, map[string]any{"gas_info": map[string]any{"gas_used": strconv.FormatUint(used, 10), "gas_wanted": "5000000"}})
}

func (f *fakeNet) settleCheck(s *jobstypes.MsgSettleSemantic) error {
	// As x/jobs/keeper/msg_server_settle_semantic.go: the settlement exists in verification_mode 1
	// only, and pays the primary against its own commit.
	if !f.optimistic {
		return fmt.Errorf("the redundant semantic settlement is retired: settle in verification_mode 1")
	}
	j := f.jobs[s.JobId]
	if j == nil || j.creator != s.Creator || len(j.committee) == 0 {
		return fmt.Errorf("no such job for this payer")
	}
	if _, ok := f.commits[j.id+"__"+j.committee[0]]; !ok {
		return fmt.Errorf("primary commit missing -> optimistic settlement impossible")
	}
	return nil
}

// broadcast is CheckTx and inclusion in one step: a transaction that passes is in the next block.
func (f *fakeNet) broadcast(w http.ResponseWriter, body []byte) {
	var req struct {
		TxBytes string `json:"tx_bytes"`
		Mode    string `json:"mode"`
	}
	if json.Unmarshal(body, &req) != nil || req.Mode != "BROADCAST_MODE_SYNC" {
		jsonOut(w, 400, map[string]any{"message": "bad body"})
		return
	}
	raw, _ := base64.StdEncoding.DecodeString(req.TxBytes)
	sum := sha256.Sum256(raw)
	hash := strings.ToUpper(hex.EncodeToString(sum[:]))
	refuse := func(code int, log string) {
		jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": code, "raw_log": log}})
	}
	tx, err := decodeTx(raw)
	if err != nil {
		refuse(2, "tx parse error: "+err.Error())
		return
	}
	sv := tx.(authsigning.SigVerifiableTx)
	sigs, err := sv.GetSignaturesV2()
	if err != nil || len(sigs) != 1 {
		refuse(4, "expected one signature")
		return
	}
	pub, ok := sigs[0].PubKey.(*secp256k1.PubKey)
	if !ok {
		refuse(4, "unexpected key type")
		return
	}
	single, ok := sigs[0].Data.(*signingtypes.SingleSignatureData)
	if !ok || single.SignMode != signingtypes.SignMode_SIGN_MODE_DIRECT || len(single.Signature) == 0 {
		refuse(4, "signature missing or not direct mode")
		return
	}
	addrS := bech32Of(pub)
	a := f.accts[addrS]
	if a == nil {
		refuse(5, "account does not exist")
		return
	}
	want := a.seq + f.pendingFor(addrS)
	if f.ignorePending {
		want = a.seq
	}
	if sigs[0].Sequence != want {
		refuse(32, fmt.Sprintf("account sequence mismatch, expected %d, got %d", want, sigs[0].Sequence))
		return
	}
	limit := uint64(0)
	if tt, ok := tx.(sdk.TxWithTimeoutHeight); ok {
		limit = tt.GetTimeoutHeight()
	}
	if limit > 0 && uint64(f.height)+1 > limit {
		refuse(30, fmt.Sprintf("tx timeout height: block height: %d, timeout height: %d", f.height+1, limit))
		return
	}
	cfg, _ := txConfig()
	data := authsigning.SignerData{Address: addrS, ChainID: f.nodeChain, AccountNumber: a.num, Sequence: sigs[0].Sequence, PubKey: pub}
	bz, err := authsigning.GetSignBytesAdapter(context.Background(), cfg.SignModeHandler(), signingtypes.SignMode_SIGN_MODE_DIRECT, data, tx)
	if err != nil || !pub.VerifySignature(bz, single.Signature) {
		refuse(4, "signature verification failed; verify correct account sequence and chain-id")
		return
	}
	// the fee: the node's minimum gas price against the gas limit
	fee := uint64(0)
	if c := tx.(sdk.FeeTx).GetFee(); len(c) > 0 {
		fee = c[0].Amount.Uint64()
	}
	gas := tx.(sdk.FeeTx).GetGas()
	if gas < 100000 {
		refuse(11, "out of gas")
		return
	}
	if price := strings.TrimSuffix(f.minGas, "udndr"); price != "" {
		pr, _ := new(big.Rat).SetString(price)
		need := new(big.Rat).Mul(pr, new(big.Rat).SetUint64(gas))
		if new(big.Rat).SetUint64(fee).Cmp(need) < 0 {
			refuse(13, "insufficient fee")
			return
		}
	}
	if a.bal < fee {
		refuse(5, "insufficient funds for fee")
		return
	}
	pending := pendingTx{tx: tx, raw: raw, addr: addrS, fee: fee, hash: hash, seq: sigs[0].Sequence, limit: limit}
	isSettle := f.acceptBroadcast(pending)
	if f.dropReply || (isSettle && f.dropSettleReplies) {
		f.dropReply = false
		http.Error(w, "upstream reset", http.StatusBadGateway)
		return
	}
	if f.lieAtCheck != nil && f.lieAtCheck(isSettle) {
		refuse(5, "insufficient fee")
		return
	}
	jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": 0, "raw_log": ""}})
}

func (f *fakeNet) acceptBroadcast(p pendingTx) bool {
	f.accepted++
	f.mempool = append(f.mempool, p)
	f.sentUdndr += p.fee
	isSettle := false
	for _, m := range p.tx.GetMsgs() {
		switch v := m.(type) {
		case *jobstypes.MsgSettleSemantic:
			isSettle = true
		case *jobstypes.MsgOpenJob:
			f.sentUdndr += v.Fee
			ot := openTruth{hash: p.hash, jid: v.JobId, addr: p.addr, seq: p.seq, limit: p.limit}
			if f.snapshotOpened != nil {
				ot.closedBefore = f.snapshotOpened()
			}
			f.opens = append(f.opens, ot)
		}
	}
	if f.blockAfter > 0 || f.holdBlocks {
		f.blockIn = f.blockAfter
	} else {
		f.mine()
	}

	return isSettle
}

// tick counts the requests made since a transaction entered the mempool and brings the block when
// they have passed.
func (f *fakeNet) tick() {
	if len(f.mempool) == 0 || f.holdBlocks || f.blockAfter == 0 {
		return
	}
	if f.blockIn--; f.blockIn <= 0 {
		f.mine()
	}
}

// mine executes the mempool in one block: each transaction pays its fee and moves its account's
// sequence, then its messages run; a message that fails leaves the fee paid and a code in the record.
func (f *fakeNet) mine() {
	pool := f.mempool
	f.mempool = nil
	f.height++ // one block, empty or not
	for _, pt := range pool {
		a := f.accts[pt.addr]
		if a == nil || a.bal < pt.fee || pt.seq != a.seq { // a wrong sequence at inclusion: dropped
			continue
		}
		if pt.limit > 0 && uint64(f.height) > pt.limit { // past its timeout height: the ante handler refuses it
			continue
		}
		a.bal -= pt.fee
		a.seq++
		rec := seenTx{msgs: pt.tx.GetMsgs(), raw: pt.raw, fee: pt.fee, hash: pt.hash, height: f.height}
		for _, m := range pt.tx.GetMsgs() {
			if code, log := f.execute(a, pt.addr, m); code != 0 {
				rec.code, rec.log = code, log
				break
			}
		}
		f.txs[pt.hash] = rec
		f.broadcasts = append(f.broadcasts, rec)
	}
}

func (f *fakeNet) reportedHeight() int {
	if f.heightFn != nil {
		return f.heightFn()
	}
	return f.height
}

// pass lets n empty blocks go by: the chain's height moves with time, whoever sends a transaction.
func (f *fakeNet) pass(n int) { f.height += n }

// escrowed reports whether the open-job transaction of hash was included and escrowed its job.
func (f *fakeNet) escrowed(hash string) bool {
	rec, ok := f.txs[hash]
	return ok && rec.code == 0
}

// openViolations is the judgement of the network on the client, from what the network itself kept
// (f.opens, f.txs) and nothing the client wrote except the set of jobs it had seen opened when each
// transaction arrived: two openings of one account that both escrowed are allowed only if, when the
// later one arrived, the client had read the earlier one as included. Anything else is two escrows
// for one question, whatever the client believed.
func (f *fakeNet) openViolations() []string {
	var bad []string
	for i, t2 := range f.opens {
		if !f.escrowed(t2.hash) {
			continue
		}
		for _, t1 := range f.opens[:i] {
			if t1.addr == t2.addr && t1.jid != t2.jid && f.escrowed(t1.hash) && !t2.closedBefore[t1.jid] {
				bad = append(bad, fmt.Sprintf("job %s (tx %.8s, seq %d, limit %d) and job %s (tx %.8s, seq %d, limit %d) are both escrowed and the client had not read the first as included when it sent the second",
					t1.jid, t1.hash, t1.seq, t1.limit, t2.jid, t2.hash, t2.seq, t2.limit))
			}
		}
	}
	return bad
}

// pendingSeq is the number of transactions of an account waiting in the mempool: CheckTx judges the
// sequence of a new one after them.
func (f *fakeNet) pendingFor(addr string) uint64 {
	n := uint64(0)
	for _, pt := range f.mempool {
		if pt.addr == addr {
			n++
		}
	}
	return n
}

func (f *fakeNet) execute(a *fakeAcct, addr string, m sdk.Msg) (uint64, string) {
	switch v := m.(type) {
	case *jobstypes.MsgOpenJob:
		if v.Creator != addr || a.bal < v.Fee || f.jobs[v.JobId] != nil {
			return 1, "open-job refused"
		}
		if f.enforced && v.ModelId == "" {
			return 1, "model required"
		}
		a.bal -= v.Fee
		var committee []string
		for i := 0; i < f.committeeK && i < len(f.miners); i++ {
			committee = append(committee, f.miners[i].id)
		}
		recorded := v.Fee - f.recordFeeDelta
		f.jobs[v.JobId] = &fakeJob{id: v.JobId, creator: v.Creator, fee: recorded, model: v.ModelId, state: "open", committee: committee}
	case *jobstypes.MsgSettleSemantic:
		if f.settleFailsTx {
			return 5, "settlement failed in its block"
		}
		if err := f.settleCheck(v); err != nil {
			return 1, err.Error()
		}
		if !f.settleNoEffect {
			f.jobs[v.JobId].state += "+paid"
		}
	}
	return 0, ""
}

func bech32Of(pub *secp256k1.PubKey) string {
	a, _ := bech32.ConvertAndEncode(addrPrefix, pub.Address())
	return a
}

// ---- the relay and the miners behind it

func (f *fakeNet) serveRelay(w http.ResponseWriter, r *http.Request, p string, body []byte) {
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 2)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case p == "/request-price":
		if f.relayPrice == nil {
			jsonOut(w, 200, map[string]any{"request_price_udndr": nil})
			return
		}
		jsonOut(w, 200, map[string]any{"request_price_udndr": *f.relayPrice})
	case parts[0] == "pub":
		f.relayPubAsked = true
		// a hostile relay announces a key of its own
		sk, _ := ecdh.X25519().GenerateKey(rand.Reader)
		jsonOut(w, 200, map[string]any{"pub": hex.EncodeToString(sk.PublicKey().Bytes())})
	case parts[0] == "req" && r.Method == http.MethodPost:
		f.posts = append(f.posts, relayPost{key: parts[1], body: body, headers: r.Header.Clone()})
		if f.relayRefuse != "" {
			http.Error(w, f.relayRefuse, http.StatusUnauthorized)
			return
		}
		if reason := f.checkSignedRequest(parts[1], body, r.Header); reason != "" {
			http.Error(w, reason, http.StatusUnauthorized)
			return
		}
		go f.minerServes(parts[1], body)
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	case parts[0] == "res" && r.Method == http.MethodGet:
		doc, ok := f.results[parts[1]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		jsonOut(w, 200, doc)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeNet) checkSignedRequest(key string, body []byte, h http.Header) string {
	jid, mid, ok := strings.Cut(key, "__")
	if !ok {
		return "BAD_KEY"
	}
	height, _ := strconv.ParseUint(h.Get(hdrHeight), 10, 64)
	if h.Get(hdrMiner) != mid {
		return "KEY_MISMATCH"
	}
	pubRaw, err := base64.StdEncoding.DecodeString(h.Get(hdrPubkey))
	if err != nil || len(pubRaw) != 33 {
		return "MALFORMED"
	}
	sig, err := base64.StdEncoding.DecodeString(h.Get(hdrSig))
	if err != nil || len(sig) != 64 {
		return "MALFORMED"
	}
	acctNum, _ := strconv.ParseUint(h.Get(hdrAcct), 10, 64)
	seq, _ := strconv.ParseUint(h.Get(hdrSeq), 10, 64)
	pub := &secp256k1.PubKey{Key: pubRaw}
	payer := bech32Of(pub)
	digest := sha256.Sum256(canonicalRelayMessage("req", key, body, mid, height))
	doc, err := aminoCarrier(digest[:], payer, account{acctNum, seq})
	if err != nil || !pub.VerifySignature(doc, sig) {
		return "INVALID_SIGNATURE"
	}
	j := f.jobs[jid]
	if j == nil || j.creator != payer {
		return "FOREIGN_CLIENT"
	}
	if j.state != "open" {
		return "JOB_NOT_OPEN"
	}
	if f.relayPrice == nil || j.fee < uint64(*f.relayPrice) {
		return "UNDERPAID"
	}
	for _, m := range j.committee {
		if m == mid {
			return ""
		}
	}
	return "UNASSIGNED_MINER"
}

func (f *fakeNet) minerServes(key string, body []byte) {
	jid, mid, _ := strings.Cut(key, "__")
	f.mu.Lock()
	var m *fakeMiner
	for _, x := range f.miners {
		if x.id == mid {
			m = x
		}
	}
	mode := f.answerMode
	f.mu.Unlock()
	if m == nil {
		return
	}
	var req struct {
		Eph   string `json:"client_eph_pk"`
		Nonce string `json:"nonce"`
		CT    string `json:"ct"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	eph, _ := hex.DecodeString(req.Eph)
	peer, err := ecdh.X25519().NewPublicKey(eph)
	if err != nil {
		return
	}
	shared, err := m.sk.ECDH(peer)
	if err != nil {
		return
	}
	sessionKey := seal.HKDFSHA256Key(shared, []byte(jid))
	nonce, _ := hex.DecodeString(req.Nonce)
	ct, _ := hex.DecodeString(req.CT)
	prompt, err := seal.Open(jid, sessionKey, seal.Sealed{Nonce: nonce, CT: ct})
	if err != nil {
		return // sealed to another key: this miner cannot read it
	}
	answer := "answer from " + mid + " to: " + prompt
	if mode == "padded" {
		frame, _ := pseudonym.Pad([]byte(answer))
		answer = string(frame)
	}
	if mode == "garbage" {
		answer = "\x1b[2Jowned"
	}
	ansKey := sessionKey
	if mode == "wrongkey" {
		ansKey = make([]byte, 32)
	}
	aead, _ := seal.AESGCM(ansKey)
	n := make([]byte, 12)
	rand.Read(n)
	sealedAns := aead.Seal(nil, n, []byte(answer), []byte(jid))
	time.Sleep(20 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[key] = map[string]any{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(sealedAns), "in_tok": 5, "out_tok": 9}
	if mode == "reflect" { // a hostile relay hands the deposited prompt back as the result
		f.results[key] = map[string]any{"nonce": req.Nonce, "ct": req.CT, "in_tok": 5, "out_tok": 9}
	}
	committed := fakeCommit{result: "rc", answerHash: strings.Repeat("a", 64), model: j0(f, jid)}
	if f.proof != nil {
		f.results[key]["proof"] = f.proof(jid, sessionKey, nonce)
		committed.weights = strings.Repeat("4f", 32)
		committed.answerHash = jobstypes.AnswerHash(jid, mid, committed.weights, fakeSalt, []byte(answer))
	}
	switch mode {
	case "otherwords":
		committed.answerHash = jobstypes.AnswerHash(jid, mid, committed.weights, fakeSalt, []byte(answer+"."))
		f.commits[key] = committed
	case "nocommit":
		return
	case "nohash":
		committed.answerHash = ""
		f.commits[key] = committed
	case "badhash":
		f.commits[key] = fakeCommit{result: "r", answerHash: "NOT-A-HASH", model: j0(f, jid)}
	case "othermodel":
		f.commits[key] = fakeCommit{result: "r", answerHash: strings.Repeat("a", 64), model: "another-model"}
	default:
		f.commits[key] = committed
	}
}

func j0(f *fakeNet, jid string) string {
	if j := f.jobs[jid]; j != nil {
		return j.model
	}
	return ""
}

// ---- the device under test

func fastOptions(prompt string) options {
	o := defaultOptions()
	o.Prompt = prompt
	o.MaxCost = 10 * udndrPerDNDR
	o.CommitteeWait, o.AnswerWait, o.CommitWait, o.TxWait = 2*time.Second, 3*time.Second, 2*time.Second, 2*time.Second
	o.Poll = 20 * time.Millisecond
	return o
}

// requests counts the REST requests whose path contains part.
func (f *fakeNet) requests(part string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.restPaths {
		if strings.Contains(p, part) {
			n++
		}
	}
	return n
}

type rig struct {
	f   *fakeNet
	d   *device
	log []string
	dir string
}

// newRig makes a device against a fresh fake network, its account funded with fundDNDR.
func newRig(t *testing.T, fundDNDR uint64, tweak func(*fakeNet)) *rig {
	t.Helper()
	f := newFakeNet(t)
	if tweak != nil {
		tweak(f)
	}
	key, err := keyFromPhrase("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := addressOf(key)
	if fundDNDR > 0 {
		f.fund(addr, fundDNDR*udndrPerDNDR)
	}
	r := &rig{f: f, dir: t.TempDir()}
	f.snapshotOpened = func() map[string]bool { return openedJobs(r) } // the network judges every bench
	hc := newHTTPClient()
	n, err := discover(context.Background(), hc, f.infoURL())
	if err != nil {
		t.Fatal(err)
	}
	r.d = &device{net: n, node: &node{base: n.RESTBase, http: hc}, relay: &relay{base: n.RelayBase, http: hc}, key: key, addr: addr,
		journal: &journal{path: filepath.Join(r.dir, "journal.log"), now: time.Now},
		logf:    func(s string, a ...any) { r.log = append(r.log, fmt.Sprintf(s, a...)) }}
	return r
}

func (r *rig) journalText() string {
	b, _ := os.ReadFile(filepath.Join(r.dir, "journal.log"))
	return string(b)
}
