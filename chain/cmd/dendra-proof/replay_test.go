package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type recording struct {
	Records               map[string][]any
	Genesis, Cors, Origin string
	Now                   int64
	PublicRPC             bool
	Elapsed               float64
	Actions               []string
}

type playback struct {
	*recording
	reads map[string]int
}

func (p playback) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.URL.RequestURI()
	if req.URL.Host == "localhost" && key == "/status" {
		key = "socket /status"
	}
	h := req.Header.Get("x-cosmos-block-height")
	if h != "" {
		key = h + " " + key
	}
	index := p.reads[key]
	p.reads[key]++
	items := p.Records[key]
	if len(items) == 0 || items[min(index, len(items)-1)] == nil {
		return nil, io.EOF
	}
	item := items[min(index, len(items)-1)]
	if item == "late" {
		return nil, context.DeadlineExceeded
	}
	b, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	if item == "truncated" {
		b = []byte("{")
	}
	hdr := http.Header{}
	if h != "" {
		hdr.Set("Grpc-Metadata-X-Cosmos-Block-Height", h)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: hdr}, nil
}

func sample() *recording {
	r := &recording{Records: map[string][]any{}, Now: 1700000000, Elapsed: 1.26,
		Cors: " https://one , https://two ", Origin: "https://two", Actions: []string{"/proof", "build", "/proof", "/?a", "/health", "/health?x", "/unknown"}}
	r.put("/status", status(2))
	r.put("socket /status", status(3))
	r.put(nodeStatus, object{"height": "1"}, object{"height": "2"}, nil)
	r.put(blocks+"2", object{"block": object{"header": header(2)}})
	jobs := []object{}
	for i, state := range []string{"open", "open+paid", "open+disputed", "open+settled+disputed+resolved+quorum", "open+disputed+resolved+noquorum+clawed", "open+disputed+resolved+adjudicated", "open+disputed+resolved+unwound", "open+disputed+resolved"} {
		jobs = append(jobs, object{"job_id": fmt.Sprint(i), "state": state, "miner_id": []string{"a", "b", "gone"}[i%3],
			"client": "private-client", "fee": "43", "audit_voters": "3", "audit_distinct_voters": 2, "audit_max_operator_votes": "2",
			"judge_model_id": "j", "embed_model_id": "e", "slash_records": []object{{"amount": "7", "miner_id": "b"}}})
	}
	r.put("2 "+jobsPath+"job?pagination.limit=500", object{"job": jobs[:3], "pagination": object{"next_key": "+/="}})
	r.put("2 "+jobsPath+"job?pagination.limit=500&pagination.key=%2B%2F%3D", object{"job": jobs[3:], "pagination": object{}})
	r.put("2 "+jobsPath+"audit_deferred", object{"audits_opened": "7", "job_ids": []string{"3", "1"}})
	miners := object{"miner": []object{{"miner_id": "a", "operator": "one"}, {"miner_id": "b", "operator": "one"}}, "pagination": object{}}
	r.put(jobsPath+"miner?pagination.limit=500", miners)
	r.put("2 "+jobsPath+"miner?pagination.limit=500", miners)
	r.put("2 "+jobsPath+"params", object{"params": object{"audit_min_quorum": 2147483647, "avail_epoch_blocks": 0}})
	for _, id := range []string{"a", "b"} {
		r.put("2 "+jobsPath+"miner_judge/"+id, object{"declared": true})
	}
	r.put(jobsPath+"commit?pagination.limit=500", object{"commit": []object{{"job_id": "3__a", "model_id": "x"}, {"jobId": "4__b"}, {"job_id": "6__verdict__b"}, {"job_id": "missing__a"}}, "pagination": object{}})
	r.put(jobsPath+"pools", object{"pools": object{"miner_paid": "125", "team": "0", "minerLocked": "6"}})
	r.put(jobsPath+"held_summary", object{"held_total": "17", "pockets_measured": 3, "oldest_age_blocks": 12, "oldest_lock_age_blocks": "10"})
	r.put(jobsPath+"params", object{"params": object{"miner_prune_blocks": 10}})
	r.put(jobsPath+"committee_seed_health", object{"has_recent_seed": true, "latest_contributors": "3", "latest_seed_height": "1"})
	for h := 1; h <= 2; h++ {
		r.put(fmt.Sprint("/header?height=", h), result(object{"header": header(h)}))
		r.put(fmt.Sprint("/block_results?height=", h), result(object{"height": h, "finalize_block_events": []object{
			event("audit_requested", "committee", "a,b"), event("audit_draw_deferred", "job_id", "1", "floor", "3", "eligibles", "2")},
			"txs_results": []object{{"events": []object{event("verdict_sealed"), event("verdict_revealed", "vote", "VERDICT_VOTE_VALID")}}}}))
	}
	return r
}

