package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A failed read reports itself through chainClient.note, which takes chainClient.mu. The chain id
// is read over the network, so it must never be read while c.mu is held: a failed read would
// wait for the lock its own caller holds, and every read of the gateway after it would freeze.
// A frozen gateway keeps the reservations of the free questions, which the restart counts as
// spent (ledger.go::chargeInterrupted).

func restChainClient(t *testing.T, restURL, rpcURL, declared string) *chainClient {
	t.Helper()
	return newChainClient(&config{chainRead: "rest", chainIDEnv: declared, env: envReader(map[string]string{
		"DENDRA_REST_URL": restURL, "DENDRA_RPC_URL": rpcURL})}, t.Logf)
}

// within runs f and fails the test when it does not return in time.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

const statusNet = `{"result":{"node_info":{"network":"%s"}}}`

func statusBody(network string) string { return strings.Replace(statusNet, "%s", network, 1) }

// A node whose /status answers 500, refuses the connection or answers no JSON: chainID returns,
// with the declared id when there is one and an error when there is none.
func TestChainIDReturnsWhenStatusFails(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	downURL := down.URL
	down.Close()
	cases := map[string]http.HandlerFunc{
		"500":      func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) },
		"not json": func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>")) },
	}
	for name, h := range cases {
		srv := httptest.NewServer(h)
		defer srv.Close()
		for _, declared := range []string{"declared", ""} {
			c := restChainClient(t, srv.URL, srv.URL, declared)
			within(t, 10*time.Second, "chainID with /status answering "+name, func() {
				id, err := c.chainID()
				if declared != "" && (id != declared || err != nil) {
					t.Errorf("%s: declared chain id lost: %q, %v", name, id, err)
				}
				if declared == "" && (id != "" || err == nil) {
					t.Errorf("%s: no chain id must be an error: %q, %v", name, id, err)
				}
			})
		}
	}
	for _, declared := range []string{"declared", ""} {
		c := restChainClient(t, downURL, downURL, declared)
		within(t, 10*time.Second, "chainID with the node down", func() {
			id, err := c.chainID()
			if declared != "" && (id != declared || err != nil) {
				t.Errorf("node down: declared chain id lost: %q, %v", id, err)
			}
			if declared == "" && (id != "" || err == nil) {
				t.Errorf("node down: no chain id must be an error: %q, %v", id, err)
			}
		})
	}
}

// The same cases as the CLI recovery tests of parity_test.go (TestAuditChainRecovers,
// TestAuditFailedStatusOutput, TestAuditDeclaredChainRecovery), over REST with a node that is
// down, then back.
func TestChainIDRecoversOverRESTAfterOutage(t *testing.T) {
	var mode atomic.Value // "down", or the network the node serves
	mode.Store("down")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := mode.Load().(string); m != "down" {
			w.Write([]byte(statusBody(m)))
			return
		}
		http.Error(w, "node is starting", 500)
	}))
	defer srv.Close()

	t.Run("undeclared", func(t *testing.T) {
		c := restChainClient(t, srv.URL, srv.URL, "")
		mode.Store("down")
		within(t, 10*time.Second, "chainID", func() {
			if id, err := c.chainID(); id != "" || err == nil {
				t.Errorf("expected an unreadable chain, got %q, %v", id, err)
			}
		})
		mode.Store("audit-chain")
		within(t, 10*time.Second, "chainID after the outage", func() {
			if id, err := c.chainID(); id != "audit-chain" || err != nil {
				t.Errorf("recovered node still has chain ID %q, %v", id, err)
			}
		})
		mode.Store("other")
		within(t, 10*time.Second, "chainID once cached", func() {
			if id, err := c.chainID(); id != "audit-chain" || err != nil {
				t.Errorf("the confirmed chain id was not cached: %q, %v", id, err)
			}
		})
	})

	t.Run("declared", func(t *testing.T) {
		c := restChainClient(t, srv.URL, srv.URL, "expected")
		mode.Store("down")
		within(t, 10*time.Second, "chainID during the outage", func() {
			if id, err := c.chainID(); id != "expected" || err != nil {
				t.Errorf("declaration unavailable during outage: %q, %v", id, err)
			}
		})
		mode.Store("other")
		within(t, 10*time.Second, "chainID against another network", func() {
			if id, err := c.chainID(); id != "" || err == nil {
				t.Errorf("recovered node disagrees with the declaration: %q, %v", id, err)
			}
		})
		mode.Store("expected")
		within(t, 10*time.Second, "chainID once confirmed", func() {
			if id, err := c.chainID(); id != "expected" || err != nil {
				t.Errorf("confirmed chain unavailable: %q, %v", id, err)
			}
		})
		mode.Store("other")
		within(t, 10*time.Second, "chainID once cached", func() {
			if id, err := c.chainID(); id != "expected" || err != nil {
				t.Errorf("confirmed identity was not cached: %q, %v", id, err)
			}
		})
	})

	t.Run("failed status carries no network", func(t *testing.T) {
		// A 500 whose body names a network is a failed read, never a chain id.
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			w.Write([]byte(statusBody("stale")))
		}))
		defer bad.Close()
		c := restChainClient(t, bad.URL, bad.URL, "")
		within(t, 10*time.Second, "chainID", func() {
			if id, err := c.chainID(); id != "" || err == nil {
				t.Errorf("failed status supplied chain ID %q (%v)", id, err)
			}
		})
	})
}

// While one goroutine waits for a node that never answers /status, the other reads of the same
// client are not held behind it: c.mu is free during the read.
func TestChainIDReadDoesNotHoldTheClientLock(t *testing.T) {
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer silent.Close()
	defer close(release)
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":5}`, 404)
	}))
	defer rest.Close()

	c := restChainClient(t, rest.URL, silent.URL, "declared")
	c.readUnit = 250 * time.Millisecond // the /status read lasts 20 units, 5 s
	started := time.Now()
	go c.chainID()
	time.Sleep(200 * time.Millisecond)
	within(t, 2*time.Second, "a read of the same client while /status is awaited", func() {
		c.jobsParams()
		c.note("probe")
	})
	if time.Since(started) > 4*time.Second {
		t.Fatalf("the probe waited for the /status read")
	}
}

// A silent node, one that accepts the connection and says nothing, is read for the timeout of
// the read and not longer: the CLI path bounded the same read at that timeout (runCommand), and
// a transaction poll that lasts three times as long keeps the reservation of its question.
func TestChainReadBoundIsTheTimeoutOfTheRead(t *testing.T) {
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer silent.Close()
	defer close(release)

	const unit = 10 * time.Millisecond
	hash := strings.Repeat("A", 64)
	reads := map[string]func(c *chainClient) bool{
		"tx":     func(c *chainClient) bool { _, err := c.restTxResponse(hash); return err == nil },
		"commit": func(c *chainClient) bool { return c.restJSON(jobsPath+"commit/k", 120) != nil },
		"beacon": func(c *chainClient) bool { return c.restJSON(jobsPath+"beacon/1", 120) != nil },
		"status": func(c *chainClient) bool { return c.rpcJSON("/status", 20) != nil },
	}
	for name, read := range reads {
		c := restChainClient(t, silent.URL, silent.URL, "declared")
		c.readUnit = unit
		want := 120 * unit
		if name == "status" {
			want = 20 * unit
		}
		start := time.Now()
		if read(c) {
			t.Fatalf("%s: a silent node was read", name)
		}
		took := time.Since(start)
		if took < want*3/4 || took > want*3/2 {
			t.Errorf("%s: a silent node was awaited %s, want about %s", name, took, want)
		}
	}
}
