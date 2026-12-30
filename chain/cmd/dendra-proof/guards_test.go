package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBalanceGuards(t *testing.T) {
	for _, bad := range []any{"0", "-1", "1000000000000000000000000000001", 1, nil, "0.1"} {
		r := sample()
		r.balances(t)
		r.put("2 "+supplyPath, object{"amount": object{"amount": bad, "denom": "udndr"}})
		s, p := r.service()
		doc, code := s.balanceAnswer(t.Context(), "/supply")
		if code != 503 || doc["circulating_udndr"] != "?" || doc["total_supply_udndr"] != "?" {
			t.Fatalf("invalid supply %v: %v", bad, doc)
		}
		r.put("2 "+supplyPath, object{"amount": object{"amount": "1000000000000000000000000000000", "denom": "udndr"}})
		r.Now += 14
		if _, code := s.balanceAnswer(t.Context(), "/pockets"); code != 503 || p.reads[blocks+"latest"] != 1 {
			t.Fatal("failed answers were not cached together")
		}
		r.Now++
		if _, code := s.balanceAnswer(t.Context(), "/pockets"); code != 200 || p.reads[blocks+"latest"] != 2 {
			t.Fatal("did not reread at expiry")
		}
	}
	r := sample()
	r.balances(t)
	for k := range r.Records {
		if strings.Contains(k, "/delegations/") {
			r.put(k, object{"pagination": object{"next_key": "next"}, "delegation_responses": []object{}})
		}
	}
	s, _ := r.service()
	if doc, code := s.balanceAnswer(t.Context(), "/supply"); code != 503 || doc["excluded_total_udndr"] != "?" {
		t.Fatal("a partial delegation sum was used")
	}
}

func TestRecovery(t *testing.T) {
	r := sample()
	r.put("/status", nil, status(2))
	s, _ := r.service()
	if gap := s.refreshProof(t.Context()); gap != 30 || s.snapshot()["jobs"] != nil {
		t.Fatal("a failed first read invented a snapshot or retry interval")
	}
	s.refreshProof(t.Context())
	if obj(s.snapshot()["refresh"])["current"] != true {
		t.Fatal("did not recover")
	}
	r.Now += 1
	s.readChain(t.Context())
	r.put("2 "+jobsPath+"job?pagination.limit=500", "truncated")
	s.refreshProof(t.Context())
	if obj(s.snapshot()["chain"])["stale"] != false || obj(s.snapshot()["refresh"])["current"] != false {
		t.Fatal("a failure hid the newer light reading")
	}
	r.Now += 300
	if obj(s.snapshot()["chain"])["stale"] != nil {
		t.Fatal("kept an expired verdict")
	}
}

func TestGapFallback(t *testing.T) {
	for _, kind := range []string{"wrong id", "wrong chain", "incomplete transaction page", "unknown message", "missing event id", "unreadable block", "repeated key"} {
		t.Run(kind, func(t *testing.T) {
			r := sample()
			r.put("socket /status", status(3))
			s, p := r.service()
			if len(s.listJobs(t.Context(), 2)) != 8 {
				t.Fatal("no baseline")
			}
			events := []object{event("job_expired_refunded", "job_id", "1")}
			block := object{"height": "3", "finalize_block_events": events, "txs_results": nil}
			r.put("/block_results?height=3", result(block))
			r.put("3 "+jobsPath+"job/1", object{"job": object{"job_id": "1", "state": "open+expired"}})
			switch kind {
			case "wrong id":
				r.put("3 "+jobsPath+"job/1", object{"job": object{"job_id": "2"}})
			case "wrong chain":
				r.put("socket /status", result(object{"node_info": object{"network": "other"}, "sync_info": object{"earliest_block_hash": "b"}}))
			case "incomplete transaction page", "unknown message":
				block["txs_results"] = []object{{"code": 0}}
				tx := object{"body": object{"messages": []object{{"@type": "/unrecognized.Msg"}}}}
				list := []object{tx}
				if kind == "incomplete transaction page" {
					list = nil
				}
				r.put("/cosmos/tx/v1beta1/txs/block/3?pagination.limit=500", object{"block": object{"header": header(3), "data": object{"txs": []string{"one"}}}, "txs": list, "pagination": object{"total": "1"}})
			case "missing event id":
				events[0] = event("job_expired_refunded")
			case "unreadable block":
				delete(block, "txs_results")
			case "repeated key":
				block["height"] = 5
				r.put("3 "+jobsPath+"job?pagination.limit=500", object{"pagination": object{"next_key": "x"}})
				r.put("3 "+jobsPath+"job?pagination.limit=500&pagination.key=x", object{"pagination": object{"next_key": "x"}})
			}
			if s.listJobs(t.Context(), 3) != nil || p.reads["3 "+jobsPath+"job?pagination.limit=500"] != 1 || p.reads["3 "+jobsPath+"job?pagination.limit=500&pagination.key=x"] > 1 {
				t.Fatal("used an unconfirmed change or silently lost part of the list")
			}
		})
	}
}

type fakeListener struct {
	net.Listener
	pending []net.Conn
}

func (l *fakeListener) Accept() (net.Conn, error) {
	if len(l.pending) == 0 {
		return nil, io.EOF
	}
	c := l.pending[0]
	l.pending = l.pending[1:]
	return c, nil
}

