package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/recorded"
)

func TestCometOriginRetry(t *testing.T) {
	r := originRecording("a")
	r.put("socket /status", json.RawMessage(`{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"2","earliest_block_height":"1","earliest_block_hash":"A0","catching_up":true}}}`))
	const tip = "/block_search?page=1&per_page=1&query=%22block.height+%3D+2%22"
	r.put(tip,
		json.RawMessage(`{"jsonrpc":"2.0","id":-1,"result":{"blocks":[],"total_count":"0"}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":-1,"result":{"blocks":[],"total_count":"1"}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":-1,"result":{"blocks":[{"block":{"header":{"height":"2","chain_id":"dendra"}}}],"total_count":"1"}}`))
	const path = "/block_results?height=2"
	r.put(path, json.RawMessage(`{"jsonrpc":"2.0","id":-1,"result":{"height":"2","txs_results":null,"finalize_block_events":[
		{"type":"transfer","attributes":[{"key":"recipient","value":"one"},{"key":"recipient","value":"two"}]},
		{"type":"audit_draw_deferred","attributes":[{"key":"unwound","value":"1","index":true}]},
		{"type":"audit_retention_unwound","attributes":[{"key":"job_id","value":"a","index":true}]}
	],"validator_updates":null,"consensus_param_updates":null,"app_hash":"AQ=="}}`))
	s, p := r.service()
	jobs := []job{{id: "a", texts: &texts{state: "resolved+unwound"}}}
	for _, stage := range []string{"index behind", "body pruned"} {
		if s.readOrigins(t.Context(), jobs, 2, 2) != nil || s.origins.through != 0 || p.reads[path] != 0 {
			t.Fatalf("%s advanced the scan", stage)
		}
	}
	got := s.readOrigins(t.Context(), jobs, 2, 2)
	if got == nil || !got.never["a"] || s.origins.through != 2 || p.reads[tip] != 3 || p.reads[path] != 1 {
		t.Errorf("retry: %+v, cache %+v, reads %v", got, s.origins, p.reads)
	}
}

func TestCometOriginPages(t *testing.T) {
	r := sample()
	var page []json.RawMessage
	for h := 1; h <= 101; h++ {
		if h <= 100 {
			page = append(page, json.RawMessage(fmt.Sprintf(`{"block":{"header":{"chain_id":"dendra","height":"%d"}}}`, h)))
		}
		r.put(fmt.Sprintf("/block_results?height=%d", h), json.RawMessage(fmt.Sprintf(`{"result":{"height":"%d","txs_results":null,"finalize_block_events":[{"type":"audit_draw_deferred","attributes":[{"key":"unwound","value":"0"}]}]}}`, h)))
	}
	const start = "/block_search?order_by=%22asc%22&page="
	const end = "&per_page=100&query=%22audit_draw_deferred.unwound+EXISTS%22"
	r.put(start+"1"+end, result(object{"blocks": page, "total_count": "101"}))
	r.put(start+"2"+end, json.RawMessage(`{"result":{"blocks":[{"block":{"header":{"height":"101","chain_id":"dendra"}}}],"total_count":"101"}}`))
	s, p := r.service()
	if !s.origins.readUnwinds(t.Context(), s.reader, "audit_draw_deferred.unwound EXISTS", "dendra", 101) || s.origins.through != 101 || len(s.origins.noSeed) != 0 {
		t.Errorf("incomplete scan: %+v", s.origins)
	}
	if p.reads[start+"2"+end] != 1 || p.reads["/block_results?height=100"] != 1 || p.reads["/block_results?height=101"] != 1 {
		t.Error("did not read both sides of the page boundary once")
	}
}

