package main

import (
	"encoding/json"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestStatusKeepsNumericCodes(t *testing.T) {
	d := &status.Document{Blocks: map[string]json.RawMessage{
		"registration": json.RawMessage(`{"state":"deferred","reason":9007199254740993}`),
		"kit":          json.RawMessage(`{"status":{"kit_behind":false,"kit_latest":true}}`),
	}}
	if got := registrationWord(d); got != "deferred:9007199254740993" {
		t.Errorf("registration = %q", got)
	}
	if got := kitLine(d); got != "false " {
		t.Errorf("kit = %q", got)
	}
	d.Blocks["identity"] = json.RawMessage(`{"identity_mismatch":{"operator":false}}`)
	if got := registrationWord(d); got != "unread" {
		t.Errorf("invalid operator gave %q", got)
	}
}

func TestDisputeHeightsRejectBadInput(t *testing.T) {
	for _, bad := range []any{false, nil, json.Number("2.7"), "-1", "9223372036854775808"} {
		row := object{"job_id": "j", "state": "disputed", "miner_id": "m", "disputeHeight": bad}
		if _, err := judgeJobOf(row, "list-job", false); bad != "-1" && err == nil {
			t.Errorf("read height %v", bad)
		}
	}
}

func TestImportedDisputeEpochs(t *testing.T) {
	w := judgeWorker{options: judgeOptions{epoch: 100}}
	for _, tc := range []struct {
		raw    any
		height int
		epochs [2]int
	}{
		{"-101", -101, [2]int{-2, -1}},
		{json.Number("-100"), -100, [2]int{-1, 0}},
		{"-1", -1, [2]int{-1, 0}},
		{"0", 0, [2]int{0, 1}},
		{"201", 201, [2]int{2, 3}},
	} {
		row := object{"job_id": "j", "state": "disputed", "miner_id": "m", "dispute_height": tc.raw}
		j, err := judgeJobOf(row, "get-job", false)
		if err != nil || j.height != tc.height || w.markerEpochs(judgeObservation{judgeJob: j}) != tc.epochs {
			t.Errorf("dispute height %v gave %v, %v", tc.raw, j, err)
		}
	}
}

func TestAmbiguousDisputeHeight(t *testing.T) {
	row := object{"job_id": "j", "state": "disputed", "miner_id": "m", "dispute_height": "1", "disputeHeight": "2"}
	if _, err := judgeJobOf(row, "list-job", false); err == nil {
		t.Fatal("accepted conflicting heights")
	}
}

func TestJobBeforeAnyDispute(t *testing.T) {
	row, err := wire.Parse([]byte(`{"job_id":"job1","client":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","fee":"100","state":"open"}`))
	if err != nil {
		t.Fatal(err)
	}
	j, err := judgeJobOf(row, "list-job", false)
	if err != nil || j.id != "job1" || j.height != 0 || j.disputed {
		t.Fatal(j, err)
	}
}
