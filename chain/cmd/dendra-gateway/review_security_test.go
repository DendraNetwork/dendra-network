package main

// Adversarial security bench of the free budget, written by the security review and kept once its
// findings were fixed. Every TestSec* below asserts the safe behaviour: a failure is a finding.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func secProof(t *testing.T, g *gateway, remote string, headers map[string]string, add [][2]string) (int, map[string]any) {
	t.Helper()
	code, doc := serveFree(g, "GET", "/v1/free/challenge", "", remote, nil)
	if code != 200 {
		t.Fatalf("challenge: %d %v", code, doc)
	}
	ch, _ := doc["challenge"].(string)
	nonce := solve(t, ch, g.trial.bits)
	body := `{"challenge":"` + ch + `","nonce":"` + nonce + `"}`
	req := httptest.NewRequest("POST", "/v1/free/token", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, kv := range add {
		req.Header.Add(kv[0], kv[1])
	}
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// S1. One address, after its own issuance is spent, keeps redeeming proofs: each one is refused
// (429) but still takes a slot of the spent set, which closes the tokens to every address.
func TestSecSpentSetFilledByOneAddress(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_TOKENS_IP": "1", "DENDRA_FREE_TOKENS_NET48": "1"})
	fixed := time.Now()
	g.trial.now = func() time.Time { return fixed } // all within one challenge TTL
	const attacker, victim = "198.51.100.66:4000", "203.0.113.7:4000"
	if code, doc := secProof(t, g, attacker, nil, nil); code != 200 {
		t.Fatalf("the attacker's only token: %d %v", code, doc)
	}
	codes := map[int]int{}
	start := time.Now()
	for i := 0; i < 3000; i++ {
		code, _ := secProof(t, g, attacker, nil, nil)
		codes[code]++
		if code == 200 {
			t.Fatal("the attacker got a second token")
		}
	}
	t.Logf("attacker: %v answers, spent set = %d, %s", codes, len(g.trial.spent), time.Since(start).Round(time.Millisecond))
	if len(g.trial.spent) != 1 || codes[429] != 3000 {
		t.Errorf("finding S1: refused proofs spent challenges (spent set %d, answers %v)", len(g.trial.spent), codes)
	}
	// The set full of challenges not yet expired: the status says the tokens are closed.
	for i := 0; len(g.trial.spent) < maxSpentChallenges; i++ {
		g.trial.spent[strconv.Itoa(i)] = fixed.Add(time.Hour)
	}
	if st := g.freeStatus(); st["open"] != false || st["reason"] != "free_busy" {
		t.Errorf("a full set of spent challenges: status %v, want closed, free_busy", st)
	}
	for k := range g.trial.spent {
		delete(g.trial.spent, k)
	}
	code, doc := secProof(t, g, victim, nil, nil)
	if code != 200 {
		t.Errorf("finding S1: a fresh address is refused its first token (%d %s) after one other address, "+
			"itself refused every token, redeemed %d proofs", code, errCode(doc), codes[429])
	}
}

// S2a. Behind the trusted proxy, a front that adds its own X-Forwarded-For line after the client's
// (instead of appending to it) lets the client choose its bucket: Header.Get reads the first line.
func TestSecXFFSecondHeaderLine(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "192.0.2.1",
		"DENDRA_FREE_TOKENS_IP": "1"})
	got := 0
	for i := 1; i <= 5; i++ {
		code, _ := secProof(t, g, "192.0.2.1:5000", nil, [][2]string{
			{"X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i)}, // written by the client
			{"X-Forwarded-For", "203.0.113.7"},                // added by the proxy: the real client
		})
		if code == 200 {
			got++
		}
	}
	if got > 1 {
		t.Errorf("finding S2a: one client behind the trusted proxy got %d tokens, cap 1", got)
	}
}

// S2b. A front that writes host:port in X-Forwarded-For: the address does not parse, and each
// source port becomes its own "raw:" bucket.
func TestSecXFFHostPortIsItsOwnBucket(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "192.0.2.1",
		"DENDRA_FREE_TOKENS_IP": "1"})
	got := 0
	for i := 1; i <= 5; i++ {
		code, _ := secProof(t, g, "192.0.2.1:5000", map[string]string{"X-Forwarded-For": fmt.Sprintf("203.0.113.7:%d", 40000+i)}, nil)
		if code == 200 {
			got++
		}
	}
	if got > 1 {
		t.Errorf("finding S2b: one address seen as ip:port got %d tokens, cap 1", got)
	}
}

