package main

import (
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func originRecording(ids ...string) *recording {
	r := sample()
	count := func(query string, n int) {
		blocks := []object{}
		if n > 0 {
			blocks = append(blocks, object{"block": object{"header": header(2)}})
		}
		path := "/block_search?page=1&per_page=1&query=" + url.QueryEscape(strconv.Quote(query))
		r.put(path, result(object{"total_count": n, "blocks": blocks}))
	}
	count("block.height = 2", 1)
	count("audit_retention_unwound.job_id EXISTS AND block.height <= 2", 1)
	count("audit_retention_unwound.age_blocks >= 0 AND block.height <= 2", 1)
	count("audit_draw_deferred.job_id='a' AND block.height <= 2", 0)
	count("audit_draw_deferred.job_id='b' AND block.height <= 2", 1)
	for _, start := range []string{"0", "2"} {
		query := `"audit_draw_deferred.unwound > 0 AND block.height > ` + start + ` AND block.height <= 2"`
		blocks := []object{}
		if start == "0" {
			blocks = append(blocks, object{"block": object{"header": header(2)}})
		}
		path := "/block_search?order_by=%22asc%22&page=1&per_page=100&query=" + url.QueryEscape(query)
		r.put(path, result(object{"total_count": len(blocks), "blocks": blocks}))
	}
	events := []object{event("audit_draw_deferred", "unwound", "1")}
	for _, id := range ids {
		events = append(events, event("audit_retention_unwound", "job_id", id))
	}
	r.put("/block_results?height=2", result(object{"height": "2", "finalize_block_events": events}))
	return r
}

func TestOriginEvidence(t *testing.T) {
	jobs := []job{
		{id: "a", texts: &texts{state: "resolved+unwound"}},
		{id: "b", texts: &texts{state: "unwound+resolved"}},
		{id: "c'", texts: &texts{state: "resolved+unwound"}},
		{id: "d", texts: &texts{state: "disputed+unwound+resolved"}},
	}
	s, p := originRecording("b", "a", "c'", "d", "a").service()
	if u := s.readOrigins(t.Context(), jobs[3:], 0, 0); u == nil || len(p.reads) != 0 {
		t.Fatal("disputed unwind needed an index")
	}
	for range 2 {
		u := s.readOrigins(t.Context(), jobs, 2, 2)
		if u == nil || u.unknown != 1 || !reflect.DeepEqual(u.never, set{"a": true}) {
			t.Fatalf("origins %+v, requests %v", u, p.reads)
		}
	}
	if s.origins.bytes != 5 || s.origins.through != 2 || len(s.origins.drawn) != 2 || p.reads["/block_results?height=2"] != 1 {
		t.Fatalf("cached evidence %+v", s.origins)
	}
	for path, n := range p.reads {
		if strings.Contains(path, "job_id%3D") && n != 1 {
			t.Errorf("repeated lookup %s", path)
		}
	}
	if s.readOrigins(t.Context(), jobs, 3, 2) != nil {
		t.Error("accepted a listing above the tip")
	}
}

func TestInvalidOriginBlock(t *testing.T) {
	jobs := []job{{id: "a", texts: &texts{state: "resolved+unwound"}}}
	for _, r := range []*recording{originRecording(), originRecording(strings.Repeat("x", 4097))} {
		s, _ := r.service()
		if s.readOrigins(t.Context(), jobs, 2, 2) != nil || s.origins.through != 0 || s.origins.bytes != 0 {
			t.Fatal("retained invalid evidence")
		}
	}
	r := originRecording("a")
	events := []object{
		event("audit_draw_deferred", "unwound", "1", "unwound", "1"),
		event("audit_retention_unwound", "job_id", "a"),
	}
	r.put("/block_results?height=2", result(object{"height": "2", "finalize_block_events": events}))
	s, _ := r.service()
	if s.readOrigins(t.Context(), jobs, 2, 2) != nil {
		t.Fatal("accepted duplicate attributes")
	}
}

func TestAuditCutoffAndResume(t *testing.T) {
	r := sample()
	r.put("socket /status", status(3))
	for i, stamp := range []string{"2024-01-01T00:00:00Z", "2024-01-01T00:00:01Z", "2024-01-02T00:00:01Z"} {
		h := header(i + 1)
		h["time"] = stamp
		r.put(fmt.Sprintf("/header?height=%d", i+1), result(object{"header": h}))
	}
	jobs := []job{
		{id: "1", texts: &texts{judge: "z", embed: "e"}},
		{id: "2", texts: &texts{judge: "a", embed: "x"}},
	}
	s, p := r.service()
	if d, ok := s.readWindow(t.Context(), jobs, 3, nil); d != nil || ok || s.auditWindow.through != 2 {
		t.Fatalf("bad third block: %v %v", d, ok)
	}
	events := []object{
		event("audit_retention_unwound", "job_id", "a"),
		event("audit_retention_unwound", "job_id", "a"),
		event("audit_draw_deferred", "job_id", "1", "floor", "2147483647", "eligibles", "8"),
	}
	r.put("/block_results?height=3", result(object{"height": 3, "txs_results": nil, "finalize_block_events": events}))
	d, ok := s.readWindow(t.Context(), jobs, 3, set{"a": true})
	want := object{
		"from_height": int64(2), "through_height": int64(3), "ends_at_epoch": int64(1704153601),
		"unwound_without_jury": 1,
		"eligible_by_model": []object{
			{"judge_model": "a", "embedding_model": "x", "eligible": nil, "quorum_required": nil},
			{"judge_model": "z", "embedding_model": "e", "eligible": int64(8), "quorum_required": nil},
		},
		"seats_assigned": 2, "seats_committed": 1, "seats_revealed": 1,
		"verdicts": object{"valid": 1, "invalid": 0, "abstained": 0},
	}
	if !ok || !reflect.DeepEqual(d, want) || p.reads["/block_results?height=1"] != 0 || p.reads["/block_results?height=2"] != 1 {
		t.Fatalf("window %v, reads %v", d, p.reads)
	}
	d, ok = s.readWindow(t.Context(), jobs, 2, nil)
	if !ok || d["from_height"] != int64(1) || d["unwound_without_jury"] != nil || s.auditWindow.through != 2 {
		t.Fatalf("rewind: %v", d)
	}
}

func TestAuditLimits(t *testing.T) {
	s, _ := sample().service()
	if d, ok := s.readWindow(t.Context(), nil, 4, nil); d != nil || !ok {
		t.Fatalf("lag: %v %v", d, ok)
	}
	jobs := make([]job, 4097)
	for i := range jobs {
		jobs[i] = job{texts: &texts{judge: strconv.Itoa(i), embed: "e"}}
	}
	if _, ok := s.readWindow(t.Context(), jobs, 2, nil); ok {
		t.Fatal("accepted too many model pairs")
	}
	s.auditWindow = window{chain: "a", through: 1, blocks: map[int64]tally{}, bytes: 16 << 20}
	if _, ok := s.readWindow(t.Context(), nil, 2, nil); ok || s.auditWindow.bytes != 0 || s.auditWindow.blocks != nil {
		t.Fatal("kept an oversized window")
	}
}

func TestOriginChecksHeight(t *testing.T) {
	jobs := []job{{id: "a", texts: &texts{state: "resolved+unwound"}}}
	for _, height := range []any{"1", "3", nil, "2junk", "18446744073709551616"} {
		r := originRecording("a")
		block := r.Records["/block_results?height=2"][0].(object)["result"].(object)
		block["height"] = height
		s, p := r.service()
		if u := s.readOrigins(t.Context(), jobs, 2, 2); u != nil || s.origins.through != 0 || len(s.origins.noSeed) != 0 || s.origins.bytes != 0 {
			t.Errorf("height %v supplied evidence or advanced the cache: %+v", height, s.origins)
		}
		block["height"] = "2"
		u := s.readOrigins(t.Context(), jobs, 2, 2)
		if u == nil || !u.never["a"] || p.reads["/block_results?height=2"] != 2 {
			t.Errorf("did not retry requested height after %v", height)
		}
	}
}

func TestOriginChecksChain(t *testing.T) {
	jobs := []job{{id: "a", texts: &texts{state: "resolved+unwound"}}}
	for _, source := range []string{"status", "block", "both"} {
		r := originRecording("a")
		if source != "block" {
			status := r.Records["socket /status"][0].(object)["result"].(object)
			status["node_info"] = object{"network": "other"}
		}
		if source != "status" {
			for path, ans := range r.Records {
				if strings.HasPrefix(path, "/block_search?order_by=") || source == "both" && strings.HasPrefix(path, "/block_search?") {
					blocks := ans[0].(object)["result"].(object)["blocks"].([]object)
					for _, row := range blocks {
						row["block"].(object)["header"].(object)["chain_id"] = "other"
					}
				}
			}
		}
		s, p := r.service()
		if s.readOrigins(t.Context(), jobs, 2, 2) != nil || s.origins.through != 0 || p.reads["/block_results?height=2"] != 0 {
			t.Errorf("used another network's %s", source)
		}
	}
}

func TestAuditRejectsOverflowHeights(t *testing.T) {
	const high = 9223372036854775807
	r := sample()
	r.put("/header?height=9223372036854775807", result(object{"header": object{
		"chain_id": "dendra", "time": "2024-01-02T00:00:01Z", "height": "9223372036854775808",
	}}))
	s, _ := r.service()
	if _, ok := s.reader.auditTime(t.Context(), high); ok {
		t.Error("accepted overflowing header height")
	}
	block := object{"height": "9223372036854775808", "txs_results": nil, "finalize_block_events": nil}
	if _, ok := tallyBlock(block, high, nil); ok {
		t.Error("accepted overflowing block height")
	}
	path := "/abci_query?data=0x61&height=9223372036854775807&path=%22%2Fstore%2Fjobs%2Fkey%22"
	r.put(path, result(object{"response": object{"height": "9223372036854775808", "key": "YQ==", "value": "AAAAAAAAAAI="}}))
	if _, _, ok := s.reader.stored(t.Context(), "a", high); ok {
		t.Error("accepted overflowing query height")
	}
}

func TestOriginSearchConfirmsTip(t *testing.T) {
	jobs := []job{{id: "a", texts: &texts{state: "resolved+unwound"}}}
	for _, h := range []object{header(1), {"height": "2", "chain_id": "other"}} {
		r := originRecording("a")
		path := "/block_search?page=1&per_page=1&query=%22block.height+%3D+2%22"
		r.put(path, result(object{"total_count": 1, "blocks": []object{{"block": object{"header": h}}}}))
		s, _ := r.service()
		if s.readOrigins(t.Context(), jobs, 2, 2) != nil || s.origins.through != 0 {
			t.Errorf("counted an unrelated tip: %v", h)
		}
	}
}
