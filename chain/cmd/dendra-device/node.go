package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The chain, read and written over the node's REST. Every answer is parsed as JSON with the type
// each field must have: a field of another type is an unreadable answer, never a zero. A read that
// cannot be done is an error the caller sees; the caller never turns it into a default.

const (
	maxRESTBody = 8 << 20
	jobsPath    = "/dendra/jobs/v1/"
	modelsPath  = "/dendra/modelregistry/v1/current_models"
	denom       = "udndr"
)

var (
	reAddress = regexp.MustCompile(`^[a-z]{1,20}1[02-9ac-hj-np-z]{38,90}$`)
	reTxHash  = regexp.MustCompile(`^[A-Fa-f0-9]{64}$`)
)

// newHTTPClient is the client of every call: a timeout, no redirect (an address the network named
// is the address to ask, and a redirect to another scheme or host is how a downgrade happens).
func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// node is the REST of one node.
type node struct {
	base string
	http *http.Client
}

// get reads one JSON document. A 404 is errNotFound, which the callers that wait for a transaction
// or a record tell apart from a failed read.
var errNotFound = errors.New("not found")
var errNodeUnavailable = errors.New("node unavailable")

func (n *node) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.base+path, nil)
	if err != nil {
		return err
	}
	return n.do(req, out)
}

func (n *node) post(ctx context.Context, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return n.do(req, out)
}

func (n *node) do(req *http.Request, out any) error {
	resp, err := n.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errNodeUnavailable, err)
	}
	defer resp.Body.Close()
	_, hash, found := strings.Cut(req.URL.Path, "/cosmos/tx/v1beta1/txs/")
	byHash := req.Method == http.MethodGet && found && reTxHash.MatchString(hash)
	if resp.StatusCode >= 500 && resp.StatusCode <= 599 ||
		byHash && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) {
		return fmt.Errorf("%w: %s answered %d", errNodeUnavailable, req.URL.Path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRESTBody+1))
	if err != nil {
		return fmt.Errorf("%w: %w", errNodeUnavailable, err)
	}
	if len(body) > maxRESTBody {
		return fmt.Errorf("%s answered more than %d bytes", req.URL.Path, maxRESTBody)
	}
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	// A transaction refused at CheckTx answers 200 with a code; anything else non-2xx is a failed read.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered %d", req.URL.Path, resp.StatusCode)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(out); err != nil {
		if byHash && strings.HasPrefix(http.DetectContentType(body), "text/html") {
			return fmt.Errorf("%w: %s answered with an HTML page", errNodeUnavailable, req.URL.Path)
		}
		return fmt.Errorf("%s: the answer is not the document expected", req.URL.Path)
	}
	return nil
}

// uintString reads a uint64 the way protobuf JSON writes it: a decimal string (a bare number is
// accepted too). Anything else, a sign, a fraction, an overflow, is an error.
type uintString uint64

func (u *uintString) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return errors.New("a whole number is missing")
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return fmt.Errorf("%q is not a whole number", s)
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*u = uintString(v)
	return nil
}

// toInt64 converts without wrapping: a value past the largest int64 is refused, never read as negative.
func toInt64(v uint64) (int64, bool) {
	if v > math.MaxInt64 {
		return 0, false
	}
	return int64(v), true
}

// chainIDOf is the chain id the node serves.
func (n *node) chainID(ctx context.Context) (string, error) {
	var doc struct {
		Info struct {
			Network string `json:"network"`
		} `json:"default_node_info"`
	}
	if err := n.get(ctx, "/cosmos/base/tendermint/v1beta1/node_info", &doc); err != nil {
		return "", fmt.Errorf("the node's chain id could not be read: %w", err)
	}
	if !reChainID.MatchString(doc.Info.Network) {
		return "", errors.New("the node declares no usable chain id")
	}
	return doc.Info.Network, nil
}

// height is the height of the latest block.
func (n *node) height(ctx context.Context) (uint64, error) {
	var doc struct {
		Block struct {
			Header struct {
				Height uintString `json:"height"`
			} `json:"header"`
		} `json:"block"`
	}
	if err := n.get(ctx, "/cosmos/base/tendermint/v1beta1/blocks/latest", &doc); err != nil {
		return 0, fmt.Errorf("the chain height could not be read: %w", err)
	}
	if doc.Block.Header.Height == 0 {
		return 0, errors.New("the chain reports no block yet")
	}
	return uint64(doc.Block.Header.Height), nil
}

