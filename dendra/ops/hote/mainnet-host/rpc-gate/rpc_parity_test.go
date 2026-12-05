package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuditInterruptedReply(t *testing.T) {
	for _, complete := range []bool{true, false} {
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "2")
			if complete {
				fmt.Fprint(w, "{}")
			} else {
				fmt.Fprint(w, "{")
			}
		}))
		gate := httptest.NewServer(newGate(node.URL))
		resp, err := gate.Client().Get(gate.URL + "/status")
		var body []byte
		if err == nil {
			body, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		gate.Close()
		node.Close()
		if complete && (err != nil || string(body) != "{}" || resp.StatusCode != 200) {
			t.Fatal("valid control failed", err)
		}
		if !complete && err == nil && resp.StatusCode == 200 {
			t.Fatalf("clean HTTP 200 for interrupted reply %q", body)
		}
	}
}