// S3. One trial token (one proof) is enough to make the gateway hold maxBody bytes per connection,
// for as long as the client keeps the connection open: main.go sets ReadHeaderTimeout only.
func TestSecBodyHeldPerConnectionWithOneToken(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_API_KEY": strings.Repeat("k", 32)})
	tok := takeToken(t, g, "203.0.113.7:4000")
	srv := httptest.NewUnstartedServer(g)
	srv.Config.ReadHeaderTimeout = 30 * time.Second // what main.go::main sets, and nothing else
	srv.Start()
	defer srv.Close()
	const conns = 64
	n := int(g.cfg.maxBody)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var cs []net.Conn
	head := "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n" +
		"Content-Length: " + strconv.Itoa(n) + "\r\nX-Dendra-Trial: " + tok + "\r\n\r\n"
	body := []byte(strings.Repeat("a", n-1)) // all but the last byte
	for i := 0; i < conns; i++ {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte(head))
		c.Write(body)
		cs = append(cs, c)
	}
	time.Sleep(1500 * time.Millisecond)
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	answered := 0
	for _, c := range cs {
		c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		buf := make([]byte, 16)
		if k, _ := c.Read(buf); k > 0 {
			answered++
		}
	}
	for _, c := range cs {
		c.Close()
	}
	delta := int64(after.HeapInuse) - int64(before.HeapInuse)
	t.Logf("%d connections, no operator key, one trial token: heap in use +%d KiB, %d answered", conns, delta/1024, answered)
	if delta > 8<<20 {
		t.Errorf("finding S3: %d anonymous connections hold %d MiB of request buffers (maxBody %d each), none answered: %d",
			conns, delta>>20, n, answered)
	}
}

// S4. Nothing else opens with the free budget: the trial token reaches the free path only, the
// operator key's routes stay closed, and the paid engine is never called.
func TestSecNothingElseOpens(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_API_KEY": strings.Repeat("k", 32)})
	tok := takeToken(t, g, "203.0.113.7:4000")
	for _, p := range []string{"/v1/foo", "/v1/free/../models", "/v1/chat/completions"} {
		code, _ := serveFree(g, "GET", p, "", "203.0.113.7:4000", map[string]string{"Authorization": "Bearer " + tok})
		if code == 200 {
			t.Errorf("GET %s with a trial token: 200", p)
		}
	}
	code, _ := serveFree(g, "POST", "/v1/completions", `{}`, "203.0.113.7:4000", map[string]string{"Authorization": "Bearer " + tok})
	if code == 200 {
		t.Error("POST /v1/completions opens")
	}
	if stub.callCount() != 0 {
		t.Error("the engine ran")
	}
	// A request carrying the operator's key but no trial token is refused: the key does not open the paid path.
	if code, doc := serveFree(g, "POST", "/v1/chat/completions", `{"model":"text-8gb","messages":[{"role":"user","content":"hi"}]}`,
		"203.0.113.7:4000", map[string]string{"Authorization": "Bearer " + strings.Repeat("k", 32)}); code != 401 {
		t.Errorf("operator key without a trial token: %d %v", code, doc)
	}
}

// S7. A free budget on a non-local bind without DENDRA_PUBLIC: the floor may be off
// (DENDRA_ALLOW_NO_FILTER=1) and a configured classifier is not forced closed.
func TestSecNonLocalFreeBudgetWithoutPublic(t *testing.T) {
	env := map[string]string{
		"DENDRA_GW_HOST": "0.0.0.0", "DENDRA_API_KEY": strings.Repeat("k", 32),
		"DENDRA_FREE_TIER": "1", "DENDRA_OUT_ALLOW": "32",
		"DENDRA_FREE_UDNDR_DAY": "100000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000",
		"DENDRA_QUOTA_FILE":        filepath.Join(t.TempDir(), "quota.json"),
		"DENDRA_BLOCKLIST_FILE":    filepath.Join(t.TempDir(), "absent.txt"),
		"DENDRA_ALLOW_NO_FILTER":   "1",
		"DENDRA_GAS_RESERVE_UDNDR": "600",
	}
	cfg, err := loadConfig(envReader(env))
	if err != nil {
		t.Fatal(err)
	}
	code, msg := checkBoot(cfg)
	g := newGateway(cfg, func(string, ...any) {})
	t.Logf("checkBoot = %d %q, filter nil = %v, pow bits = %d", code, msg, g.filter == nil, cfg.powBits)
	if code == 0 && g.filter == nil {
		t.Errorf("finding S7a: a non-local free budget boots with no content filter at all")
	}
	env2 := map[string]string{}
	for k, v := range env {
		env2[k] = v
	}
	delete(env2, "DENDRA_BLOCKLIST_FILE")
	delete(env2, "DENDRA_ALLOW_NO_FILTER")
	env2["DENDRA_GUARD_MODEL"] = "guard"
	env2["DENDRA_FREE_POW_BITS"] = "8"
	cfg2, _ := loadConfig(envReader(env2))
	code2, _ := checkBoot(cfg2)
	g2 := newGateway(cfg2, func(string, ...any) {})
	if code2 == 0 && g2.filter != nil && !g2.filter.cfg.guardFail {
		t.Errorf("finding S7b: a non-local free budget boots with the classifier open on failure (and POW bits %d)", cfg2.powBits)
	}
}
