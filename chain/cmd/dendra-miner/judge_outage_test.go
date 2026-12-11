package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

func TestUnreadableRelayCannotDecideAnOpenSeat(t *testing.T) {
	for _, reply := range []struct {
		name   string
		status int
		body   string
	}{
		{"server error", 503, `{"error":"unavailable"}`},
		{"unknown route", 404, `{"error":"route"}`},
		{"broken envelope", 200, `{"nonce":"00"}`},
		{"gateway page", 200, "unavailable"},
	} {
		t.Run(reply.name, func(t *testing.T) {
			f := reviewFake(t)
			f.set("height", 11)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			w := f.armedWorker(t.TempDir())
			w.options.grace = 1
			w.options.epoch = 600
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				rw.WriteHeader(reply.status)
				_, _ = rw.Write([]byte(reply.body))
			}))
			defer srv.Close()
			w.relay = srv.URL
			t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
			if err := w.pass(); err != nil {
				t.Fatal(err)
			}
			if f.read("seal-job1-audit-dm1juror") != "" || w.audits["job1"].misses != 0 {
				t.Fatal("unreadable relay counted as an absent reveal")
			}
			f.set("height", 18)
			if err := w.pass(); err != nil {
				t.Fatal(err)
			}
			f.set("height", 21)
			if err := w.pass(); err != nil {
				t.Fatal(err)
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
				t.Fatalf("outage through the seal deadline: vote %q", got)
			}
		})
	}
}

func TestPendingVoteSurvivesUnavailableRelay(t *testing.T) {
	f := reviewFake(t)
	f.set("height", 11)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(t.TempDir())
	w.relay = "http://127.0.0.1:1"
	w.audits["job1"] = &judgeAudit{vote: judgeTrue, abstainPending: true, abstainVote: sealbox.VoteAbstain}
	f.set("height", 18)
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	f.set("height", 21)
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("pending vote reopened as %q", got)
	}
}

func TestPendingVoteSealsDuringRetryDelay(t *testing.T) {
	f := reviewFake(t)
	f.set("height", 18)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(t.TempDir())
	w.audits["job1"] = &judgeAudit{next: time.Now().Add(time.Hour), vote: judgeTrue, abstainPending: true, abstainVote: sealbox.VoteAbstain}
	reviewPasses(t, f, w, 18, 21)
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("vote after retry delay = %q", got)
	}
}

func TestPartialNodeSnapshotPreservesUnrevealedVote(t *testing.T) {
	for _, page := range []string{
		`{"message":"node offline"}`,
		`{"job":[{}]}`,
		`{"pagination":{}}`,
		`{"job":[{"job_id":"job1","state":"paid"}]}`,
	} {
		t.Run(page, func(t *testing.T) {
			f := reviewFake(t)
			f.set("height", 11)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			w := f.worker(t.TempDir())
			w.send(sealedObservation(10, 0), judgeTrue, false)
			f.set("list-job", page)
			err := w.pass()
			if (page == `{"message":"node offline"}` || page == `{"job":[{}]}`) && err == nil {
				t.Error("accepted a malformed job page")
			}
			f.set("list-job", reviewListJob)
			reviewPasses(t, f, w, 21)
			if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
				t.Fatalf("vote after partial node snapshot = %q", got)
			}
		})
	}
}

func TestDisputedJobNeedsPrimary(t *testing.T) {
	f := reviewFake(t)
	for _, field := range []string{"", `,"miner_id":42`, `,"miner_id":" "`, `,"miner_id":"a/b"`} {
		f.set("list-job", `{"job":[{"job_id":"job1","state":"paid+disputed"`+field+`}]}`)
		w := f.armedWorker(t.TempDir())
		t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
		w.relay = absentRevealRelay(t)
		w.options.grace = 1
		f.set("height", 11)
		f.jury(false, 10, 1, 20, 30, "dm1juror")
		if err := w.pass(); err == nil || f.read("seal-job1-audit-dm1juror") != "" {
			t.Errorf("accepted disputed row with invalid primary %q", field)
		}
	}
}

func TestPrunedBacklogDoesNotDelayLiveReveal(t *testing.T) {
	f := reviewFake(t)
	f.set("height", 11)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(t.TempDir())
	w.send(sealedObservation(10, 0), judgeTrue, false)
	box, err := w.sealedBox()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 64 {
		if _, err := box.Create(w.seat(fmt.Sprintf("pruned-%d", i), sealbox.JuryAudit), sealbox.VoteValid); err != nil {
			t.Fatal(err)
		}
	}
	f.set("height", 21)
	f.set("calls.log", "")
	if err := w.sealedDuties([]judgeJob{{id: "job1", disputed: true}}); err != nil {
		t.Fatal(err)
	}
	calls := f.read("calls.log")
	before, _, revealed := strings.Cut(calls, "tx jobs reveal-verdict")
	if !revealed || strings.Contains(before, "-- pruned-") || strings.Count(calls, "-- pruned-") > 1 {
		t.Fatalf("orphan jury reads before reveal = %d, total = %d, revealed = %t", strings.Count(before, "-- pruned-"), strings.Count(calls, "-- pruned-"), revealed)
	}
}

func TestLiveRevealSwitchesFromSyncingRPC(t *testing.T) {
	f := reviewFake(t)
	f.set("height", 11)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	dir := t.TempDir()
	f.worker(dir).send(sealedObservation(10, 0), judgeTrue, false)
	w := f.worker(dir)
	local, remote := "tcp://127.0.0.1:1234", "https://rpc.example"
	w.chain.Node = remote
	choice := &chaincli.NodeChoice{Local: local, Remote: remote, ChainID: w.chain.ChainID, Status: func(string) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"node_info":{"network":"dendra-bench"},"sync_info":{"latest_block_height":"11","latest_block_time":%q,"catching_up":false}}`, time.Now().UTC().Format(time.RFC3339Nano))), nil
	}}
	chaincli.Choose(choice)
	t.Cleanup(func() { chaincli.Choose(nil) })
	if choice.Node() != local {
		t.Fatal("local RPC was not selected")
	}
	f.set("lagging", "1")
	f.set("height", 21)
	if err := w.sealedKeep(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("persisted reveal on the live RPC = %q", got)
	}
}

func TestPersistedRevealWaitsForLiveTip(t *testing.T) {
	f := reviewFake(t)
	f.set("height", 11)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	dir := t.TempDir()
	f.worker(dir).send(sealedObservation(10, 0), judgeTrue, false)
	w := f.worker(dir)
	f.set("height", 21)
	f.set("catching", "true")
	if err := w.sealedKeep(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "" {
		t.Fatalf("voted on a syncing RPC: %s", got)
	}
	f.set("catching", "false")
	if err := w.sealedKeep(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("vote after sync: %q", got)
	}
}
