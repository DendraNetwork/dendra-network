package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type dispatchTestListener struct {
	requests chan net.Conn
	closed   chan struct{}
}

func (l *dispatchTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.requests:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *dispatchTestListener) Close() error {
	close(l.closed)
	return nil
}

func (l *dispatchTestListener) Addr() net.Addr { return &net.UnixAddr{Name: "test", Net: "unix"} }

func TestSIGTERMDrainsPrivateDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if os.Getenv("DENDRA_TEST_SHUTDOWN_CHILD") != "1" {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIGTERMDrainsPrivateDispatch$")
		cmd.Env = append(os.Environ(), "DENDRA_TEST_SHUTDOWN_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("gateway did not complete the dispatch after SIGTERM: %v\n%s", err, out)
		}
		return
	}

	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	g.cfg.chainRead, g.cfg.timeout = "cli", 0
	_, index := signerIndexFixture(t, g.payer)
	g.payer.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		index.ServeHTTP(w, r)
		return w.Result(), nil
	})
	ledger := filepath.Join(dir, "ledger")
	t.Setenv("DENDRA_TEST_TX_LOG", ledger)
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(deliveryCLI), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub := hex.EncodeToString(key.PublicKey().Bytes())
	t.Setenv("DENDRA_TEST_MINER_PUBLIC", pub)
	beforeDeposit, release, deposited := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	g.jobs.(*networkJobs).relay.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case r.URL.Path == "/pub/dm1":
			close(beforeDeposit)
			select {
			case <-release:
				json.NewEncoder(w).Encode(map[string]string{"pub": pub})
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case r.Method == http.MethodPost && r.URL.Path == "/req/"+deliveryID+"__dm1":
			var envelope map[string]any
			if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil || strField(envelope, "ct") == "" {
				t.Errorf("relay received an invalid sealed request: %v", err)
			}
			deposited <- struct{}{}
		default:
			http.NotFound(w, r)
		}
		return w.Result(), nil
	})

	listener := &dispatchTestListener{requests: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{}
	defer srv.Close()
	stopped := make(chan error, 1)
	go func() { stopped <- g.serveGateway(srv, listener) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		incoming, outgoing := net.Pipe()
		select {
		case listener.requests <- incoming:
			return outgoing, nil
		case <-listener.closed:
			incoming.Close()
			outgoing.Close()
			return nil, net.ErrClosed
		case <-ctx.Done():
			incoming.Close()
			outgoing.Close()
			return nil, ctx.Err()
		}
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	gen, err := journalGeneration(filepath.Join(dir, "workload-receipts"))
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"model":"bench-text","max_tokens":64,"messages":[{"role":"user","content":"Six times seven?"}]}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://gateway"+workloadPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+g.cfg.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dendra-Job", deliveryID)
	req.Header.Set("X-Dendra-Journal", gen)
	req.Header.Set("X-Dendra-Fee", "100")
	req.Header.Set("X-Dendra-Gas", "10")
	replied := make(chan int, 1)
	go func() {
		resp, err := client.Do(req)
		if err != nil {
			t.Log(err)
			replied <- 0
			return
		}
		resp.Body.Close()
		replied <- resp.StatusCode
	}()
	select {
	case <-beforeDeposit:
	case status := <-replied:
		t.Fatalf("dispatch returned HTTP %d before the relay barrier", status)
	case <-ctx.Done():
		t.Fatal("dispatch did not reach the relay barrier")
	}
	if raw, err := os.ReadFile(ledger); err != nil || string(raw) != "open-job\n" {
		t.Fatalf("expected the opening before SIGTERM, got %q with %v", raw, err)
	}
	fmt.Fprintln(os.Stderr, "Opening confirmed and dispatch paused before deposit. Sending SIGTERM.")
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-listener.closed:
	case <-ctx.Done():
		t.Fatal("gateway still accepts connections after SIGTERM")
	}
	select {
	case err := <-stopped:
		t.Fatalf("gateway stopped before the in-flight dispatch could deposit: %v", err)
	default:
	}
	close(release)
	status := <-replied
	select {
	case <-deposited:
	default:
		t.Fatalf("in-flight dispatch never deposited after SIGTERM (HTTP %d)", status)
	}
	if status != http.StatusAccepted {
		t.Fatalf("dispatch returned HTTP %d, want 202", status)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("gateway did not stop cleanly: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("gateway did not stop after the dispatch finished")
	}
}
