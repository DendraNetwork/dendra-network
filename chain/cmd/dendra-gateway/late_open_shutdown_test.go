package main

import (
	"context"
	"encoding/json"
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

func shutdownTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	const child = "DENDRA_TEST_ADMISSION_SHUTDOWN_CHILD"
	if os.Getenv(child) == "1" {
		return ctx
	}
	// Run real signals in a subprocess so they cannot stop other tests.
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), child+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shutdown test subprocess failed: %v\n%s", err, out)
	}
	return nil
}

func startShutdownTestServer(g *gateway) (*http.Server, *dispatchTestListener, *http.Client, <-chan error) {
	listener := &dispatchTestListener{requests: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{}
	stopped := make(chan error, 1)
	go func() { stopped <- g.serveGateway(srv, listener) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		incoming, outgoing := net.Pipe()
		select {
		case listener.requests <- incoming:
			return outgoing, nil
		case <-ctx.Done():
			incoming.Close()
			outgoing.Close()
			return nil, ctx.Err()
		}
	}}
	return srv, listener, &http.Client{Transport: transport}, stopped
}

func shutdownWorkloadRequest(t *testing.T, ctx context.Context, g *gateway) *http.Request {
	t.Helper()
	gen, err := journalGeneration(filepath.Join(g.cfg.homeDir, "workload-receipts"))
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
	return req
}

func signalAndWaitForListener(t *testing.T, ctx context.Context, listener *dispatchTestListener) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-listener.closed:
	case <-ctx.Done():
		t.Fatal("gateway still accepts connections after SIGTERM")
	}
}

func waitForShutdownTestFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("gateway did not reach %s", filepath.Base(path))
		case <-ticker.C:
		}
	}
}

// Hold the opening at the signing boundary until the shutdown signal has been handled.
func TestSIGTERMRefusesLateOpening(t *testing.T) {
	ctx := shutdownTestContext(t)
	if ctx == nil {
		return
	}
	for _, stage := range []string{"queued_for_signing", "simulating"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			g.cfg.chainRead, g.cfg.timeout = "cli", 0
			_, index := signerIndexFixture(t, g.payer)
			g.payer.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				index.ServeHTTP(w, r)
				return w.Result(), nil
			})
			g.jobs.(*networkJobs).relay.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				http.NotFound(w, r)
				return w.Result(), nil
			})
			ledger := filepath.Join(dir, "ledger")
			t.Setenv("DENDRA_TEST_TX_LOG", ledger)
			t.Setenv("DENDRA_TEST_MINER_PUBLIC", "")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			root := filepath.Join(dir, "workload-receipts")
			simulating := ledger + ".simulating"
			dryRun := `touch "$DENDRA_TEST_TX_LOG.simulating"`
			var ready string
			var release func()
			if stage == "queued_for_signing" {
				lock := signLock(g.cfg.paidClient)
				lock.Lock()
				ready, release = filepath.Join(root, "budget"), lock.Unlock
			} else {
				ready = simulating
				dryRun += `
     attempts=0
     while [ ! -f "$DENDRA_TEST_TX_LOG.resume" ]; do
       attempts=$((attempts + 1))
       [ "$attempts" -le 500 ] || exit 1
       sleep 0.01
     done`
				release = func() {
					if err := os.WriteFile(ledger+".resume", nil, 0600); err != nil {
						t.Error(err)
					}
				}
			}
			defer func() {
				if release != nil {
					release()
				}
			}()
			script := strings.Replace(deliveryCLI, "echo 'gas estimate: 1000'", dryRun+"\n     echo 'gas estimate: 1000'", 1)
			if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}

			srv, listener, client, stopped := startShutdownTestServer(g)
			defer srv.Close()
			defer client.CloseIdleConnections()
			req := shutdownWorkloadRequest(t, ctx, g)
			type response struct {
				status  int
				receipt workloadReceipt
				err     error
			}
			replied := make(chan response, 1)
			go func() {
				resp, err := client.Do(req)
				if err != nil {
					replied <- response{err: err}
					return
				}
				defer resp.Body.Close()
				var doc struct{ Workload workloadReceipt }
				err = json.NewDecoder(resp.Body).Decode(&doc)
				replied <- response{resp.StatusCode, doc.Workload, err}
			}()
			waitForShutdownTestFile(t, ctx, ready)
			signalAndWaitForListener(t, ctx, listener)
			release()
			release = nil

			reply := <-replied
			if raw, err := os.ReadFile(ledger); !os.IsNotExist(err) {
				t.Fatalf("expected no broadcast after SIGTERM, got ledger %q with %v", raw, err)
			}
			if stage == "queued_for_signing" {
				if _, err := os.Stat(simulating); !os.IsNotExist(err) {
					t.Fatalf("opening queued at SIGTERM reached simulation, marker lookup error %v", err)
				}
			}
			r := reply.receipt
			if reply.err != nil || reply.status != http.StatusConflict || r.JobID != deliveryID ||
				!r.Refused || !r.Unsent || r.UnknownBroadcast || len(r.Hashes) != 0 ||
				!strings.Contains(r.Message, "gateway is shutting down") {
				t.Fatalf("expected an unsent opening refusal, got HTTP %d, receipt %+v, error %v", reply.status, r, reply.err)
			}
			book, err := readBook(root)
			if _, reserved := book.Jobs[deliveryID]; err != nil || reserved {
				t.Fatalf("the unsent opening must release its signer reservation: reserved=%v, error=%v", reserved, err)
			}
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("gateway did not stop after refusing the opening")
			}
		})
	}
}

func TestSIGTERMRejectsNewWorkloadWithoutClaim(t *testing.T) {
	ctx := shutdownTestContext(t)
	if ctx == nil {
		return
	}
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	g.jobs = nil // The admission check runs before the workload engine is needed.
	srv, listener, client, stopped := startShutdownTestServer(g)
	defer srv.Close()
	defer client.CloseIdleConnections()
	identity, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://gateway/internal/workload/identity", nil)
	if err != nil {
		t.Fatal(err)
	}
	identity.Header.Set("Authorization", "Bearer "+g.cfg.apiKey)
	resp, err := client.Do(identity)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gateway identity returned HTTP %d before SIGTERM", resp.StatusCode)
	}
	signalAndWaitForListener(t, ctx, listener)

	// The listener is closed, so exercise the installed HTTP handler directly.
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, shutdownWorkloadRequest(t, ctx, g))
	_, claimErr := os.Stat(filepath.Join(dir, "workload-receipts", deliveryID))
	if rec.Code != http.StatusServiceUnavailable || !os.IsNotExist(claimErr) {
		t.Fatalf("request after SIGTERM must return 503 without a claim, got HTTP %d, claim lookup error %v", rec.Code, claimErr)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("gateway did not stop")
	}
}