// minGasPrice is the minimum gas price the node accepts, "" when it declares none.
func (n *node) minGasPrice(ctx context.Context) (string, error) {
	var doc struct {
		Price *string `json:"minimum_gas_price"`
	}
	if err := n.get(ctx, "/cosmos/base/node/v1beta1/config", &doc); err != nil {
		return "", fmt.Errorf("the node's minimum gas price could not be read: %w", err)
	}
	if doc.Price == nil {
		return "", errors.New("the node does not state its minimum gas price")
	}
	// DecCoins: "0.0025udndr" or "0.0025udndr,0.1other"; the udndr entry is the one that counts.
	for _, c := range strings.Split(*doc.Price, ",") {
		c = strings.TrimSpace(c)
		if strings.HasSuffix(c, denom) {
			return c, nil
		}
	}
	return "", nil
}

// account is the number and the sequence an account signs with.
type account struct {
	Number   uint64
	Sequence uint64
}

// account reads the account of an address. An address the chain does not know has never received
// anything: errNotFound, which the caller turns into "fund this address".
func (n *node) account(ctx context.Context, addr string) (account, error) {
	if !reAddress.MatchString(addr) {
		return account{}, errors.New("the address is not well formed")
	}
	var doc struct {
		Info struct {
			Address string      `json:"address"`
			Number  *uintString `json:"account_number"`
			Seq     *uintString `json:"sequence"`
		} `json:"info"`
	}
	if err := n.get(ctx, "/cosmos/auth/v1beta1/account_info/"+addr, &doc); err != nil {
		return account{}, err
	}
	if doc.Info.Address != addr {
		return account{}, errors.New("the node answered for another account")
	}
	if doc.Info.Number == nil || doc.Info.Seq == nil {
		return account{}, errors.New("the node omitted the account number or sequence")
	}
	return account{uint64(*doc.Info.Number), uint64(*doc.Info.Seq)}, nil
}

// balance is the udndr balance of an address; an absent amount or another denomination is an
// error, never a zero.
func (n *node) balance(ctx context.Context, addr string) (uint64, error) {
	if !reAddress.MatchString(addr) {
		return 0, errors.New("the address is not well formed")
	}
	var doc struct {
		Balance struct {
			Denom  string     `json:"denom"`
			Amount uintString `json:"amount"`
		} `json:"balance"`
	}
	if err := n.get(ctx, "/cosmos/bank/v1beta1/balances/"+addr+"/by_denom?denom="+denom, &doc); err != nil {
		return 0, fmt.Errorf("the balance could not be read: %w", err)
	}
	if doc.Balance.Denom != denom {
		return 0, errors.New("the balance read is not in " + denom)
	}
	return uint64(doc.Balance.Amount), nil
}

// jobsParams are the two jobs parameters the client reads.
type jobsParams struct {
	Optimistic bool // verification_mode 1: only the primary answers and commits
	Enforced   bool // enforce_model_registry
}

func (n *node) jobsParams(ctx context.Context) (jobsParams, error) {
	var doc struct {
		Params struct {
			Mode     json.RawMessage `json:"verification_mode"`
			Enforced *bool           `json:"enforce_model_registry"`
		} `json:"params"`
	}
	if err := n.get(ctx, jobsPath+"params", &doc); err != nil {
		return jobsParams{}, fmt.Errorf("the jobs parameters could not be read: %w", err)
	}
	// proto3 omits a zero: an absent mode is mode 0, an absent flag is false. A mode that is
	// present must be 0 or 1.
	out := jobsParams{}
	if len(doc.Params.Mode) > 0 {
		switch strings.Trim(string(doc.Params.Mode), `"`) {
		case "0":
		case "1":
			out.Optimistic = true
		default:
			return jobsParams{}, errors.New("the verification mode is neither 0 nor 1")
		}
	}
	out.Enforced = doc.Params.Enforced != nil && *doc.Params.Enforced
	return out, nil
}

// workModel is a text model in force with its three prices.
type workModel struct {
	ID       string
	MinFee   int64
	PriceIn  int64
	PriceOut int64
}

// workModels reads the text models in force. A model whose three prices are not all above zero is
// not priced and is left out: zero is not a price.
func (n *node) workModels(ctx context.Context) ([]workModel, error) {
	var doc struct {
		Height json.RawMessage `json:"height"`
		Work   []struct {
			Model struct {
				ID       string     `json:"id"`
				Kind     string     `json:"kind"`
				MinFee   uintString `json:"min_job_fee_udndr"`
				PriceIn  uintString `json:"price_in_per_mtok_udndr"`
				PriceOut uintString `json:"price_out_per_mtok_udndr"`
			} `json:"model"`
		} `json:"work"`
	}
	if err := n.get(ctx, modelsPath, &doc); err != nil {
		return nil, fmt.Errorf("the models in force could not be read: %w", err)
	}
	if h, err := strconv.ParseInt(strings.Trim(string(doc.Height), `"`), 10, 64); err != nil || h < 1 {
		return nil, errors.New("the models in force carry no height: not a reading")
	}
	var out []workModel
	for _, w := range doc.Work {
		m := w.Model
		if m.ID == "" {
			return nil, errors.New("a model in force has no id")
		}
		if m.Kind != "MODEL_KIND_TEXT" || m.MinFee == 0 || m.PriceIn == 0 || m.PriceOut == 0 ||
			m.MinFee > 1<<62 || m.PriceIn > 1<<62 || m.PriceOut > 1<<62 {
			continue
		}
		minFee, ok1 := toInt64(uint64(m.MinFee))
		priceIn, ok2 := toInt64(uint64(m.PriceIn))
		priceOut, ok3 := toInt64(uint64(m.PriceOut))
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		out = append(out, workModel{m.ID, minFee, priceIn, priceOut})
	}
	return out, nil
}