func (r *recording) put(path string, items ...any) { r.Records[path] = items }
func result(v object) object                       { return object{"result": v} }
func status(h int) object {
	return result(object{"node_info": object{"network": "dendra"}, "sync_info": object{"latest_block_height": h, "earliest_block_height": "1", "earliest_block_hash": "a", "latest_block_time": "2023-11-14T22:13:15.123Z"}})
}
func header(h int) object {
	return object{"height": fmt.Sprint(h), "chain_id": "dendra", "time": "2023-11-14T22:13:15.123Z"}
}
func event(kind string, kv ...string) object {
	attrs := []object{}
	for i := 0; i < len(kv); i += 2 {
		attrs = append(attrs, object{"key": kv[i], "value": kv[i+1]})
	}
	return object{"type": kind, "attributes": attrs}
}

func (r *recording) service() (*service, playback) {
	p := playback{r, map[string]int{}}
	s := newService(config{mainnet: true, socket: "fixture", rest: "http://rest", rpc: "http://rpc", eventRPC: "http://rpc", genesis: r.Genesis,
		stale: 300, refresh: 180, chainRefresh: 30, ttl: 15, cors: r.Cors})
	s.reader.client.Transport = p
	if r.PublicRPC {
		s.socket, s.reader.socket = "", ""
	}
	s.reader.events.Transport = p
	s.now = func() time.Time { return time.Unix(r.Now, 0) }
	s.elapsed = func(time.Time) float64 { return r.Elapsed }
	s.wait = func(context.Context, time.Duration) bool { return true }
	return s, p
}

func (r *recording) run(t *testing.T, name string) []object {
	s, _ := r.service()
	var answers []object
	wantOrigin := "https://two"
	if name == "origin" {
		wantOrigin = ""
	} else if name == "wildcard" {
		wantOrigin = "*"
	}
	for _, a := range r.Actions {
		switch {
		case a == "build":
			s.refreshProof(t.Context())
		case a == "light":
			s.readChain(t.Context())
		case strings.HasPrefix(a, "+"):
			d, _ := strconv.ParseInt(a[1:], 10, 64)
			r.Now += d
		default:
			req := httptest.NewRequest("GET", a, nil)
			req.Header.Set("Origin", r.Origin)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Header().Get("Content-Length") != fmt.Sprint(w.Body.Len()) {
				t.Fatal("missing or incorrect length")
			}
			status := http.StatusOK
			switch a {
			case "/unknown", "/health?x":
				status = http.StatusNotFound
			case "/pockets", "/supply", "/supply?x":
				if name == "unread" {
					status = http.StatusServiceUnavailable
				}
			}
			if w.Code != status || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Access-Control-Allow-Origin") != wantOrigin {
				t.Errorf("%s returned %d %v, want %d, JSON and origin %q", a, w.Code, w.Header(), status, wantOrigin)
			}
			var doc object
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			checkPrivate(t, doc)
			answers = append(answers, doc)
		}
	}
	return answers
}

