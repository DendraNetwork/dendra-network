package main

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/cosmos/cosmos-sdk/types/query"
)

func TestTuningOutsideDraw(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		state                            string
		last, registered, window, freeze uint64
		want                             bool
	}{
		{"first start", identity.RegistryAbsent, 0, 0, 0, 0, true},
		{"unread", identity.RegistryUnread, 7, 500, 100, 940, false},
		{"just stopped", identity.RegistryPresent, 9, 500, 100, 940, false},
		{"previous window", identity.RegistryPresent, 8, 500, 100, 940, false},
		{"newcomer", identity.RegistryPresent, 6, 800, 100, 940, false},
		{"no presence filter", identity.RegistryPresent, 2, 100, 0, 940, false},
		{"missing proof", identity.RegistryPresent, 0, 500, 100, 940, false},
		{"missing registration", identity.RegistryPresent, 6, 0, 100, 940, false},
		{"old draw still open", identity.RegistryPresent, 7, 500, 100, 899, false},
		{"paid dispute", identity.RegistryPresent, 7, 500, 100, 899, false},
		{"our pending job", identity.RegistryPresent, 7, 500, 100, 940, false},
		{"at the first safe freeze", identity.RegistryPresent, 7, 500, 100, 900, true},
		{"unknown freeze", identity.RegistryPresent, 7, 500, 100, 0, false},
		{"unread second page", identity.RegistryPresent, 7, 500, 100, 940, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(path string, key []byte) []byte {
				switch path {
				case "/dendra.jobs.v1.Query/GetAvailChallenge":
					raw, _ := (&jobs.QueryGetAvailChallengeResponse{AvailEpochBlocks: tc.window}).Marshal()
					return raw
				case "/dendra.jobs.v1.Query/ListJob":
					var req jobs.QueryAllJobRequest
					if req.Unmarshal(key) != nil || req.Pagination == nil {
						t.Fatal("missing job request")
					}
					if len(req.Pagination.Key) == 0 {
						raw, _ := (&jobs.QueryAllJobResponse{Job: []jobs.Job{{JobId: "done", State: "open+paid"}}, Pagination: &query.PageResponse{NextKey: []byte("next")}}).Marshal()
						return raw
					}
					if string(req.Pagination.Key) != "next" || tc.name == "unread second page" {
						return nil
					}
					job := jobs.Job{JobId: "waiting", State: "open"}
					if tc.name == "paid dispute" {
						job.State = "open+paid+disputed"
					}
					if tc.name == "our pending job" {
						job.MinerId = "miner"
					}
					raw, _ := (&jobs.QueryAllJobResponse{Job: []jobs.Job{job}, Pagination: &query.PageResponse{}}).Marshal()
					return raw
				case "/store/jobs/key":
					n := map[string]uint64{"miner_registered_height/value/miner": tc.registered, "miner_last_present_epoch/value/miner": tc.last, "job_pool_freeze_height/value/waiting": tc.freeze}[string(key)]
					if n > 0 {
						return binary.BigEndian.AppendUint64(nil, n)
					}
				}
				return nil
			}
			if got := outsideDraw(tc.state, "miner", 950, read); got != tc.want {
				t.Fatalf("outside draw: %v", got)
			}
		})
	}
}

func TestTuningSnapshot(t *testing.T) {
	const reply = `{"result":{"response":{"code":0,"height":"123","key":"aw==","value":"dg=="}}}`
	read := func(b string) string {
		return string(tuningValue([]byte(b), "123", "/store/jobs/key", []byte("k")))
	}
	if read(reply) != "v" {
		t.Fatal("the pinned reading failed")
	}
	for field, other := range map[string]string{"123": "124", "aw==": "YQ==", "dg==": "?", ":0": ":1"} {
		if read(strings.Replace(reply, field, other, 1)) != "" {
			t.Errorf("trusted a changed %s", field)
		}
	}
}