func TestCometRestartAndPruning(t *testing.T) {
	r := sample()
	r.put("/status",
		json.RawMessage(`{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"0","latest_block_time":"1970-01-01T00:00:00Z","catching_up":true}}}`),
		json.RawMessage(`{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"42","latest_block_time":"2023-11-14T22:13:15.876Z","catching_up":true}}}`))
	r.put("socket /status", json.RawMessage(`{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"42","earliest_block_height":"41","earliest_block_hash":"01","catching_up":false}}}`))
	r.put("/header?height=42", json.RawMessage(`{"result":{"header":{"height":"42","chain_id":"dendra","time":"2023-11-14T22:13:15.876Z"}}}`))
	r.put("/header?height=41", json.RawMessage(`{"result":{"header":{"height":"41","chain_id":"dendra","time":"2023-11-14T22:13:10Z"}}}`))
	s, p := r.service()
	s.light = object{"height": int64(40)}
	s.readChain(t.Context())
	if s.light["height"] != int64(40) {
		t.Error("zero height replaced the last reading")
	}
	s.readChain(t.Context())
	if s.light["height"] != int64(42) || s.light["last_block_epoch"] != int64(1699999995) {
		t.Errorf("sync: %+v", s.light)
	}
	if got, ok := s.readWindow(t.Context(), nil, 42, nil); got != nil || !ok || p.reads["/header?height=41"] != 1 {
		t.Errorf("short history became a measured day: %v, %t", got, ok)
	}
	empty := decode([]byte(`{"height":"42","txs_results":null,"finalize_block_events":null,"validator_updates":null,"consensus_param_updates":null,"app_hash":"AQ=="}`))
	if tally, ok := tallyBlock(empty, 42, nil); !ok || len(tally.counts) != 0 {
		t.Errorf("empty block: %+v, %t", tally, ok)
	}
}

// Index the recorded replies by query and requested height. Comet accepts
// query parameters in any order.
func proofNode(t *testing.T, names ...string) *service {
	t.Helper()
	z := recorded.Read(t, "testdata/dendrad.txt")
	key := func(u *url.URL, h string) string { return h + " " + u.Path + "?" + u.Query().Encode() }
	replies := map[string][][]byte{}
	for _, name := range names {
		request, err := fs.ReadFile(z, name+".request")
		if err != nil {
			t.Fatal(err)
		}
		target, header, _ := strings.Cut(strings.TrimSpace(string(request)), "\n")
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := fs.ReadFile(z, name+".http")
		if err != nil {
			t.Fatal(err)
		}
		k := key(u, strings.TrimPrefix(header, "X-Cosmos-Block-Height: "))
		replies[k] = append(replies[k], raw)
	}
	s, _ := sample().service()
	s.mainnet = false
	s.chainID = "dendra-testnet"
	s.socket = ""
	s.reader.socket = ""
	replay := transport(func(r *http.Request) (*http.Response, error) {
		k := key(r.URL, r.Header.Get("X-Cosmos-Block-Height"))
		raw, ok := replies[k]
		if !ok {
			t.Fatalf("unrecorded request %q", k)
		}
		if len(raw) > 1 {
			replies[k] = raw[1:]
		}
		return http.ReadResponse(bufio.NewReader(bytes.NewReader(raw[0])), r)
	})
	s.reader.client.Transport = replay
	s.reader.events.Transport = replay
	return s
}

func TestRecordedBlocks(t *testing.T) {
	ctx := t.Context()
	s := proofNode(t, "starting")
	s.light = object{"height": int64(1)}
	s.readChain(ctx)
	if s.light["height"] != int64(1) {
		t.Fatal("replaced a committed block during startup")
	}
	s = proofNode(t, "ready", "initial-results", "empty-results", "results", "search-tip", "search-empty", "sdk-block")
	s.readChain(ctx)
	if s.light["height"] != int64(2) || s.light["last_block_epoch"] != int64(1798530357) {
		t.Errorf("ready: %v", s.light)
	}
	if h, why := s.jobsHead(ctx); h != 2 || why != "" {
		t.Errorf("jobs head %d, %s", h, why)
	}
	r := s.reader
	if n := r.countBlocks(ctx, "block.height = 21", "dendra-testnet", 21, 21); n != 1 {
		t.Errorf("tip count: %d", n)
	}
	if n := r.countBlocks(ctx, "audit_retention_unwound.job_id EXISTS AND block.height <= 21", "dendra-testnet", 1, 21); n != 0 {
		t.Errorf("unwinds: %d", n)
	}
	for _, h := range []int64{1, 2, 21} {
		block := r.rpcDoc(ctx, "/block_results", heightQuery(h), true)
		if got, ok := tallyBlock(block, h, nil); !ok || len(got.counts) != 0 {
			t.Errorf("tally at %d: %+v, %t", h, got, ok)
		}
	}
	block := r.restDoc(ctx, blocks+"21", 0, 5)
	height, _, _, network, err := blockHeader(obj(obj(block["block"])["header"]))
	if err != nil || network != "dendra-testnet" || height != 21 {
		t.Errorf("block: %d %q %v", height, network, err)
	}
}

