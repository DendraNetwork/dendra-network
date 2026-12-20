package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/test/bufconn"
)

func relayTestTransport(t *testing.T) *http.Transport {
	t.Helper()
	// A new default transport gives a new relay client (transport.go::relayHTTPClient).
	original := http.DefaultTransport
	base := original.(*http.Transport).Clone()
	http.DefaultTransport = base
	t.Cleanup(func() {
		relayHTTPClient().CloseIdleConnections()
		http.DefaultTransport = original
	})
	return base
}

// Drop writes on the first connection without telling the transport it has died.
type frozenConn struct {
	net.Conn
	frozen atomic.Bool
}

func (c *frozenConn) Write(b []byte) (int, error) {
	if c.frozen.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// HTTP/1.1 interrupts a pending read between requests. TLS needs a temporary
// timeout like a TCP socket's to keep the connection open after that read.
type relayListener struct{ *bufconn.Listener }
type relayServerConn struct{ net.Conn }

func (l relayListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return relayServerConn{c}, nil
}

func (c relayServerConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if e, ok := err.(net.Error); ok && e.Timeout() {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

const relayTLSURL = "https://127.0.0.1"

func serveRelayTLS(t *testing.T, h2 bool, handler http.HandlerFunc) *frozenConn {
	t.Helper()
	ln := bufconn.Listen(64 << 10)
	checkProtocol := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.ProtoMajor == 2) != h2 {
			t.Errorf("unexpected protocol %s", r.Proto)
		}
		handler(w, r)
	})
	srv := &httptest.Server{Listener: relayListener{ln}, EnableHTTP2: h2, Config: &http.Server{Handler: checkProtocol}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	base := relayTestTransport(t)
	base.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	var first frozenConn
	var dials atomic.Int32
	base.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := ln.DialContext(ctx)
		if err == nil && dials.Add(1) == 1 {
			first.Conn = conn
			return &first, nil
		}
		return conn, err
	}
	return &first
}

func TestRelayRecoversFromFrozenHTTP2(t *testing.T) { checkFrozenRelay(t, true) }
func TestRelayRecoversFromFrozenHTTP1(t *testing.T) { checkFrozenRelay(t, false) }

