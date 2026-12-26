package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The node loads every transaction a search finds before it cuts the answer into pages (CometBFT v0.39.4,
// state/txindex/kv/kv.go::Search), so one search over the whole history costs as much memory as the history. The gate
// lets a search through only when its text bounds what it can find:
//   - a point: one transaction hash, one account sequence, one signature, or one block;
//   - a window: at most searchWindow blocks;
//   - one account, over any heights, when the chain says the account is an ordinary one: not a module, and at most
//     maxAccountTxs transactions signed. The wallet's activity list reads this way. The account stands alone: the node
//     reads each condition over the whole history before it crosses them.
// Windows and accounts also take turns (lanes), so the bound holds however many clients ask at once.

const (
	// searchWindow is the widest range of blocks one search may cover. The widest one a client sends is two availability
	// windows, 2 x 720 blocks (dendra-miner/internal/selftest/checks_presence.go, sites/shared/assets/miner-presence.mjs).
	searchWindow = 5000
	// maxAccountTxs is the most transactions an account may have signed for a search over its whole history.
	maxAccountTxs = 20000
	windowLanes   = 3
	// accountLanes: two raised the worst case from 411 to 582 MiB on a disposable node, of the 727 the access node has left.
	accountLanes = 1
	// maxQuery is CometBFT's own limit (rpc/core/tx.go::TxSearch).
	maxQuery      = 512
	maxConditions = 6
)

type searchKind int

const (
	pointSearch searchKind = iota
	windowSearch
	accountSearch
)

var (
	whatToSend = fmt.Sprintf("add tx.height >= A AND tx.height <= B over at most %d blocks, or search one block (tx.height = N), "+
		"one hash (tx.hash) or one ordinary account (transfer.sender, transfer.recipient, message.sender)", searchWindow)
	errUnbounded   = errors.New("this search would read the whole history: " + whatToSend)
	errQuery       = errors.New("this search is not one the gate can read: conditions joined by AND, each with =, <, <=, >, >=, CONTAINS or EXISTS")
	errChainUnread = errors.New("the node did not say what this search would cost, try again")
	errSearchBusy  = errors.New("too many searches at once, try again")
)

type condition struct{ tag, op, value string } // value as it is sent, with its quotes

var (
	conditionForm = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_.-]*)\s*(?:(<=|>=|=|<|>)\s*('[^']*'|[0-9]+(?:\.[0-9]+)?)|\s(EXISTS)|\s(CONTAINS)\s*('[^']*'))`)
	andForm       = regexp.MustCompile(`^\s+AND\s`)
	hashForm      = regexp.MustCompile(`^'[0-9A-Fa-f]{64}'$`)
	addressForm   = regexp.MustCompile(`^'(dendra1[02-9ac-hj-np-z]{38,58})'$`)
	sequenceForm  = regexp.MustCompile(`^'dendra1[02-9ac-hj-np-z]{38,58}/[0-9]{1,20}'$`)
	signatureForm = regexp.MustCompile(`^'[A-Za-z0-9+/]{86}=='$`)
	accountTags   = map[string]bool{"transfer.sender": true, "transfer.recipient": true, "message.sender": true,
		"coin_spent.spender": true, "coin_received.receiver": true}
)

// readQuery splits a query into conditions. What it returns is written again by writeQuery, so the node reads the
// conditions the gate read, never a spelling the two could take differently.
func readQuery(query string) ([]condition, error) {
	if len(query) > maxQuery {
		return nil, fmt.Errorf("a query of %d bytes, over %d", len(query), maxQuery)
	}
	for _, r := range query {
		if r < ' ' || r > '~' || r == '"' || r == '\\' {
			return nil, errQuery
		}
	}
	var out []condition
	for rest := query; ; {
		m := conditionForm.FindStringSubmatch(rest)
		if m == nil || m[1] == "AND" || m[1] == "EXISTS" || m[1] == "CONTAINS" {
			return nil, errQuery
		}
		c := condition{tag: m[1], op: m[2] + m[4] + m[5], value: m[3] + m[6]}
		if strings.HasPrefix(c.value, "'") && strings.ContainsAny(c.op, "<>") {
			if c.tag == "tx.height" {
				return nil, errHeight(c)
			}
			return nil, errQuery
		}
		if out = append(out, c); len(out) > maxConditions {
			return nil, fmt.Errorf("a query of more than %d conditions", maxConditions)
		}
		rest = rest[len(m[0]):]
		if strings.TrimSpace(rest) == "" {
			return out, nil
		}
		and := andForm.FindString(rest)
		if and == "" {
			return nil, errQuery
		}
		rest = rest[len(and):]
	}
}

func writeQuery(conditions []condition) string {
	parts := make([]string, len(conditions))
	for i, c := range conditions {
		parts[i] = c.String()
	}
	return strings.Join(parts, " AND ")
}

func (c condition) String() string { return strings.TrimSpace(c.tag + " " + c.op + " " + c.value) }

func errHeight(c condition) error {
	return fmt.Errorf("tx.height takes =, <, <=, > or >= and a whole number without quotes, not %s", c)
}

// heights reads the blocks a query covers: low and high are 0 when the query does not name that side. The node keeps
// only one of two conditions on the same side, takes block 0 for no bound at all, and reads a height in quotes as text: all
// three are refused.
func heights(conditions []condition) (low, high int64, err error) {
	for _, c := range conditions {
		if c.tag != "tx.height" {
			continue
		}
		n, bad := strconv.ParseInt(c.value, 10, 53)
		if bad != nil {
			return 0, 0, errHeight(c)
		}
		var from, to int64
		switch c.op {
		case "=":
			from, to = n, n
		case ">=":
			from = max(n, 1)
		case ">":
			from = n + 1
		case "<=":
			to = n
		case "<":
			to = n - 1
		}
		if from == 0 && to < 1 {
			return 0, 0, fmt.Errorf("%s covers no block, the first is 1", c)
		}
		if from != 0 && low != 0 || to != 0 && high != 0 {
			return 0, 0, errors.New("tx.height is bounded twice on one side: keep one lower side and one upper side, or one tx.height = N")
		}
		low, high = max(low, from), max(high, to)
	}
	return low, high, nil
}

// boundSearch returns the query to send and what it costs, or why it is refused.
func (g *gate) boundSearch(ctx context.Context, query string) (string, searchKind, error) {
	conditions, err := readQuery(query)
	if err != nil {
		return "", 0, err
	}
	low, high, err := heights(conditions)
	if err != nil {
		return "", 0, err
	}
	clean := writeQuery(conditions)
	scans, block, account, others, refusal := false, false, "", 0, errUnbounded
	for _, c := range conditions {
		if c.tag != "tx.height" {
			others++
		}
		block = block || c.tag == "tx.height" && c.op == "="
		scans = scans || c.op == "EXISTS" || c.op == "CONTAINS" || c.tag != "tx.height" && strings.ContainsAny(c.op, "<>")
		switch m := addressForm.FindStringSubmatch(c.value); {
		case c.tag == "tx.hash":
			// The node answers a hash alone, whatever stands beside it.
			if c.op != "=" || !hashForm.MatchString(c.value) {
				return "", 0, fmt.Errorf("tx.hash takes = and one hash of 64 hexadecimal digits in quotes, not %s", c)
			}
			return clean, pointSearch, nil
		case c.tag == "tx.acc_seq" && c.op == "=" && sequenceForm.MatchString(c.value) && len(conditions) == 1,
			c.tag == "tx.signature" && c.op == "=" && signatureForm.MatchString(c.value) && len(conditions) == 1:
			return clean, pointSearch, nil
		case accountTags[c.tag] && c.op == "=" && m != nil && account == "":
			account = m[1]
		}
	}
	if block && !scans {
		return clean, pointSearch, nil
	}
	if low != 0 || high != 0 {
		low = max(low, 1)
		last := ""
		if high == 0 || high-low >= searchWindow {
			head, err := g.head(ctx)
			if err != nil {
				return "", 0, err
			}
			if high == 0 || high >= head {
				high, last = max(head, low), ", the head of the chain"
			}
		}
		if high-low < searchWindow {
			return clean, windowSearch, nil
		}
		refusal = fmt.Errorf("this search covers %d blocks (%d to %d%s), over %d: %s", high-low+1, low, high, last, searchWindow, whatToSend)
		if low == 1 && last != "" {
			refusal = fmt.Errorf("this search would read the whole history (blocks 1 to %d%s): %s", high, last, whatToSend)
		}
	}
	if account == "" {
		return "", 0, refusal
	}
	if others > 1 {
		return "", 0, fmt.Errorf("the node reads every other condition over the whole history: search %s alone, or %s", account, whatToSend)
	}
	if err := g.ordinaryAccount(ctx, account); err != nil {
		return "", 0, err
	}
	return clean, accountSearch, nil
}

// readNode reads one small JSON document of the node for the gate itself.
func (g *gate) readNode(ctx context.Context, url string, doc any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, errChainUnread
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return 0, errChainUnread
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, errChainUnread
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(doc) != nil {
		return resp.StatusCode, errChainUnread
	}
	return resp.StatusCode, nil
}

func (g *gate) head(ctx context.Context) (int64, error) {
	var doc struct {
		Result struct {
			Sync struct {
				Height string `json:"latest_block_height"`
			} `json:"sync_info"`
		} `json:"result"`
	}
	if _, err := g.readNode(ctx, g.upstream+"/status", &doc); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(doc.Result.Sync.Height, 10, 53)
	if err != nil || n < 1 {
		return 0, errChainUnread
	}
	return n, nil
}

type chainAccount struct {
	Type     string        `json:"@type"`
	Sequence *string       `json:"sequence"`
	Base     *chainAccount `json:"base_account"`
	Vesting  *chainAccount `json:"base_vesting_account"`
}

// ordinaryAccount refuses a module's account, which every transaction may touch (the fee collector), and an account
// that signed too many transactions. An address the chain does not know has none.
func (g *gate) ordinaryAccount(ctx context.Context, address string) error {
	var doc struct {
		Account *chainAccount `json:"account"`
	}
	status, err := g.readNode(ctx, g.rest+"/cosmos/auth/v1beta1/accounts/"+address, &doc)
	if status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	a := doc.Account
	for a != nil && a.Sequence == nil {
		if strings.HasSuffix(a.Type, ".ModuleAccount") {
			return fmt.Errorf("%s is a module of the chain, named by a large part of the history: %w", address, errUnbounded)
		}
		if a.Base != nil {
			a = a.Base
		} else {
			a = a.Vesting
		}
	}
	if a == nil {
		return errChainUnread
	}
	n, err := strconv.ParseUint(*a.Sequence, 10, 64)
	if err != nil {
		return errChainUnread
	}
	if n > maxAccountTxs {
		return fmt.Errorf("%s signed %d transactions, over %d: %w", address, n, maxAccountTxs, errUnbounded)
	}
	return nil
}

// enter waits for a lane of this kind of search. leave gives it back; it is nil for a search that takes none.
func (g *gate) enter(ctx context.Context, kind searchKind) (leave func(), err error) {
	lane := g.lanes[kind]
	if lane == nil {
		return nil, nil
	}
	wait := time.NewTimer(g.laneWait)
	defer wait.Stop()
	select {
	case lane <- struct{}{}:
		return func() { <-lane }, nil
	case <-ctx.Done():
	case <-wait.C:
	}
	return nil, errSearchBusy
}

// ask sends a search that holds a lane. The lane comes back when the node answers, the moment its work ends: neither when
// the gate stops waiting (the application searches on after its caller has left) nor when the client has read the answer.
// done releases the exchange, once the answer is written.
func (g *gate) ask(req *http.Request, leave func()) (resp *http.Response, done context.CancelFunc, err error) {
	ctx, cancel := context.WithTimeout(req.Context(), g.searchHold)
	type answer struct {
		resp *http.Response
		err  error
	}
	answers := make(chan answer, 1)
	go func() {
		resp, err := g.searches.Do(req.WithContext(ctx))
		leave()
		answers <- answer{resp, err}
	}()
	wait := time.NewTimer(g.searchWait)
	defer wait.Stop()
	select {
	case a := <-answers:
		// A node that stops in the middle of its answer is not waited for either.
		cut := time.AfterFunc(g.answerTime, cancel)
		return a.resp, func() { cut.Stop(); cancel() }, a.err
	case <-wait.C:
		go func() {
			if a := <-answers; a.err == nil {
				a.resp.Body.Close()
			}
			cancel()
		}()
		return nil, func() {}, fmt.Errorf("no answer after %s", g.searchWait)
	}
}

// searching prepares the request of a search that may be long: its client leaving does not cancel it (ask).
func searching(r *http.Request, kind searchKind, raw string) *http.Request {
	if kind != pointSearch {
		r = r.WithContext(context.WithoutCancel(r.Context()))
	}
	if raw != r.URL.RawQuery {
		u := *r.URL
		u.RawQuery = raw
		r = r.WithContext(r.Context())
		r.URL = &u
	}
	return r
}

func (g *gate) refuseSearch(w http.ResponseWriter, id json.RawMessage, err error) {
	status, reason := searchStatus(err)
	g.stats.refuse(reason)
	refuse(w, status, id, err.Error())
}

// searchStatus gives the HTTP status and the count of a refused search.
func searchStatus(err error) (int, refusalReason) {
	if errors.Is(err, errChainUnread) || errors.Is(err, errSearchBusy) {
		return http.StatusServiceUnavailable, searchBusy
	}
	return http.StatusForbidden, searchUnbounded
}

// uriString reads a string argument of a method path as CometBFT does (rpc/jsonrpc/server/http_uri_handler.go): a JSON
// string, or 0x and its bytes in hexadecimal.
func uriString(arg string) (s string, ok bool) {
	if strings.HasPrefix(strings.ToLower(arg), "0x") {
		b, err := hex.DecodeString(arg[2:])
		return string(b), err == nil
	}
	return s, json.Unmarshal([]byte(arg), &s) == nil
}

// transactionSearch is the application's own door to the same search (x/auth/tx/service.go::GetTxsEvent), which
// abci_query reaches by name. No client uses it there.
func transactionSearch(path string) bool {
	return strings.Contains(strings.ToLower(path), "gettxsevent")
}

var errSearchPath = errors.New("search transactions with tx_search, not with abci_query")

// boundPath checks the arguments of a method path and returns those to send.
func (g *gate) boundPath(ctx context.Context, name, raw string) (string, searchKind, error) {
	args, err := url.ParseQuery(raw)
	switch name {
	case "abci_query":
		for _, arg := range args["path"] {
			if path, ok := uriString(arg); arg != "" && (!ok || transactionSearch(path)) {
				return "", 0, errSearchPath
			}
		}
	case "tx_search":
		if err != nil || len(args["query"]) != 1 {
			return "", 0, errQuery
		}
		query, ok := uriString(args.Get("query"))
		if !ok {
			return "", 0, errQuery
		}
		clean, kind, err := g.boundSearch(ctx, query)
		if err != nil {
			return "", 0, err
		}
		args.Set("query", strconv.Quote(clean))
		return args.Encode(), kind, nil
	}
	return raw, pointSearch, nil
}

// boundParams checks the params of a JSON-RPC request, an object or an array in the order of the method's arguments,
// and returns those to send.
func (g *gate) boundParams(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, searchKind, error) {
	key := map[string]string{"abci_query": "path", "tx_search": "query"}[name]
	if key == "" {
		return raw, pointSearch, nil
	}
	var named map[string]json.RawMessage
	var listed []json.RawMessage
	var arg json.RawMessage
	if json.Unmarshal(raw, &named) == nil {
		arg = named[key]
	} else if json.Unmarshal(raw, &listed) == nil && len(listed) > 0 {
		arg = listed[0]
	}
	var value string
	readable := len(arg) != 0 && json.Unmarshal(arg, &value) == nil
	if name == "abci_query" {
		if len(arg) != 0 && (!readable || transactionSearch(value)) {
			return nil, 0, errSearchPath
		}
		return raw, pointSearch, nil
	}
	if !readable {
		return nil, 0, errQuery
	}
	clean, kind, err := g.boundSearch(ctx, value)
	if err != nil {
		return nil, 0, err
	}
	sent, err := json.Marshal(clean)
	if err != nil {
		return nil, 0, errQuery
	}
	if named != nil {
		named[key] = sent
		raw, err = json.Marshal(named)
	} else {
		listed[0] = sent
		raw, err = json.Marshal(listed)
	}
	return raw, kind, err
}
