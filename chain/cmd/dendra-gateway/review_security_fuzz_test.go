package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Malformed input on the trial surface: no panic other than http.ErrAbortHandler.
func FuzzSecTrialParse(f *testing.F) {
	ti, _ := newTrialIssuer(8)
	ch, _ := ti.challenge()
	tok, _, _ := ti.token()
	f.Add(ch, "123", tok, "203.0.113.7")
	f.Add("c1.192.0.2.4", "", "dft1...", "::ffff:192.0.2.4")
	f.Add("c1.99999999999999999999.00000000000000000000000000000000.8.00000000000000000000000000000000", "a", "dft1.0.0.0", "[::1]")
	f.Fuzz(func(t *testing.T, c, n, k, addr string) {
		_ = ti.redeem(c, n)
		ti.check(k)
		addressBucket(addr)
	})
}

func FuzzSecFreePost(f *testing.F) {
	f.Add(`{"model":"text-8gb","messages":[{"role":"user","content":"hi"}]}`, `{"challenge":"c1","nonce":"1"}`)
	f.Add(`{"messages":[{"content":[{"text":1}]}]}`, `{"challenge":null}`)
	f.Add(`{"max_tokens":99999999999999999999,"messages":[]}`, `[]`)
	f.Fuzz(func(t *testing.T, chat, proof string) {
		g, _ := freeGateway(t, nil)
		g.trial.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
		tok, _, _ := g.trial.token()
		for _, rq := range []struct{ path, body string }{{"/v1/chat/completions", chat}, {"/v1/free/token", proof}} {
			req := httptest.NewRequest("POST", rq.path, strings.NewReader(rq.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Length", strconv.Itoa(len(rq.body)))
			req.Header.Set("X-Dendra-Trial", tok)
			req.RemoteAddr = "203.0.113.7:1"
			func() {
				defer func() {
					if r := recover(); r != nil && r != http.ErrAbortHandler {
						t.Fatalf("panic %v on %s %q", r, rq.path, rq.body)
					}
				}()
				g.ServeHTTP(httptest.NewRecorder(), req)
			}()
		}
	})
}
