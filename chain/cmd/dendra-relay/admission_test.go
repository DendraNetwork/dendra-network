package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const allowedBinary = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func admissionCall(r *relay, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	return out
}

func binaryRelay(t *testing.T, mode string) (*relay, testKey) {
	t.Helper()
	r := newTestRelay(t, func(c *config) {
		*c = loadConfig(mapGetter{"DENDRA_BINARY_ADMISSION": mode, "DENDRA_BINARY_ALLOW": allowedBinary,
			"DENDRA_RELAY_REGISTRY": "http://registry.invalid", "DENDRA_RELAY_TOKEN": "fixture"}.Get, c.storeDir)
	})
	k := newTestKey(t)
	r.registry = newFakeRegistry(map[string]string{"m1": k.address, "m2": k.address})
	return r, k
}

func sessionFor(t *testing.T, r *relay, mid string) string {
	t.Helper()
	resp := admissionCall(r, "GET", "/admission/"+mid, nil, nil)
	var reply struct{ Session string }
	if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &reply) != nil || len(reply.Session) != 64 || resp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("challenge for %s: %d %s", mid, resp.Code, resp.Body)
	}
	return reply.Session
}

func proofBody(session, hash string) []byte {
	return []byte(fmt.Sprintf(`{"session":%q,"sha256":%q}`, session, hash))
}

func TestBinaryAdmissionPolicy(t *testing.T) {
	for _, tc := range []struct {
		mode, allow, registry string
		bad                   bool
	}{
		{"", "", "", false}, {"observe", allowedBinary, "", false}, {"required", allowedBinary, "http://registry.invalid", false},
		{"require", allowedBinary, "http://registry.invalid", true}, {"required", "", "http://registry.invalid", true},
		{"required", allowedBinary, "", true}, {"observe", "bad", "", true},
	} {
		c := loadConfig(mapGetter{"DENDRA_BINARY_ADMISSION": tc.mode, "DENDRA_BINARY_ALLOW": tc.allow, "DENDRA_RELAY_REGISTRY": tc.registry}.Get, ".")
		if (c.startErr != "") != tc.bad {
			t.Errorf("%+v: startup error %q", tc, c.startErr)
		}
	}
}

func TestBinaryAdmissionAtAssignment(t *testing.T) {
	for _, mode := range []string{"", "required"} {
		t.Run(map[string]string{"": "observe", "required": "required"}[mode], func(t *testing.T) {
			r, k := binaryRelay(t, mode)
			now := 1000.0
			r.now = func() float64 { return now }
			wantMissing := 200
			if mode == "required" {
				wantMissing = 403
			}
			token := map[string]string{"X-Dendra-Token": "fixture"}
			ask := func(mid string, want int, verdict string) {
				t.Helper()
				log := captureStdout(t, func() {
					resp := admissionCall(r, "POST", "/req/job__"+mid, []byte("{}"), token)
					if resp.Code != want {
						t.Errorf("assignment for %s: %d, want %d", mid, resp.Code, want)
					}
				})
				if !strings.Contains(log, "binary admission") || !strings.Contains(log, verdict) {
					t.Errorf("assignment log %q lacks %q", log, verdict)
				}
			}
			ask("m1", wantMissing, "missing")
			session := sessionFor(t, r, "m1")
			body := proofBody(session, allowedBinary)
			sign := swHeaders(t, k, "admission", "m1", body, "m1", 0)
			proofLog := captureStdout(t, func() {
				resp := admissionCall(r, "POST", "/admission/m1", body, sign)
				if resp.Code != 200 {
					t.Errorf("valid proof: %d %s", resp.Code, resp.Body)
				}
			})
			if !strings.Contains(proofLog, allowedBinary) || strings.Contains(proofLog, session) {
				t.Fatalf("expected the verified digest in the proof log: %s", proofLog)
			}
			ask("m1", 200, "verified")
			ask("m2", wantMissing, "missing")
			// A rejected measurement must leave the assignment policy in control.
			bad := proofBody(sessionFor(t, r, "m2"), strings.Repeat("a", 64))
			rejected := admissionCall(r, "POST", "/admission/m2", bad, swHeaders(t, k, "admission", "m2", bad, "m2", 0))
			if rejected.Code != 403 {
				t.Fatalf("unlisted measurement: %d", rejected.Code)
			}
			ask("m2", wantMissing, "missing")

			now += 1800
			ask("m1", wantMissing, "expired")
		})
	}
}