func TestRecordedMainnetQueries(t *testing.T) {
	ctx := t.Context()
	s := proofNode(t, "main-status", "main-before", "main-after", "main-height", "main-results", "main-txs", "main-header")
	s.mainnet, s.chainID = true, "dendra"
	if h, why := s.jobsHead(ctx); h != 49 || why != "" {
		t.Fatalf("node advanced from 48 to %d: %s", h, why)
	}
	if stamp, ok := s.reader.auditTime(ctx, 48); !ok || stamp.UnixNano() != 1798530806759283589 {
		t.Errorf("block 48 time: %v, %t", stamp, ok)
	}
	block := s.reader.rpcDoc(ctx, "/block_results", heightQuery(48), true)
	results, ok := rows(block["txs_results"])
	changes := map[string]bool{}
	if !ok || len(results) != 1 || !s.changedByTx(ctx, 48, results, changes) || len(changes) != 0 {
		t.Errorf("bank transfer at 48: changes %v, results %v", changes, results)
	}
}

func TestRecordedJobs(t *testing.T) {
	ctx := t.Context()
	s := proofNode(t, "jobs", "miners", "params", "miner-judge", "miner_registered_height",
		"miner_last_commit_height", "miner_last_present_epoch", "audit", "seed-latest",
		"held-latest", "params-latest", "pools-latest")
	if jobs := s.listJobs(ctx, 21); jobs == nil || len(jobs) != 0 {
		t.Fatalf("job list: %#v", jobs)
	}
	if pending := s.reader.deferred(ctx, 21); pending == nil || pending.opened != 0 || len(pending.ids) != 0 {
		t.Errorf("deferred: %+v", pending)
	}
	miners, ok := s.registry(ctx, 21)
	if !ok || len(miners) != 1 {
		t.Fatalf("registry: %+v", miners)
	}
	params := s.reader.restDoc(ctx, jobsPath+"params", 21, 5)
	s.examine(ctx, miners, obj(params["params"]), 21)
	m := miners[0]
	if m.id != "dm1fnqs45sm7wfzn4qk6tvnst" || m.stake != 10000000 || !m.seatRead || m.judge || !m.presenceRead || !m.present ||
		m.registered.value != 14 || m.proved.value != 1 || !m.committed.read || m.committed.found {
		t.Errorf("miner: %+v", m)
	}
	if seed := s.reader.seed(ctx); seed["height"] != int64(900) || seed["has_seed"] != false {
		t.Errorf("seed: %v", seed)
	}
	if held := s.held(ctx); held["count"] != int64(0) {
		t.Errorf("held: %v", held)
	}
	if pools := s.reader.pools(ctx); len(pools) != 0 {
		t.Errorf("missing pools reported a balance: %v", pools)
	}
}

func TestStakingGatewayReplies(t *testing.T) {
	const owner = "dendra1mwh2a3elk5jn40zkm38qz67hmxe5xyuk7flkft"
	s := proofNode(t, "delegations", "unbonding", "empty-delegations", "empty-unbonding", "balance", "spendable", "supply", "module", "community")
	b := balanceRead{ctx: t.Context(), s: s, height: 21, reads: map[string]reply{}}
	for part, want := range map[string]string{"delegated_udndr": "4000000", "unbonding_udndr": "1000000", "balance_udndr": "99984999900", "spendable_udndr": "99984999900"} {
		if n, err := b.part(owner, part); err != nil || n.String() != want {
			t.Errorf("%s: %v, %v", part, n, err)
		}
	}
	if a, err := b.reserve(); err != nil || a != "dendra1q6tym5h6cd3cxcqua9eflkf5rct8c6rsn92wrf" {
		t.Errorf("reserve: %s %v", a, err)
	}
	if v, err := b.community(); err != nil || v != "1.500183748465000000" {
		t.Errorf("pool: %s %v", v, err)
	}
	doc, err := b.get(supplyPath)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := coin(doc, "amount", "supply"); err != nil || v.String() != "10000000000000" {
		t.Errorf("supply: %v %v", v, err)
	}
	b = balanceRead{ctx: t.Context(), s: s, height: 1, reads: map[string]reply{}}
	for _, part := range []string{"delegated_udndr", "unbonding_udndr"} {
		if n, err := b.part(owner, part); err != nil || n.Sign() != 0 {
			t.Errorf("empty %s: %v, %v", part, n, err)
		}
	}

	r := sample()
	r.balances(t)
	s, _ = r.service()
	byHeight := proofNode(t, "main2")
	block := byHeight.reader.restDoc(t.Context(), blocks+"2", 0, 5)
	r.put(blocks+"latest", block)
	if doc, code := s.balanceAnswer(t.Context(), "/supply"); code != 200 || doc["chain_id"] != "dendra" || doc["height"] != int64(2) {
		t.Errorf("supply %d: %v", code, doc)
	}
}