func checkPrivate(t *testing.T, value any) {
	switch v := value.(type) {
	case object:
		for k, x := range v {
			switch k {
			case "origin", "external_demand", "season_generator", "chat_gateway", "project_workload", "client":
				t.Fatalf("private field %s", k)
			}
			checkPrivate(t, x)
		}
	case []any:
		for _, x := range v {
			checkPrivate(t, x)
		}
	case string:
		if strings.Contains(v, "private-client") {
			t.Fatal("client disclosed")
		}
	}
}

func TestProofReplay(t *testing.T) {
	for _, name := range []string{
		"normal", "mute", "truncated", "late", "changed", "stale", "light", "partial",
		"balances", "unread", "origin", "wildcard", "slow", "moving", "delta", "rollback",
		"mismatch", "unwind", "presence", "empty", "bad_chain", "clock", "duplicate",
	} {
		t.Run(name, func(t *testing.T) {
			r := replayScenario(t, name)
			checkReplay(t, name, r.run(t, name))
		})
	}
}

func replayScenario(t *testing.T, name string) *recording {
	t.Helper()
	r := sample()
	second := "2 " + jobsPath + "job?pagination.limit=500&pagination.key=%2B%2F%3D"
	switch name {
	case "moving":
		r.PublicRPC = true
		r.put(jobsPath+"audit_deferred", object{}, object{"audits_opened": "1"}, object{"audits_opened": "1"}, object{"audits_opened": "2"})
	case "delta", "rollback":
		r.put("/status", status(2), status(2), status(3))
		r.put(nodeStatus, object{"height": 1}, object{"height": 2}, object{"height": 2}, object{"height": 3}, nil)
		r.put(blocks+"3", object{"block": object{"header": header(3)}})
		r.put("/header?height=3", result(object{"header": header(3)}))
		r.put("/block_results?height=3", result(object{"height": "3", "txs_results": nil, "finalize_block_events": []object{event("job_deleted", "job_id", "4")}}))
		for key, v := range maps.Clone(r.Records) {
			if strings.HasPrefix(key, "2 ") {
				r.Records["3"+key[1:]] = v
			}
		}
		page := slices.Clone(r.Records[second][0].(object)["job"].([]object))
		r.put("3"+second[1:], object{"job": slices.Delete(page, 1, 2), "pagination": object{}})
		r.Actions = []string{"build", "/proof", "+30", "build", "/proof"}
		if name == "rollback" {
			r.put("/status", status(2), status(2), status(3), status(3), status(2))
			r.Actions = append(r.Actions, "+30", "build", "/proof")
		}
	case "mismatch":
		r.put("2 "+jobsPath+"audit_deferred", object{"audits_opened": "12"})
	case "unwind":
		r.Records[second][0].(object)["job"].([]object)[1]["state"] = "open+resolved+unwound"
	case "presence":
		r.put("2 "+jobsPath+"params", object{"params": object{"audit_min_quorum": "2", "avail_epoch_blocks": "1"}})
		for _, id := range []string{"a", "b"} {
			key := "miner_last_present_epoch/value/" + id
			q := url.Values{"path": {strconv.Quote("/store/jobs/key")}, "data": {"0x" + hex.EncodeToString([]byte(key))}, "height": {"2"}}
			r.put("/abci_query?"+q.Encode(), result(object{"response": object{"key": base64.StdEncoding.EncodeToString([]byte(key)), "height": "2", "value": "AAAAAAAAAAI="}}))
		}
	case "empty":
		r.put("2 "+jobsPath+"job?pagination.limit=500", object{"pagination": object{}})
		r.put("2 "+jobsPath+"audit_deferred", object{})
	case "bad_chain":
		r.put(blocks+"2", object{"block": object{"header": header(3)}})
	case "clock":
		r.Actions = []string{"build", "+-300", "/proof"}
	case "duplicate":
		r.put(jobsPath+"commit?pagination.limit=500", object{"commit": []object{{"job_id": "1__a"}, {"job_id": "1__a"}}, "pagination": object{}})
	case "mute":
		r.put("/status", nil)
	case "truncated", "late":
		r.put(second, r.Records[second][0], name)
		r.Actions = []string{"build", "+1", "build", "/proof", "+100", "build", "/proof"}
	case "changed":
		r.put(second, r.Records[second][0], object{"job": []object{{"job_id": "4", "state": "open"}}, "pagination": object{}})
		r.put(nodeStatus, object{"height": 1}, object{"height": 2}, object{"height": 1}, object{"height": 2})
		r.Actions = []string{"build", "/proof", "build", "/proof"}
	case "stale":
		r.Actions = []string{"build", "+299", "/proof", "+1", "/proof"}
	case "light":
		r.put("/status", status(2), status(2), status(3))
		r.Actions = []string{"build", "+20", "light", "/proof", "+300", "/proof"}
	case "partial":
		r.put(jobsPath+"commit?pagination.limit=500", object{"commit": []object{}})
		r.put(jobsPath+"miner?pagination.limit=500", nil)
		r.put("2 "+jobsPath+"miner?pagination.limit=500", nil) // Go lists the miners once, at the height of the jobs
		r.put("2 "+jobsPath+"audit_deferred", nil)
		r.put("/block_results?height=1", nil)
	case "balances", "unread":
		r.balances(t)
		if name == "unread" {
			r.put("2 "+supplyPath, object{"amount": object{"denom": "udndr", "amount": "-1"}})
		}
	case "origin":
		r.Origin = "https://two.evil"
	case "wildcard":
		r.Cors = "*"
	case "slow":
		r.Elapsed = 201.24
	}
	return r
}

