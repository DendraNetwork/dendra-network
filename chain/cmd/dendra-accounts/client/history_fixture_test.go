package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// searchedBlocks returns the first and last block of a search of the signer's debits.
func searchedBlocks(t testing.TB, r *http.Request) (first, last int64) {
	t.Helper()
	query, signer := r.URL.Query().Get("query"), "coin_spent.spender='"+testAddress+"' AND "
	if _, err := fmt.Sscanf(query, signer+"tx.height = %d", &first); err == nil {
		return first, first
	}
	if _, err := fmt.Sscanf(query, signer+"tx.height >= %d AND tx.height <= %d", &first, &last); err != nil {
		t.Errorf("unbound history query %q: %v", query, err)
	}
	return first, last
}

// searched leaves in a search answer the receipts of the blocks asked for, as the index does.
func searched(t testing.TB, r *http.Request, answer string) string {
	t.Helper()
	first, last := searchedBlocks(t, r)
	var all struct {
		Total int               `json:"total,string"`
		Rows  []json.RawMessage `json:"tx_responses"`
	}
	if err := json.Unmarshal([]byte(answer), &all); err != nil {
		t.Error(err)
	}
	found := []json.RawMessage{}
	for _, raw := range all.Rows {
		var row struct{ Height json.Number }
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Error(err)
		}
		if at, _ := row.Height.Int64(); at < first || at > last {
			all.Total--
		} else {
			found = append(found, raw)
		}
	}
	all.Rows = found
	raw, err := json.Marshal(all)
	if err != nil {
		t.Error(err)
	}
	return string(raw)
}
