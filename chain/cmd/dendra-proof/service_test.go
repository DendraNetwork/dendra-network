package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSettings(t *testing.T) {
	for _, c := range []struct {
		name, value string
		valid       bool
	}{
		{"STALE_S", "59", false}, {"STALE_S", "60", true}, {"STALE_S", "86401", false}, {"STALE_S", "99.5", false},
		{"REFRESH_S", "1", true}, {"REFRESH_S", "1.5", true}, {"REFRESH_S", "NaN", false}, {"REFRESH_S", "86401", false}, {"REFRESH_S", "", false},
		{"CHAIN_REFRESH_S", "4", false}, {"CHAIN_REFRESH_S", "150.1", false}, {"CHAIN_REFRESH_S", "30", true},
		{"PORT", "65536", false}, {"PUBLIC_ORIGIN", "1", false}, {"TIMING_BUDGET", "oops", false},
	} {
		key := "DENDRA_PROOF_" + c.name
		_, err := settings(func(s string) (string, bool) { return c.value, s == key })
		if (err == nil) != c.valid || err != nil && !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%q: %v", key, c.value, err)
		}
	}
	for _, v := range []string{"4", "3601", "Inf"} {
		if _, err := settings(func(k string) (string, bool) { return v, k == "DENDRA_SUPPLY_TTL_S" }); err == nil {
			t.Errorf("accepted TTL %s", v)
		}
	}
	cfg, err := settings(func(k string) (string, bool) { return "tcp://node:26757", k == "DENDRA_NODE" })
	if err != nil || cfg.rpc != "http://node:26757" || cfg.rest != "http://node:1317" || cfg.stale != 300 || cfg.refresh != 15 || cfg.chainRefresh != 30 || cfg.ttl != 15 || cfg.port != 8090 || cfg.host != "127.0.0.1" || cfg.timing != 12 {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestReadBounds(t *testing.T) {
	for _, c := range []struct {
		body    string
		heights []string
		ok      bool
	}{
		{"{}", []string{"2"}, true}, {"{}", nil, false}, {"{}", []string{"2", "3"}, false},
		{"{}{}", []string{"2"}, false}, {"{}" + strings.Repeat(" ", 512<<10), []string{"2"}, false},
	} {
		s, _ := sample().service()
		s.reader.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
			if _, ok := req.Context().Deadline(); !ok {
				t.Fatal("request without deadline")
			}
			h := http.Header{}
			for _, v := range c.heights {
				h.Add("X-Cosmos-Block-Height", v)
			}
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(c.body))}, nil
		})
		if (s.reader.restDoc(t.Context(), "/", 2, 5) != nil) != c.ok {
			t.Errorf("length %d, heights %v", len(c.body), c.heights)
		}
	}
}

func TestStop(t *testing.T) {
	s, _ := sample().service()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan bool, 2)
	s.reader.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		started <- true
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	done := make(chan bool)
	go func() { s.runReaders(ctx); close(done) }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("reader did not start")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reader outlived shutdown")
	}
}

func TestIncremental(t *testing.T) {
	r := sample()
	r.put("socket /status", status(21))
	s, p := r.service()
	ctx := t.Context()
	before := s.listJobs(ctx, 2)
	if len(before) != 8 {
		t.Fatalf("full listing has %d jobs", len(before))
	}
	r.put("/block_results?height=3", result(object{"height": "3", "finalize_block_events": []object{event("job_deleted", "job_id", "2"), event("audit_expired", "job_id", "3")}, "txs_results": []object{{"code": 0}}}))
	r.put("/cosmos/tx/v1beta1/txs/block/3?pagination.limit=500", object{"block": object{"header": header(3), "data": object{"txs": []string{"one"}}}, "txs": []object{{"body": object{"messages": []object{{"@type": "/dendra.jobs.v1.MsgOpenJob", "job_id": "10"}}}}}, "pagination": object{"total": "1"}})
	full := []object{}
	for _, id := range []string{"0", "1", "10", "3", "4", "5", "6", "7"} {
		var row object
		for _, a := range []string{"", "&pagination.key=%2B%2F%3D"} {
			for _, j := range r.Records["2 "+jobsPath+"job?pagination.limit=500"+a][0].(object)["job"].([]object) {
				if j["job_id"] == id {
					row = j
				}
			}
		}
		if id == "10" || id == "3" {
			row = object{"job_id": id, "state": "open"}
			r.put("3 "+jobsPath+"job/"+id, object{"job": row})
		}
		full = append(full, row)
	}
	key := "3 " + jobsPath + "job?pagination.limit=500"
	r.put(key, object{"job": full, "pagination": object{}})
	actual := s.listJobs(ctx, 3)
	if p.reads[key] != 0 || p.reads["3 "+jobsPath+"job/10"] != 1 {
		t.Fatalf("unexpected reads %v", p.reads)
	}
	other, _ := r.service()
	want := other.listJobs(ctx, 3)
	if !reflect.DeepEqual(actual, want) {
		t.Fatalf("delta of %d jobs, full listing of %d: they differ", len(actual), len(want))
	}
	for h := 4; h <= 20; h++ {
		r.put(fmt.Sprint("/block_results?height=", h), result(object{"height": h, "finalize_block_events": nil, "txs_results": nil}))
		r.put(fmt.Sprint(h)+" "+jobsPath+"job?pagination.limit=500", object{"job": full, "pagination": object{}})
		if len(s.listJobs(ctx, int64(h))) != 8 {
			t.Fatal("missing rows")
		}
	}
	if p.reads["18 "+jobsPath+"job?pagination.limit=500"] == 0 {
		t.Fatal("no periodic full reading")
	}
	r.put("/block_results?height=21", result(object{"height": 20, "finalize_block_events": nil, "txs_results": nil}))
	if s.listJobs(ctx, 21) != nil || p.reads["21 "+jobsPath+"job?pagination.limit=500"] != 1 {
		t.Fatal("did not fall back on a gap")
	}
}