func checkReplay(t *testing.T, name string, docs []object) {
	t.Helper()
	check := func(index int, field string, want any) {
		t.Helper()
		var got any = docs[index]
		for _, part := range strings.Split(field, ".") {
			var ok bool
			got, ok = obj(got)[part]
			if !ok {
				t.Fatalf("reply %d lacks %s", index, field)
			}
		}
		if got != want {
			t.Errorf("reply %d %s = %v, want %v", index, field, got, want)
		}
	}
	switch name {
	case "balances", "unread":
		supply, pockets := "999999999999999999999784", "316"
		if name == "unread" {
			supply, pockets = "?", "?"
		}
		check(0, "circulating_udndr", supply)
		check(1, "pockets_total_udndr", pockets)
		check(2, "circulating_udndr", supply)
	case "truncated", "late":
		for i := range docs {
			check(i, "refresh.current", false)
			check(i, "refresh.reason", "list-job unreadable or incomplete")
			check(i, "refresh.failing_since", 1700000001.0)
			check(i, "jobs.total", 8.0)
			check(i, "chain.stale", nil)
		}
	case "changed", "delta", "rollback":
		check(0, "jobs.total", 8.0)
		if name == "changed" {
			check(1, "jobs.total", 4.0)
		} else {
			check(1, "jobs.total", 7.0)
			check(1, "height", 3.0)
		}
		if name == "rollback" {
			check(2, "jobs.total", 8.0)
			check(2, "height", 2.0)
		}
	case "stale", "light":
		check(0, "chain.stale", false)
		check(1, "chain.stale", nil)
		if name == "light" {
			check(0, "chain.height", 3.0)
			check(0, "height", 2.0)
		}
	case "clock":
		check(0, "chain.stale", nil)
	default:
		check(0, "refresh.current", false)
		check(1, "refresh.current", name != "mute" && name != "bad_chain")
		check(2, "refresh.current", name != "mute" && name != "bad_chain")
		check(3, "status", "ok")
		check(4, "error", "not found")
		check(5, "error", "not found")
		switch name {
		case "normal", "duplicate", "origin", "wildcard":
			check(1, "jobs.total", 8.0)
			check(1, "audit_outcomes.sum_ok", true)
			check(1, "audit_outcomes.verified", 2.0)
		case "mute", "bad_chain":
			check(1, "refresh.snapshot_generated_at", nil)
		case "slow":
			check(1, "refresh.slow_build", true)
			check(1, "refresh.gap_s", 805.0)
		case "partial":
			check(1, "miners.registered", nil)
			check(1, "audit_health.last_24h", nil)
			check(1, "audit_outcomes.audits_opened", nil)
		case "presence":
			check(1, "audit_health.judges_present", 2.0)
			check(1, "audit_health.below_quorum", false)
		case "empty":
			check(1, "jobs.total", 0.0)
			check(1, "audit_outcomes.verified", 0.0)
		case "moving", "mismatch", "unwind":
			check(1, "audit_outcomes.verified", nil)
			check(1, "audit_outcomes.unmeasured_reason", map[string]string{
				"moving":   "the chain moved during the read",
				"mismatch": "the classes do not add up to audits_opened",
				"unwind":   "unwind origin unreadable",
			}[name])
		}
	}
}