// miner is the part of a registered miner's record the client reads.
type miner struct {
	ID     string
	EncPub string
}

// minerRecord reads one miner's own record now: the encryption key it anchored in the chain's
// registry is the only key a prompt is sealed to (the one announced at the relay can be substituted).
// What is checked is that the record comes from the node the network-info file named and names this
// miner. No signature of the miner over the key is verified here, and on the mainnet the node and
// the relay are reached through one origin (network.go::resolveNetwork), so whoever controls that
// origin controls both; the anchor beyond TLS is the signed declaration of client-appareil-i1.
func (n *node) minerRecord(ctx context.Context, mid string) (miner, error) {
	var doc struct {
		Miner *struct {
			ID     string `json:"miner_id"`
			EncPub string `json:"enc_pubkey"`
		} `json:"miner"`
	}
	if err := n.get(ctx, jobsPath+"miner/"+url.PathEscape(mid), &doc); err != nil {
		return miner{}, fmt.Errorf("the record of miner %s could not be read: %w", mid, err)
	}
	if doc.Miner == nil || doc.Miner.ID != mid {
		return miner{}, fmt.Errorf("the record read does not name miner %s", mid)
	}
	return miner{mid, doc.Miner.EncPub}, nil
}

// miners reads the registry page by page; it counts the miners that anchor a key. An unread page
// is an error: a silent prefix is not the registry.
func (n *node) minersWithKey(ctx context.Context) (int, error) {
	count, key := 0, ""
	for pages := 0; pages < 400; pages++ {
		path := jobsPath + "miner?pagination.limit=500"
		if key != "" {
			path += "&pagination.key=" + url.QueryEscape(key)
		}
		var doc struct {
			Miner []struct {
				EncPub string `json:"enc_pubkey"`
			} `json:"miner"`
			Page struct {
				Next string `json:"next_key"`
			} `json:"pagination"`
		}
		if err := n.get(ctx, path, &doc); err != nil {
			return 0, fmt.Errorf("the miner registry could not be read: %w", err)
		}
		for _, m := range doc.Miner {
			if m.EncPub != "" {
				count++
			}
		}
		if doc.Page.Next == "" {
			return count, nil
		}
		key = doc.Page.Next
	}
	return 0, errors.New("the miner registry has more pages than the client reads")
}

// committee reads the committee the chain drew for a job; empty while the seed is not revealed.
func (n *node) committee(ctx context.Context, jid string) ([]string, error) {
	var doc struct {
		Members []string `json:"members"`
	}
	err := n.get(ctx, jobsPath+"assigned_committee/"+url.PathEscape(jid), &doc)
	if err != nil {
		return nil, err
	}
	return doc.Members, nil
}

// jobRecord is the job as the chain holds it.
type jobRecord struct {
	ID      string
	Client  string
	Fee     uint64
	State   string
	ModelID string
}

var errWrongJob = errors.New("the record read does not name this job")

func (n *node) job(ctx context.Context, jid string) (jobRecord, error) {
	var doc struct {
		Job *struct {
			ID      string     `json:"job_id"`
			Client  string     `json:"client"`
			Fee     uintString `json:"fee"`
			State   string     `json:"state"`
			ModelID string     `json:"model_id"`
		} `json:"job"`
	}
	if err := n.get(ctx, jobsPath+"job/"+url.PathEscape(jid), &doc); err != nil {
		return jobRecord{}, err
	}
	if doc.Job == nil || doc.Job.ID != jid {
		return jobRecord{}, errWrongJob
	}
	return jobRecord{jid, doc.Job.Client, uint64(doc.Job.Fee), doc.Job.State, doc.Job.ModelID}, nil
}

// paid says whether the job's state carries a settled marker. The chain writes "open" on opening
// and appends one marker per transition ("open+...+paid").
func (j jobRecord) paid() bool {
	for _, m := range strings.Split(j.State, "+") {
		if m == "paid" || m == "settled" {
			return true
		}
	}
	return false
}

// open says whether the job still waits for its request: the state is exactly "open".
func (j jobRecord) open() bool { return j.State == "open" }

