package selftest

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestQueueCheckRequestsOnlyTheMinerSuffix(t *testing.T) {
	if os.Getenv("DENDRA_TEST_FILTERED_QUEUE") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestQueueCheckRequestsOnlyTheMinerSuffix$")
		cmd.Env = append(os.Environ(), "DENDRA_TEST_FILTERED_QUEUE=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		return
	}
	requests := make(chan string, 8)
	base := http.DefaultTransport.(*http.Transport).Clone()
	http.DefaultTransport = base
	base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			requests <- req.Method + " " + req.RequestURI
			if req.Method == http.MethodHead {
				fmt.Fprint(server, "HTTP/1.1 200 OK\r\nContent-Length: 5242880\r\nConnection: close\r\n\r\n")
				return
			}
			status, body := "200 OK", `{"req":["job__m"],"res":[]}`
			var headers string
			switch req.URL.Query().Get("suffix") {
			case "":
				body = strings.Repeat("x", 5<<20)
			case "__empty":
				body = `{}`
			case "__one":
				body = `{"req":[]}`
			case "__proxy":
				body = `{"req":{}}`
			case "__wrong":
				body = `{"req":{},"res":[]}`
			case "__extra":
				body = `{"req":[],"res":[],"other":null}`
			case "__valid":
				body = `{"req":[],"res":[]}`
			case "__legacy":
				status, body = "400 Bad Request", "{}"
			case "__dropped":
				headers = "ETag: \"whole-queue\"\r\n"
				body = strings.Repeat("x", 5<<20)
			}
			fmt.Fprintf(server, "HTTP/1.1 %s\r\n%sContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, headers, len(body), body)
		}()
		return client, nil
	}
	for _, tc := range []struct{ id, state string }{{"m", OK}, {"valid", OK}, {"empty", KO}, {"one", KO}, {"proxy", KO}, {"wrong", KO}, {"extra", KO}, {"legacy", Unmeasured}, {"dropped", Unmeasured}} {
		t.Run(tc.id, func(t *testing.T) {
			got := c5Queue(context.Background(), &Ctx{MID: tc.id, Env: Env{"DENDRA_RELAY": "http://localhost:80"}})
			if tc.id == "m" && !strings.Contains(got.Measured, "1 request(s)") {
				t.Errorf("wrong queue count: %+v", got)
			}
			if tc.state == KO && (!strings.Contains(got.Measured, "HTTP 200") || !strings.Contains(got.Reason, "req") || !strings.Contains(got.Reason, "res") || !strings.Contains(got.Fix, "operator")) {
				t.Errorf("missing queue guidance: %+v", got)
			}
			if got.State != tc.state {
				t.Errorf("C5 = %+v, want %s", got, tc.state)
			}
			select {
			case path := <-requests:
				if path != "GET /list?suffix=__"+tc.id {
					t.Errorf("requested %s, want the miner's suffix", path)
				}
			default:
				t.Error("C5 sent no request")
			}
			if tc.id == "legacy" {
				select {
				case path := <-requests:
					if path != "HEAD /list" {
						t.Errorf("C5 fallback downloaded a body: %s", path)
					}
				default:
					t.Error("C5 did not probe the fallback route")
				}
			}
			select {
			case path := <-requests:
				t.Errorf("C5 sent a second request to %s", path)
			default:
			}
		})
	}
}