func TestBinaryProofRefusals(t *testing.T) {
	for _, tc := range []string{"changed after signing", "unlisted", "foreign operator", "token only", "other miner", "other relay", "expired challenge", "replay"} {
		t.Run(tc, func(t *testing.T) {
			r, k := binaryRelay(t, "required")
			now := 1000.0
			r.now = func() float64 { return now }
			session := sessionFor(t, r, "m1")
			mid, hash := "m1", allowedBinary
			switch tc {
			case "other miner":
				mid = "m2"
				sessionFor(t, r, mid)
			case "other relay":
				other, _ := binaryRelay(t, "required")
				session = sessionFor(t, other, mid)
			case "expired challenge":
				now += 60
			case "unlisted":
				hash = strings.Repeat("a", 64)
			case "foreign operator":
				k = newTestKey(t)
			}
			body := proofBody(session, hash)
			sign := swHeaders(t, k, "admission", mid, body, mid, 0)
			if tc == "changed after signing" {
				sign = swHeaders(t, k, "admission", mid, proofBody(session, strings.Repeat("a", 64)), mid, 0)
			}
			if tc == "token only" {
				sign = map[string]string{"X-Dendra-Token": "fixture"}
			}
			if tc == "replay" {
				if resp := admissionCall(r, "POST", "/admission/"+mid, body, sign); resp.Code != 200 {
					t.Fatal(resp.Body)
				}
			}
			resp := admissionCall(r, "POST", "/admission/"+mid, body, sign)
			if resp.Code < 400 {
				t.Fatalf("accepted %s: %d", tc, resp.Code)
			}
			if tc == "unlisted" {
				stats := r.signStatsSnapshot()
				if stats.unattributed != 0 || stats.attributed != 1 {
					t.Fatalf("the registered operator signed the unlisted executable: attributed=%d unattributed=%d", stats.attributed, stats.unattributed)
				}
			}
			if tc != "replay" && admissionCall(r, "POST", "/req/job__"+mid, []byte("{}"), map[string]string{"X-Dendra-Token": "fixture"}).Code != 403 {
				t.Fatal("failed proof granted admission")
			}
		})
	}
}

func TestBinarySessionConsumedOnce(t *testing.T) {
	r, k := binaryRelay(t, "required")
	session := sessionFor(t, r, "m1")
	if sessionFor(t, r, "m1") != session {
		t.Fatal("second challenge displaced the first")
	}
	body := proofBody(session, allowedBinary)
	sign := swHeaders(t, k, "admission", "m1", body, "m1", 0)
	srv := testServer(t, r)
	codes := make(chan int, 8)
	var wg sync.WaitGroup
	for range cap(codes) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, _ := postBody(t, srv.URL, "admission/m1", body, sign)
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	n := 0
	for c := range codes {
		switch c {
		case http.StatusOK:
			n++
		case http.StatusForbidden:
		default:
			t.Errorf("unexpected response to concurrent proof: %d", c)
		}
	}
	if n != 1 {
		t.Fatalf("same session accepted %d times", n)
	}
	if sessionFor(t, r, "m1") == session {
		t.Fatal("used challenge issued again")
	}
}

func TestBinaryAdmissionSignedPayerRetry(t *testing.T) {
	r, k := binaryRelay(t, "required")
	r.cfg.signMode = "enforce"
	r.cfg.requestPrice = 1
	payer := newTestKey(t)
	r.jobs = newFakeJobs(map[string]string{"jobPaid5": payer.address})
	job := newC37Tables([]string{"m1"})
	r.jobDocReader, r.committeeReader = job.readJob, job.readCommittee
	body := []byte("{}")
	headers := swHeaders(t, payer, "req", "jobPaid5__m1", body, "m1", 10)
	post := func() *httptest.ResponseRecorder { return admissionCall(r, "POST", "/req/jobPaid5__m1", body, headers) }
	if got := post(); got.Code != 401 || !strings.Contains(got.Body.String(), "NOT_ATTESTED") {
		t.Fatalf("before admission: %d %s", got.Code, got.Body)
	}
	proof := proofBody(sessionFor(t, r, "m1"), allowedBinary)
	resp := admissionCall(r, "POST", "/admission/m1", proof, swHeaders(t, k, "admission", "m1", proof, "m1", 0))
	if resp.Code != 200 {
		t.Fatal(resp.Body)
	}
	if got := post(); got.Code != 200 {
		t.Fatalf("identical signed assignment after admission: %d %s", got.Code, got.Body)
	}
}

func TestBinaryAdmissionEndsWithOperatorOrRelay(t *testing.T) {
	r, k := binaryRelay(t, "required")
	proof := proofBody(sessionFor(t, r, "m1"), allowedBinary)
	h := swHeaders(t, k, "admission", "m1", proof, "m1", 0)
	if resp := admissionCall(r, "POST", "/admission/m1", proof, h); resp.Code != 200 {
		t.Fatal(resp.Body)
	}
	ask := func(r *relay) int {
		return admissionCall(r, "POST", "/req/job__m1", []byte("{}"), map[string]string{"X-Dendra-Token": "fixture"}).Code
	}
	if ask(r) != 200 {
		t.Fatal("valid session refused")
	}
	// Reopen the same store as a new relay process.
	restarted := newRelay(r.cfg)
	if _, err := restarted.bootStore(); err != nil {
		t.Fatal(err)
	}
	restarted.registry = r.registry
	if ask(restarted) != 403 || admissionCall(restarted, "POST", "/admission/m1", proof, h).Code != 403 {
		t.Fatal("old session survived a relay restart")
	}
	r.registry = newFakeRegistry(map[string]string{"m1": newTestKey(t).address})
	if ask(r) != 403 {
		t.Fatal("the previous operator's grant followed the miner ID")
	}
}