// commitRecord is the miner's on-chain commitment for one (job, miner).
type commitRecord struct {
	ResultCommit string
	AnswerHash   string
	ModelID      string
	WeightsHash  string
}

func (n *node) commit(ctx context.Context, key string) (commitRecord, error) {
	var doc struct {
		Commit *struct {
			Result  string `json:"result_commit"`
			Answer  string `json:"answer_hash"`
			Model   string `json:"model_id"`
			Weights string `json:"weights_hash"`
		} `json:"commit"`
	}
	if err := n.get(ctx, jobsPath+"commit/"+url.PathEscape(key), &doc); err != nil {
		return commitRecord{}, err
	}
	if doc.Commit == nil {
		return commitRecord{}, errNotFound
	}
	return commitRecord{doc.Commit.Result, doc.Commit.Answer, doc.Commit.Model, doc.Commit.Weights}, nil
}

// broadcastResult is what the node said of one transaction.
type txResult struct {
	Height uintString
	Hash   string
	Code   uint64
	Log    string
}

// simulate runs the transaction on the node without sending it, and returns the gas it used.
func (n *node) simulate(ctx context.Context, txBytes []byte) (uint64, error) {
	var doc struct {
		Gas struct {
			Used uintString `json:"gas_used"`
		} `json:"gas_info"`
	}
	body := map[string]string{"tx_bytes": base64.StdEncoding.EncodeToString(txBytes)}
	if err := n.post(ctx, "/cosmos/tx/v1beta1/simulate", body, &doc); err != nil {
		return 0, fmt.Errorf("the transaction could not be simulated: %w", err)
	}
	if doc.Gas.Used == 0 {
		return 0, errors.New("the simulation reported no gas")
	}
	return uint64(doc.Gas.Used), nil
}

// errNoCode is a node's answer about a transaction that carries no result code: a code that is
// absent is not a zero, so it is never read as success (the zero rule).
var errNoCode = errors.New("the node's answer about the transaction carries no result code")

// txResponse is the part of a node's transaction answer the client reads. The code is a pointer so
// that an absent field can be told from a zero.
type txResponse struct {
	Height uintString  `json:"height"`
	Hash   string      `json:"txhash"`
	Code   *uintString `json:"code"`
	Log    string      `json:"raw_log"`
}

func (r txResponse) result(hash string) (txResult, error) {
	if !reTxHash.MatchString(r.Hash) || (hash != "" && !strings.EqualFold(r.Hash, hash)) {
		return txResult{}, errors.New("the node answered about another transaction")
	}
	if r.Code == nil {
		return txResult{}, errNoCode
	}
	return txResult{Height: r.Height, Hash: r.Hash, Code: uint64(*r.Code), Log: r.Log}, nil
}

// broadcast sends a signed transaction and returns the node's CheckTx verdict. An answer with no
// hash or no code is an error: the transaction may be in the mempool all the same.
func (n *node) broadcast(ctx context.Context, txBytes []byte) (txResult, error) {
	var doc struct {
		Resp txResponse `json:"tx_response"`
	}
	body := map[string]string{"tx_bytes": base64.StdEncoding.EncodeToString(txBytes), "mode": "BROADCAST_MODE_SYNC"}
	if err := n.post(ctx, "/cosmos/tx/v1beta1/txs", body, &doc); err != nil {
		return txResult{}, fmt.Errorf("the transaction could not be broadcast: %w", err)
	}
	return doc.Resp.result("")
}

// txByHash reads one transaction from the node: errNotFound when it is in no block yet, errNoCode
// when it is but the node gave no result code.
func (n *node) txByHash(ctx context.Context, hash string) (txResult, error) {
	var doc struct {
		Resp txResponse `json:"tx_response"`
	}
	if err := n.get(ctx, "/cosmos/tx/v1beta1/txs/"+hash, &doc); err != nil {
		return txResult{}, err
	}
	return doc.Resp.result(hash)
}

// included waits for a transaction to be in a block and returns its result code. A transaction not
// found before the deadline is errNotIncluded: its fate is unknown, never read as a failure.
var errNotIncluded = errors.New("the transaction was not seen in a block before the deadline")

func (n *node) included(ctx context.Context, hash string, wait, poll time.Duration) (txResult, error) {
	deadline := time.Now().Add(wait)
	for {
		res, err := n.txByHash(ctx, hash)
		if err == nil || !errors.Is(err, errNotFound) {
			if err != nil && ctx.Err() != nil {
				return txResult{}, ctx.Err()
			}
			return res, err
		}
		if !time.Now().Before(deadline) {
			return txResult{}, errNotIncluded
		}
		select {
		case <-ctx.Done():
			return txResult{}, ctx.Err()
		case <-time.After(poll):
		}
	}
}
