package workloadbudget

import (
	"encoding/json"
	"testing"
)

func TestDeclarationReceiptChargesOnlyGas(t *testing.T) {
	var receipt Receipt
	err := json.Unmarshal([]byte(`{"height":"12","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":"client"},{"key":"amount","value":"7udndr"}]}],"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeclareUnserved","creator":"client","job_id":"job"}]}}}`), &receipt)
	if err != nil {
		t.Fatal(err)
	}
	h := History{Receipts: []Receipt{receipt}}
	if err := h.pendingCost("client", "job"); err != nil || h.Cost != 7 || h.Settled {
		t.Fatalf("declaration cost=%d, settled=%t, err=%v", h.Cost, h.Settled, err)
	}
	if ids := receipt.workloadJobs("client"); len(ids) != 1 || ids[0] != "job" {
		t.Fatalf("declaration absent from the job index: %q", ids)
	}
}
