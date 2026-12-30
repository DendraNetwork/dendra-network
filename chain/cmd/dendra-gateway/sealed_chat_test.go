package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A comparison can report a mismatch and still count toward settlement.
func TestSealedChatPaymentPremise(t *testing.T) {
	cfg, err := loadConfig(envReader(map[string]string{"DENDRA_CHAIN_READ": "rest"}))
	require.NoError(t, err)
	c := newChainClient(cfg, t.Logf)
	c.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, record("job7", "dm1", "", strings.Repeat("a", 64)))
	}))
	a := &openedAnswer{miner: "dm1", bytes: []byte("different"), salt: benchSalt}
	meter := &txMeter{}
	meter.compareLater("job7", a, nil)
	if c.commitsAnchored("job7", []string{"dm1"}, meter) != 1 || !a.counted.Load() {
		t.Fatal("expected a counted commit and a mismatch")
	}
}

func TestSealedChatBoot(t *testing.T) {
	for _, mode := range []string{"", "1", "disposable"} {
		c, err := loadConfig(envReader(map[string]string{"DENDRA_SEALED_CHAT": mode}))
		require.NoError(t, err)
		code, msg := checkBoot(c)
		if (code == 0) != (mode == "") {
			t.Errorf("mode %q without a disposable chain gave %d %s", mode, code, msg)
		}
	}
}

func TestSealedChatRoutes(t *testing.T) {
	for _, fault := range []string{"off", "no initial key", "wrong bearer", "wrong job", "empty", "large", "missing", "late", "expired", "rollback", "rotation", "redraw", "no key", "no draw", "relay conflict", "relay timeout", "relay rotation", "answer missing", "answer late", "answer rotation", "ok"} {
		t.Run(fault, func(t *testing.T) {
			g, reads, puts := sealedFixture(t, fault)
			call := func(method, path string, n int) int {
				r := httptest.NewRequest(method, "/v1/chat/sealed/"+path, bytes.NewReader(make([]byte, n)))
				if fault != "wrong bearer" {
					r.Header.Set("Authorization", "Bearer browser")
				}
				r.Header.Set("Content-Type", "application/octet-stream")
				r.Header.Set("X-Dendra-Job", "job7")
				if fault == "wrong job" {
					r.Header.Set("X-Dendra-Job", "job8")
				}
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				return w.Code
			}
			if fault == "no draw" {
				if call("POST", "prompt", 100) < 400 || *puts != 0 {
					t.Fatal("deposit before draw")
				}
				return
			}
			code := call("GET", "draw", 0)
			if fault == "no initial key" {
				if code != 409 || *puts != 0 {
					t.Fatal("draw has no anchored key")
				}
				return
			}
			if fault == "off" || fault == "wrong bearer" {
				if code < 400 || *reads != 0 || call("POST", "prompt", 100) < 400 || call("GET", "answer", 0) < 400 || *puts != 0 {
					t.Fatal("closed route was reached")
				}
				return
			}
			if code != 200 {
				t.Fatalf("draw gave %d", code)
			}
			n := 100
			if fault == "empty" {
				n = 60
			}
			if fault == "large" {
				n = 1085
			}
			code = call("POST", "prompt", n)
			success := fault == "ok" || strings.HasPrefix(fault, "answer ")
			if (code == 200) != success {
				t.Fatalf("deposit gave %d", code)
			}
			if call("POST", "prompt", n) == 200 {
				t.Fatal("a second deposit succeeded")
			}
			if !success && call("GET", "answer", 0) == 200 {
				t.Fatal("an answer was given without a confirmed deposit")
			}
			want := 0
			if success && (call("GET", "answer", 0) == 200) != (fault == "ok") {
				t.Fatal("wrong answer status")
			}
			if success || strings.HasPrefix(fault, "relay ") {
				want = 1
			}
			if *puts != want {
				t.Fatalf("relay got %d calls, want %d", *puts, want)
			}
		})
	}
}

