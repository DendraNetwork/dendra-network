package main

// Benches of the second security review of the free budget (R1 and R6, the bodies a client never
// finishes), each red on the code that review read and kept once fixed. Every test asserts the
// safe behaviour: a failure is a finding.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// slowServer serves g as main does (main.go::main sets the header timeout alone).
func slowServer(t *testing.T, g *gateway) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(g)
	srv.Config.ReadHeaderTimeout = 30 * time.Second
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// slowBody opens a connection that sends its headers and the first byte of a body it never ends.
func slowBody(t *testing.T, srv *httptest.Server, path, length string, headers ...string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	head := "POST " + path + " HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: " + length + "\r\n"
	for _, h := range headers {
		head += h + "\r\n"
	}
	if _, err := c.Write([]byte(head + "\r\n{")); err != nil {
		t.Fatal(err)
	}
	return c
}

// answered reads what the server sent on c within wait: its status line, and whether the server
// closed the connection after its answer.
func answered(c net.Conn, wait time.Duration) (status string, closed bool) {
	c.SetReadDeadline(time.Now().Add(wait))
	rd := bufio.NewReader(c)
	line, err := rd.ReadString('\n')
	if err != nil {
		return "", false
	}
	_, err = io.Copy(io.Discard, rd)
	return strings.TrimSpace(line), err == nil // io.Copy returns nil on EOF: the server closed it
}

// withBodyTimeout shortens the body deadline for one test.
func withBodyTimeout(t *testing.T, d time.Duration) {
	old := bodyReadTimeout
	bodyReadTimeout = d
	t.Cleanup(func() { bodyReadTimeout = old })
}

// visitorsAfter holds every body slot it can with slow bodies (from[i] the address, tokens[i] the
// token of body i), then asks five questions from other addresses and counts their statuses.
func visitorsAfter(t *testing.T, g *gateway, srv *httptest.Server, from, tokens []string) map[int]int {
	t.Helper()
	for i := range from {
		slowBody(t, srv, "/v1/chat/completions", "1000", "X-Forwarded-For: "+from[i], "X-Dendra-Trial: "+tokens[i])
	}
	time.Sleep(300 * time.Millisecond)
	victims := map[int]int{}
	for i := 0; i < 5; i++ {
		body := `{"model":"text-8gb","messages":[{"role":"user","content":"hi"}]}`
		req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", 10+i))
		req.Header.Set("X-Dendra-Trial", takeToken(t, g, fmt.Sprintf("203.0.113.%d:4000", 10+i)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		json.NewDecoder(resp.Body).Decode(&doc)
		resp.Body.Close()
		victims[resp.StatusCode]++
	}
	return victims
}

// R1. One trial token from 16 buckets held every body slot (2 per bucket, 32 in all) with slow
// bodies: every other visitor was refused free_busy, at no cost to the attacker. Here the 16
// buckets are in 16 /48: the token's own bound holds them.
func TestSecBodySlotsOneTokenManyNetworks(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "127.0.0.1"})
	srv := slowServer(t, g)
	tok := takeToken(t, g, "198.51.100.66:4000")
	var from, tokens []string
	for i := 0; i < 4*g.cfg.freeMaxInflight; i++ {
		from, tokens = append(from, fmt.Sprintf("2001:db8:%x::1", i/2)), append(tokens, tok)
	}
	if v := visitorsAfter(t, g, srv, from, tokens); v[200] != 5 {
		t.Errorf("one trial token's slow bodies from 16 /48 refuse the other visitors: %v", v)
	}
}

// R1 bis. Sixteen tokens from 16 /64 of one /48: the /48's own bound holds them.
func TestSecBodySlotsOneNetworkManyTokens(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "127.0.0.1",
		"DENDRA_FREE_TOKENS_IP": "100"})
	srv := slowServer(t, g)
	var from, tokens []string
	for i := 0; i < 4*g.cfg.freeMaxInflight; i++ {
		if i%2 == 0 {
			tokens = append(tokens, takeToken(t, g, fmt.Sprintf("198.51.100.%d:4000", 100+i)))
		} else {
			tokens = append(tokens, tokens[i-1])
		}
		from = append(from, fmt.Sprintf("2001:db8:aa:%x::1", i/2))
	}
	if v := visitorsAfter(t, g, srv, from, tokens); v[200] != 5 {
		t.Errorf("sixteen tokens' slow bodies from one /48 refuse the other visitors: %v", v)
	}
}

// R6. A question without a token, its body never ended: net/http discards the unread body before
// it writes the header, with no deadline, so the 401 was never sent and the connection was held.
func TestSecAnonymousSlowBodyAnswered(t *testing.T) {
	g, _ := freeGateway(t, nil)
	srv := slowServer(t, g)
	c := slowBody(t, srv, "/v1/chat/completions", "200000")
	status, closed := answered(c, 2*time.Second)
	if !strings.Contains(status, " 401 ") || !closed {
		t.Errorf("a question without a token and an unended body: status %q, closed %v; want the 401 and the connection closed", status, closed)
	}
}

// R6 bis. A body cut by its deadline: the 400 was never sent, the server discarding the rest of
// the body with the deadline lifted.
func TestSecBodyCutByDeadlineIsAnswered(t *testing.T) {
	withBodyTimeout(t, 300*time.Millisecond)
	g, _ := freeGateway(t, nil)
	srv := slowServer(t, g)
	tok := takeToken(t, g, "198.51.100.7:4000")
	c := slowBody(t, srv, "/v1/chat/completions", "1000", "X-Dendra-Trial: "+tok)
	status, closed := answered(c, 3*time.Second)
	if !strings.Contains(status, " 400 ") || !closed {
		t.Errorf("a body cut by its deadline: status %q, closed %v; want the 400 and the connection closed", status, closed)
	}
}

// R6 ter. The proof of work's body had no deadline at all.
func TestSecTrialTokenSlowBody(t *testing.T) {
	withBodyTimeout(t, 300*time.Millisecond)
	g, _ := freeGateway(t, nil)
	srv := slowServer(t, g)
	c := slowBody(t, srv, "/v1/free/token", "2000")
	status, closed := answered(c, 3*time.Second)
	if !strings.Contains(status, " 400 ") || !closed {
		t.Errorf("an unended proof: status %q, closed %v; want the 400 and the connection closed", status, closed)
	}
}

// The fix keeps the connection of a question read whole: no Connection: close on its answer.
func TestSecWholeBodyKeepsTheConnection(t *testing.T) {
	g, _ := freeGateway(t, nil)
	srv := slowServer(t, g)
	body := `{"model":"text-8gb","messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dendra-Trial", takeToken(t, g, "127.0.0.1:4000"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Close {
		t.Errorf("a question read whole: status %d, connection closed %v; want 200 on a kept connection", resp.StatusCode, resp.Close)
	}
	// And a proof read whole.
	resp, err = http.Get(srv.URL + "/v1/free/challenge")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	json.NewDecoder(resp.Body).Decode(&doc)
	resp.Body.Close()
	ch, _ := doc["challenge"].(string)
	bits, _ := doc["bits"].(float64)
	proof := `{"challenge":"` + ch + `","nonce":"` + solve(t, ch, int(bits)) + `"}`
	resp, err = http.Post(srv.URL+"/v1/free/token", "application/json", strings.NewReader(proof))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Close {
		t.Errorf("a proof read whole: status %d, connection closed %v; want 200 on a kept connection", resp.StatusCode, resp.Close)
	}
}