func checkFrozenRelay(t *testing.T, h2 bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		conn := serveRelayTLS(t, h2, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"req":[],"res":[]}`)
		})
		c := Client{URL: relayTLSURL, ID: "m"}
		if _, err := c.ReadListing(); err != nil {
			t.Fatal(err)
		}
		conn.frozen.Store(true)
		start := time.Now()
		for attempts := 0; time.Since(start) < 30*time.Second; attempts++ {
			if _, err := c.ReadListing(); err == nil {
				if attempts == 0 || time.Since(start) >= 30*time.Second {
					t.Fatalf("failed reads before recovery: %d in %s", attempts, time.Since(start))
				}
				t.Logf("failed reads before recovery: %d in %s", attempts, time.Since(start))
				return
			}
			time.Sleep(3 * time.Second)
		}
		t.Fatal("no successful listing within 30s of freezing the connection")
	})
}

func TestRelayReadReportsCauseAndURL(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, stage := range []string{"headers", "body"} {
			t.Run(fmt.Sprintf("%s timeout h2=%t", stage, h2), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					serveRelayTLS(t, h2, func(w http.ResponseWriter, r *http.Request) {
						if stage == "body" {
							w.(http.Flusher).Flush()
						}
						<-r.Context().Done()
					})
					_, err := (&Client{URL: relayTLSURL, ID: "m"}).ReadListing()
					if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), relayTLSURL+"/list?suffix=__m") ||
						!strings.Contains(err.Error(), "15s: context deadline exceeded") || strings.Contains(err.Error(), "context canceled") {
						t.Fatalf("expected the listing URL and a 15s deadline, got %v", err)
					}
				})
			})
		}
	}
	const endpoint = "http://localhost:80"
	for _, tc := range []struct {
		name, response, prefix, cause string
		dialErr                       error
		stall                         bool
	}{
		{name: "dns", prefix: "relay transport failed", cause: "no such host",
			dialErr: &net.DNSError{Err: "no such host", Name: "localhost", IsNotFound: true}},
		{name: "connection refused", prefix: "relay transport failed", cause: "connection refused",
			dialErr: syscall.ECONNREFUSED},
		{name: "redirect", response: "302 Found", prefix: "relay transport failed", cause: "HTTP redirect refused: HTTP 302"},
		{name: "server error", response: "503 Service Unavailable", prefix: "relay returned HTTP 503"},
		{name: "body timeout", response: "200 OK", prefix: "relay transport failed", cause: "reading response body", stall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := relayTestTransport(t)
			base.DialContext = func(context.Context, string, string) (net.Conn, error) {
				if tc.dialErr != nil {
					return nil, tc.dialErr
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
						return
					}
					if tc.stall {
						fmt.Fprintf(server, "HTTP/1.1 %s\r\nContent-Length: 100\r\n\r\n{", tc.response)
						client.SetReadDeadline(time.Now())
						return
					}
					fmt.Fprintf(server, "HTTP/1.1 %s\r\nContent-Length: 7\r\nConnection: close\r\n\r\nprivate", tc.response)
				}()
				return client, nil
			}
			_, err := (&Client{URL: endpoint, ID: "m"}).ReadListing()
			if err == nil || !strings.HasPrefix(err.Error(), tc.prefix) ||
				!strings.Contains(err.Error(), endpoint+"/list?suffix=__m") ||
				!strings.Contains(err.Error(), tc.cause) || strings.Contains(err.Error(), "private") {
				t.Fatalf("got %v, want %q with the request URL and %q", err, tc.prefix, tc.cause)
			}
		})
	}
}

func TestRelayCallsReuseConnectionAndReconnect(t *testing.T) {
	var dials, requests atomic.Int32
	base := relayTestTransport(t)
	base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		client, server := net.Pipe()
		t.Cleanup(func() { server.Close() })
		go func() {
			defer server.Close()
			reader := bufio.NewReader(server)
			for {
				if _, err := http.ReadRequest(reader); err != nil {
					return
				}
				if requests.Add(1) == 10 {
					fmt.Fprint(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
					return
				}
				fmt.Fprint(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
			}
		}()
		return client, nil
	}
	for i := 1; i <= 11; i++ {
		if _, status, err := Call("GET", "http://localhost:80/list", nil, nil, time.Second, MaxItem); err != nil || status != 200 {
			t.Fatalf("request %d returned HTTP %d: %v", i, status, err)
		}
		want := int32(1)
		if i == 11 {
			want = 2
		}
		if got := dials.Load(); got != want {
			t.Fatalf("after %d requests, got %d connection(s), want %d", i, got, want)
		}
	}
}

func TestRelayReadBudgetFollowsContentLength(t *testing.T) {
	const floor = 200 * time.Millisecond
	const chunk = 10 << 10
	base := relayTestTransport(t)
	base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		t.Cleanup(func() { server.Close() })
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				t.Error(err)
				return
			}
			if req.URL.Path == "/stalled" {
				fmt.Fprint(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{")
				_, _ = server.Read(make([]byte, 1))
				return
			}
			fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", 2*chunk)
			body := strings.Repeat("x", chunk)
			time.Sleep(3 * floor / 4)
			fmt.Fprint(server, body)
			time.Sleep(3 * floor / 4)
			fmt.Fprint(server, body)
		}()
		return client, nil
	}
	start := time.Now()
	body, _, err := Call("GET", "http://localhost:80/progress", nil, nil, floor, MaxItem)
	if err != nil || len(body) != 2*chunk || time.Since(start) <= floor {
		t.Errorf("progressing body: got %d bytes in %s, error %v", len(body), time.Since(start), err)
	}
	start = time.Now()
	_, status, err := Call("GET", "http://localhost:80/stalled", nil, nil, floor, MaxItem)
	if status != 200 || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 4*floor {
		t.Errorf("stalled body: got HTTP %d after %s, error %v", status, time.Since(start), err)
	}
}
