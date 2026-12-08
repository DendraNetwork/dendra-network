package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommitPollSharedByWorkers(t *testing.T) {
	var reads atomic.Int64
	w := workload{cfg: config{rest: "http://chain.invalid", network: "fixture"}}
	w.http = workloadHTTP(roundTrip(func(r *http.Request) (*http.Response, error) {
		reads.Add(1)
		out := httptest.NewRecorder()
		switch r.URL.Path {
		case "/cosmos/base/tendermint/v1beta1/blocks/latest":
			fmt.Fprint(out, `{"block":{"header":{"height":"20","chain_id":"fixture"}}}`)
		case "/cosmos/tx/v1beta1/txs":
			if r.URL.Query().Get("query") == "message.action='/dendra.jobs.v1.MsgCreateCommit' AND tx.height = 20" {
				fmt.Fprint(out, `{"total":"1","tx_responses":[{"code":0,"height":"20","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateCommit","job_id":"w0123456789abcdef0123456789abcdef__primary"}]}}}]}`)
			} else {
				fmt.Fprint(out, `{"total":"0","tx_responses":[]}`)
			}
		default:
			t.Errorf("unexpected read %s", r.URL)
		}
		return out.Result(), nil
	}))
	now := time.Now()
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			head, jobs := w.recentCommits(t.Context(), now)
			if head != 20 || !jobs["w0123456789abcdef0123456789abcdef__primary"] {
				t.Error("worker did not see the shared commit")
			}
		})
	}
	group.Wait()
	if n := reads.Load(); n != 4 {
		t.Fatalf("32 workers made %d node reads, want one head and three heights", n)
	}
}

func TestCommitPollReadsNewHeights(t *testing.T) {
	var head int64
	var heights []int64
	w := workload{cfg: config{rest: "http://chain.invalid", network: "fixture"}}
	w.http = workloadHTTP(roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		if r.URL.Path == "/cosmos/base/tendermint/v1beta1/blocks/latest" {
			fmt.Fprintf(out, `{"block":{"header":{"height":"%d","chain_id":"fixture"}}}`, head)
			return out.Result(), nil
		}
		var height int64
		query := r.URL.Query().Get("query")
		const pattern = "message.action='/dendra.jobs.v1.MsgCreateCommit' AND tx.height = %d"
		if r.URL.Path != "/cosmos/tx/v1beta1/txs" {
			t.Fatalf("expected a single-height commit search, got %s", r.URL)
		}
		if _, err := fmt.Sscanf(query, pattern, &height); err != nil || query != fmt.Sprintf(pattern, height) || height < 1 {
			t.Fatalf("invalid commit search height in %q", query)
		}
		heights = append(heights, height)
		switch height {
		case 20, 22:
			fmt.Fprintf(out, `{"total":"1","tx_responses":[{"code":0,"height":"%d","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateCommit","job_id":"job__primary"}]}}}]}`, height)
		case 32:
			fmt.Fprint(out, `{"total":"101","tx_responses":[]}`)
		default:
			fmt.Fprint(out, `{"total":"0","tx_responses":[]}`)
		}
		return out.Result(), nil
	}))
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		head     int64
		heights  []int64
		matched  bool
		fallback bool
	}{
		{20, []int64{18, 19, 20}, true, false},
		{20, nil, true, false},
		{22, []int64{21, 22}, true, false},
		{30, nil, false, true},
		{31, []int64{31}, false, false},
		{32, []int64{32}, false, true},
		{33, []int64{33}, false, false},
	} {
		head, heights = tc.head, nil
		got, jobs := w.recentCommits(t.Context(), now)
		if got != head || !slices.Equal(heights, tc.heights) || jobs["job__primary"] != tc.matched || (jobs == nil) != tc.fallback {
			t.Fatalf("head %d: read heights %v, got head %d and jobs %v, want heights %v, matched %t, fallback %t", head, heights, got, jobs, tc.heights, tc.matched, tc.fallback)
		}
		now = now.Add(commitPollInterval)
	}
}