func TestLimits(t *testing.T) {
	var conns []net.Conn
	l := &fakeListener{}
	for range 9 {
		a, b := net.Pipe()
		defer b.Close()
		l.pending = append(l.pending, a)
	}
	limited := limitedListener{l, make(chan struct{}, 8)}
	for range 8 {
		c, err := limited.Accept()
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	if c, _ := limited.Accept(); c != nil {
		t.Fatal("accepted a ninth connection")
	}
	for _, c := range conns {
		c.Close()
		c.Close()
	}
	if len(limited.slots) != 0 {
		t.Fatal("connection slots leaked")
	}
}

func TestProbe(t *testing.T) {
	var paths []string
	client := &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		if _, ok := req.Context().Deadline(); !ok {
			t.Fatal("unbounded probe")
		}
		return &http.Response{StatusCode: []int{200, 503}[len(paths)-1], Body: http.NoBody}, nil
	}), Timeout: 3 * time.Second}
	for _, ok := range []bool{true, false} {
		if probe(client, "http://127.0.0.1:8090/health") != ok {
			t.Fatal("wrong probe verdict")
		}
	}
	if !slices.Equal(paths, []string{"/health", "/health"}) {
		t.Fatal(paths)
	}
}

func TestReadBudget(t *testing.T) {
	s, _ := sample().service()
	calls := 0
	s.reader.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	ctx := withBudget(context.Background(), 2)
	for range 3 {
		s.reader.restDoc(ctx, "/", 0, 5)
	}
	if calls != 2 {
		t.Fatalf("issued %d requests with a budget of two", calls)
	}
}

func TestSelfTest(t *testing.T) {
	if err := selfTest(); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionLimits(t *testing.T) {
	bigID := strings.Repeat("x", 8192)
	if _, ok := parseJob(object{"job_id": bigID}); ok {
		t.Fatal("oversized job id retained")
	}
	for _, id := range []string{"short", bigID} {
		block := object{"height": "2", "txs_results": nil, "finalize_block_events": []object{event("audit_retention_unwound", "job_id", id)}}
		wire, err := json.Marshal(block)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := tallyBlock(decode(wire), 2, nil); ok != (id == "short") {
			t.Fatalf("unexpected retention decision for %d bytes", len(id))
		}
	}
}

func TestLightChainIdentity(t *testing.T) {
	r := sample()
	s, _ := r.service()
	s.readChain(t.Context())
	want := s.light["height"]
	if want != int64(2) {
		t.Fatalf("fixture height: %v", want)
	}
	r.Now++
	other := status(999)
	other["result"].(object)["node_info"] = object{"network": "other"}
	r.put("/status", other)
	s.readChain(t.Context())
	if s.light["height"] != int64(2) {
		t.Fatalf("wrong chain replaced the last reading: %v", s.light)
	}
}

func TestBalanceChainIdentity(t *testing.T) {
	r := sample()
	r.balances(t)
	h := header(2)
	h["chain_id"] = "other"
	r.put(blocks+"latest", object{"block": object{"header": h}})
	s, p := r.service()
	doc, code := s.balanceAnswer(t.Context(), "/supply")
	if code != 503 || doc["total_supply_udndr"] != "?" || p.reads["2 "+supplyPath] != 0 {
		t.Errorf("used supply from another network: %d %v", code, doc["total_supply_udndr"])
	}
}

func TestStakingAccountIdentity(t *testing.T) {
	for _, part := range []string{"delegated_udndr", "unbonding_udndr"} {
		r := sample()
		addr := "dendra1" + strings.Repeat("b", 38)
		prefix := "2 /cosmos/staking/v1beta1/"
		s, _ := r.service()
		for _, owner := range []string{"", "dendra1" + strings.Repeat("c", 38), addr} {
			r.put(prefix+"delegations/"+addr+"?pagination.limit=1000", object{
				"delegation_responses": []object{{
					"delegation": object{"delegator_address": owner},
					"balance":    object{"denom": "udndr", "amount": "3"},
				}}, "pagination": object{},
			})
			r.put(prefix+"delegators/"+addr+"/unbonding_delegations?pagination.limit=1000", object{
				"unbonding_responses": []object{{
					"delegator_address": owner, "entries": []object{{"balance": "3"}},
				}}, "pagination": object{},
			})
			b := balanceRead{ctx: t.Context(), s: s, height: 2, reads: map[string]reply{}}
			got, err := b.part(addr, part)
			if owner != addr && (got != nil || err == nil) {
				t.Errorf("%s credited %v from %q", part, got, owner)
			}
			if owner == addr && (err != nil || got == nil || got.String() != "3") {
				t.Errorf("%s: %v %v", part, got, err)
			}
		}
	}
}

func TestConfiguredChainIdentity(t *testing.T) {
	cfg, err := settings(func(k string) (string, bool) { return "private-chain", k == "DENDRA_CHAIN_ID" })
	if err != nil {
		t.Fatal(err)
	}
	r := sample()
	s, _ := r.service()
	s.config = cfg
	if h, _ := s.jobsHead(t.Context()); h != 0 {
		t.Errorf("listed jobs on the wrong network at %d", h)
	}
	s.readChain(t.Context())
	if s.light != nil {
		t.Errorf("published the wrong network: %v", s.light)
	}
	reply := status(23)
	reply["result"].(object)["node_info"] = object{"network": "private-chain"}
	r.put("/status", reply)
	if h, _ := s.jobsHead(t.Context()); h != 23 {
		t.Errorf("lost configured height: %d", h)
	}
}

func TestPaginationFixtureRequiresDecimal(t *testing.T) {
	for _, raw := range []string{"1junk", "-1", "18446744073709551616"} {
		req := httptest.NewRequest("GET", "http://fixture.invalid/?pagination.key="+raw, nil)
		if _, err := (pages{jobs: 10}).RoundTrip(req); err == nil {
			t.Errorf("accepted pagination key %q", raw)
		}
	}
}