func sealedFixture(t *testing.T, fault string) (*gateway, *int, *int) {
	t.Helper()
	c, err := loadConfig(envReader(map[string]string{"DENDRA_SEALED_CHAT": "disposable", "DENDRA_API_KEY": "browser", "DENDRA_RELAY_TOKEN": "bench"}))
	require.NoError(t, err)
	d := chatDraw{Job: "job7", Miner: "dm1", Opened: 10, Until: 18, Public: strings.Repeat("12", 32)}
	if fault == "no initial key" {
		d.Public = ""
	}
	head := int64(12)
	reads, puts := 0, 0
	c.sealed = &sealedChat{until: time.Now().Add(time.Second * 45), read: func() (chatDraw, int64) {
		reads++
		if reads > 1 {
			switch fault {
			case "missing":
				return chatDraw{}, 0
			case "late":
				c.sealed.until = time.Now()
			case "expired":
				head = 18
			case "rollback":
				head = 11
			case "no key":
				d.Public = ""
			case "rotation":
				d.Public = strings.Repeat("34", 32)
			case "redraw":
				d.Miner = "dm2"
			}
		}
		return d, head
	}}
	if fault == "off" {
		c.sealedMode = "off"
	}
	if code, msg := checkBoot(c); code != 0 {
		t.Fatal(msg)
	}
	g := newGateway(c, t.Logf)
	g.jobs.(*networkJobs).relay.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			switch fault {
			case "answer missing":
				w.WriteHeader(404)
			case "answer late":
				c.sealed.until = time.Now()
			case "answer rotation":
				d.Miner = "dm2"
			}
			fmt.Fprint(w, `{"nonce":"0123","ct":"0123"}`)
			return
		}
		puts++
		if fault == "relay timeout" {
			c.sealed.until = time.Now()
		}
		if fault == "relay rotation" {
			d.Miner = "dm2"
		}
		if fault == "relay conflict" {
			w.WriteHeader(409)
		}
	}))
	return g, &reads, &puts

}

func TestSealedChatRequiresCompleteSettings(t *testing.T) {
	for _, fault := range []string{"empty", "unknown", "public", "bind", "signer", "budget", "workload", "token", "bearer", "reader", "clock", "window"} {
		t.Run(fault, func(t *testing.T) {
			env := map[string]string{"DENDRA_SEALED_CHAT": "disposable", "DENDRA_API_KEY": "browser", "DENDRA_RELAY_TOKEN": "bench"}
			if fault == "empty" {
				env["DENDRA_SEALED_CHAT"] = ""
			}
			c, err := loadConfig(envReader(env), func(k string) (string, bool) { v, ok := env[k]; return v, ok })
			if err != nil {
				if fault == "empty" {
					return
				}
				t.Fatal(err)
			}
			c.sealed = &sealedChat{until: time.Now().Add(time.Second * 10), read: func() (chatDraw, int64) { return chatDraw{}, 0 }}
			switch fault {
			case "unknown":
				c.sealedMode = "yes"
			case "public":
				c.publicEnv = "1"
				c.apiKey = strings.Repeat("a", 32)
			case "bind":
				c.host = "0.0.0.0"
				c.freeTier = false
			case "signer":
				c.signKey = "signer"
			case "budget":
				c.freeBudget = true
			case "workload":
				c.workloadGate = true
			case "token":
				c.relayToken = ""
			case "bearer":
				c.apiKey = ""
			case "reader":
				c.sealed.read = nil
			case "clock":
				c.sealed.until = time.Now()
			case "window":
				c.sealed.until = time.Now().Add(time.Hour)
			}
			if code, msg := checkBoot(c); code == 0 || !strings.Contains(msg, "DENDRA_SEALED_CHAT") {
				t.Fatalf("expected a sealed chat refusal, got %d %q", code, msg)
			}
		})
	}
}