func (r *recording) balances(t *testing.T) {
	r.Actions = []string{"/supply?x", "/pockets", "/supply"}
	r.put(blocks+"latest", object{"block": object{"header": header(2)}})
	r.put("2 "+supplyPath, object{"amount": object{"denom": "udndr", "amount": "1000000000000000000000000"}})
	r.put("2 /cosmos/distribution/v1beta1/community_pool", object{"pool": []object{{"denom": "udndr", "amount": "45.812"}}})
	r.put("2 /dendra/emission/v1/pools", object{"reserve": "10", "work_pool": "1", "avail_pool": "2"})
	r.put("2 "+jobsPath+"pools", object{"pools": object{"treasury": "13"}})
	addrs := []string{}
	accounts := []object{}
	for i := 0; i < 5; i++ {
		a := "dendra1" + strings.Repeat(string(rune('a'+i)), 38)
		addrs = append(addrs, a)
		coin := func(n string) object { return object{"denom": "udndr", "amount": n} }
		r.put("2 /cosmos/bank/v1beta1/balances/"+a+"/by_denom?denom=udndr", object{"balance": coin("51")})
		if i == 0 {
			r.put("2 /cosmos/auth/v1beta1/module_accounts/emission", object{"account": object{"name": "emission", "base_account": object{"address": a}}})
			continue
		}
		r.put("2 /cosmos/staking/v1beta1/delegations/"+a+"?pagination.limit=1000", object{
			"delegation_responses": []object{{"delegation": object{"delegator_address": a}, "balance": coin("3")}},
			"pagination":           object{},
		})
		r.put("2 /cosmos/staking/v1beta1/delegators/"+a+"/unbonding_delegations?pagination.limit=1000", object{
			"unbonding_responses": []object{{"delegator_address": a, "entries": []object{{"balance": "1"}}}},
			"pagination":          object{},
		})
		if i == 4 {
			continue
		}
		acc := object{"@type": vestingType, "base_vesting_account": object{"base_account": object{"address": a}, "original_vesting": []object{coin("10")}, "delegated_vesting": []object{}, "end_time": "1700000010"}, "start_time": "1699999990", "vesting_periods": []object{{"length": "5", "amount": []object{coin("4")}}, {"length": "15", "amount": []object{coin("6")}}}}
		accounts = append(accounts, acc)
		r.put("2 /cosmos/auth/v1beta1/accounts/"+a, object{"account": acc})
		r.put("2 /cosmos/bank/v1beta1/spendable_balances/"+a+"/by_denom?denom=udndr", object{"balance": coin("2")})
	}
	gen := object{"chain_id": "dendra", "app_state": object{"auth": object{"accounts": accounts}, "emission": object{"params": object{"project_addresses": addrs[1:]}}, "jobs": object{"params": object{"team_address": addrs[1]}}, "genutil": object{"gen_txs": []object{{"body": object{"messages": []object{{"@type": "/cosmos.staking.v1beta1.MsgDelegate", "delegator_address": addrs[3]}}}}}}}}
	data, _ := json.Marshal(gen)
	r.Genesis = filepath.Join(t.TempDir(), "genesis.json")
	if err := os.WriteFile(r.Genesis, data, 0600); err != nil {
		t.Fatal(err)
	}
}
