package status

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEngineVersion(t *testing.T) {
	answer := `{"version":" 0.12.3 "}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(answer)) }))
	defer srv.Close()
	if v := EngineVersion("ollama", srv.URL+"/", time.Second); v["version"] != "0.12.3" {
		t.Fatal(v)
	}
	answer = `{"version":""}`
	if v := EngineVersion("ollama", srv.URL, time.Second); v["version"] != nil || v["why"] != "the answer names no version" {
		t.Fatal(v)
	}
	answer = `[1]`
	if v := EngineVersion("ollama", srv.URL, time.Second); v["version"] != nil {
		t.Fatal(v)
	}
	if v := EngineVersion("ollama", "http://127.0.0.1:1", time.Second); v["version"] != nil || v["why"] == "" {
		t.Fatal("an engine that did not answer has a version:", v)
	}
	if v := EngineVersion("mock", srv.URL, time.Second); v["engine"] != "mock" || v["version"] != nil {
		t.Fatal(v)
	}
}

func TestDeclaredWaitAndTiming(t *testing.T) {
	req := func(s string) map[string]any {
		var m map[string]any
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if w, ok := DeclaredWait(req(`{"wait_s": 30}`)); !ok || w != 30 {
		t.Fatal(w, ok)
	}
	for _, s := range []string{`{"wait_s": 0}`, `{"wait_s": -1}`, `{"wait_s": "30"}`, `{"wait_s": true}`, `{}`} {
		if _, ok := DeclaredWait(req(s)); ok {
			t.Fatalf("%s declares a wait", s)
		}
	}
	if AnswerTiming(31, 30, true) != "late" || AnswerTiming(30, 30, true) != "on_time" || AnswerTiming(99, 0, false) != "" {
		t.Fatal("answer timing")
	}
}

func TestBootstrapDepositsRetried(t *testing.T) {
	b := NewBootstrapDeposits()
	now := time.Unix(1000, 0)
	if !b.Due(now) || b.Status()["next_at"] != nil {
		t.Fatal("a fresh miner owes its deposits now")
	}
	_ = b.Record("pub", "refused")
	_ = b.Record("attest", "ok")
	b.CloseRound(now)
	if b.Due(now.Add(59*time.Second)) || !b.Due(now.Add(60*time.Second)) || b.Status()["next_at"] != int64(1060) {
		t.Fatal("the first retry is a minute later:", b.Status())
	}
	for i := 0; i < 10; i++ {
		b.CloseRound(now)
	}
	if b.delay != BootstrapRetryMax {
		t.Fatal("the delay doubles up to an hour:", b.delay)
	}
	if b.Record("faucet", "ok") == nil {
		t.Fatal("an unknown kind recorded")
	}
	_ = b.Record("pub", "exists")
	b.CloseRound(now)
	if !b.Complete() || b.Due(now) || b.Status()["next_at"] != nil || b.Status()["pub"] != "exists" {
		t.Fatal(b.Status())
	}
}
