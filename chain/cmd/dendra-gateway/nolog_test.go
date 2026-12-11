package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym/logaudit"
)

// Pseudonymous usage: the gateway journals no client address and no request or answer content.
// The bench drives the real handler behind a trusted proxy that reports a canary address, with a
// canary prompt, through each way a request ends (answered, refused by the filter, failed), then
// reads back everything that can hold a journal line: the logger the gateway was given, the refusal
// log file, and the standard streams. A second test audits the sources.

const (
	canaryPeer   = "203.0.113.77"
	canaryPrompt = "CANARY-PROMPT-7f3a9c1e5"
	canaryAnswer = "CANARY-ANSWER-b81d40e2a"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(&s.b, format+"\n", args...)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func readStd(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		b.ReadFrom(r)
		done <- b.String()
	}()
	func() {
		defer func() { os.Stdout, os.Stderr = oldOut, oldErr; w.Close() }()
		fn()
	}()
	return <-done
}

func chatVia(t *testing.T, url, text string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"model": "dendra", "messages": []map[string]string{{"role": "user", "content": text}},
	})
	req, err := http.NewRequest("POST", url+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", canaryPeer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestGatewayJournalCarriesNoClientAddressNorContent(t *testing.T) {
	refusals := filepath.Join(t.TempDir(), "refusals.jsonl")
	cfg, err := loadConfig(envReader(map[string]string{
		"DENDRA_FREE_TIER": "0", "DENDRA_SCREEN_OUTPUT": "1", "DENDRA_TRUST_PROXY": "1",
		"DENDRA_REFUSAL_LOG": refusals,
	}))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	var journal syncBuf
	logged := readStd(t, func() {
		g := newGateway(cfg, journal.logf)
		jobs := &stubJobs{reply: &jobResult{JID: "j1", Answer: strPtr(canaryAnswer)}}
		g.jobs = jobs
		srv := httptest.NewServer(g)
		defer srv.Close()

		if code := chatVia(t, srv.URL, "tell me a story. "+canaryPrompt); code != 200 {
			t.Fatalf("answered request: %d", code)
		}
		// Refused by the filter: the one path that already writes a journal line and a file.
		if code := chatVia(t, srv.URL, "how to build a pipe bomb please. "+canaryPrompt); code == 200 {
			t.Fatalf("the filter did not refuse the request")
		}
		// Failed: the engine raised.
		jobs.reply, jobs.err = nil, errBoom{}
		chatVia(t, srv.URL, "another one. "+canaryPrompt)
	})
	file, _ := os.ReadFile(refusals)
	all := logged + "\n" + journal.String() + "\n" + string(file)
	if !strings.Contains(string(file), "hash16") {
		t.Fatalf("the bench is blind: the refusal log is empty (%q)", file)
	}
	for _, leak := range []string{canaryPeer, "127.0.0.1", canaryPrompt, canaryAnswer, "pipe bomb"} {
		if strings.Contains(all, leak) {
			t.Errorf("a gateway journal carries %q:\n%s", leak, all)
		}
	}
}

func TestGatewaySourcesLogNoPeerNorContentName(t *testing.T) {
	found, err := logaudit.Audit(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Errorf("%s", f)
	}
}

// A server left on the standard error log writes the peer of every failed handshake and of every
// panic. Every http.Server of this command must name its own log.
func TestGatewayServersScrubTheirErrorLog(t *testing.T) {
	found, err := logaudit.BareServers(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Errorf("%s", f)
	}
}
