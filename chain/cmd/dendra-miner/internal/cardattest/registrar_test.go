package cardattest_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/cardattest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The Registrar with the real client, a fake attestor over HTTP and the kit's fake CLI (a `dendrad` script first on
// PATH, as internal/identity's benches): the stake each answer of the attestor leads to (R227).

const (
	kitAddress = "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2"
	block      = int64(1_800_000_000)
	minStake   = "30000000"
)

var (
	attestHash = strings.Repeat("CD", 32)
	minerHash  = strings.Repeat("AB", 32)
)

// cli puts the fake `dendrad` on PATH: an open phase whose entry stake is 0 for days (the launch schedule), a node
// whose height grows by one at each status read, a registry that holds the miner once a create-miner carried at least
// accept, and the statement attestHash names when statement.json is in its directory.
func cli(t *testing.T, accept int64) string {
	t.Helper()
	dir := t.TempDir()
	at := time.Unix(block, 0).UTC().Format(time.RFC3339Nano)
	phase := fmt.Sprintf(`{"enabled":true,"ramp_start_time":"%d","ramp_end_time":"%d","end_time":"%d"}`, block+10*86400, block+20*86400, block+30*86400)
	script := `#!/bin/sh
D=$(dirname "$0")
echo "$*" >> "$D/calls.log"
stake=""; seen=0; n=0
for a in "$@"; do if [ "$seen" = 1 ]; then n=$((n+1)); [ "$n" = 4 ] && stake="$a"; fi; [ "$a" = "--" ] && seen=1; done
case "$*" in
  "query jobs get-miner"*) if [ -f "$D/registered" ]; then echo '{"miner":{"miner_id":"dm1x","creator":"` + kitAddress + `","operator":"` + kitAddress + `","stake":"'"$(cat "$D/registered")"'"}}'; else echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1; fi ;;
  "query jobs params"*) echo '{"params":{"min_stake":"` + minStake + `","open_phase":` + phase + `}}' ;;
  "status"*) h=$(cat "$D/height" 2>/dev/null || echo 40); h=$((h+1)); echo "$h" > "$D/height"; echo '{"sync_info":{"latest_block_height":"'"$h"'","latest_block_time":"` + at + `","catching_up":false}}' ;;
  "query tx ` + attestHash + `"*) if [ -f "$D/statement.json" ]; then cat "$D/statement.json"; else echo "Error: tx not found" >&2; exit 1; fi ;;
  "query tx"*) echo '{"txhash":"` + minerHash + `","height":"41","code":0}' ;;
  "query bank balances"*) echo '{"balances":[]}' ;;
  "tx jobs create-miner"*) echo "$stake" >> "$D/stakes.log"; if [ "$stake" -ge ` + strconv.FormatInt(accept, 10) + ` ]; then echo "$stake" > "$D/registered"; fi; echo '{"txhash":"` + minerHash + `","code":0}' ;;
  *) echo "Error: not in the bench" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	chaincli.Use(nil)
	return dir
}

func statement(t *testing.T, dir string, recorded int) {
	t.Helper()
	doc := fmt.Sprintf(`{"height":"42","txhash":"%s","code":0,"events":[{"type":"cards_attested","attributes":[{"key":"recorded","value":"%d","index":true}]}],`+
		`"tx":{"@type":"/cosmos.tx.v1beta1.Tx","body":{"messages":[{"@type":"/dendra.jobs.v1.MsgAttestCards","attestor":"dendra1attestor",`+
		`"attestations":[{"address":"%s","class":"CARD_CLASS_UNKNOWN","expires_at":"%d","attestation_epoch":"42"}]}]}}}`,
		attestHash, recorded, kitAddress, block+86400)
	if err := os.WriteFile(filepath.Join(dir, "statement.json"), []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
}

type attestorBench struct {
	mu      sync.Mutex
	health  string
	answers []string // "code body"
	heights []uint64
}

func (a *attestorBench) serve(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if r.URL.Path == "/health" {
			if a.health == "mute" {
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					conn.Close()
				}
				return
			}
			fmt.Fprint(w, `{"service":"dendra-attestor","status":"ok"}`)
			return
		}
		h, _ := strconv.ParseUint(r.Header.Get("X-Dendra-Height"), 10, 64)
		a.heights = append(a.heights, h)
		code, body, _ := strings.Cut(a.answers[min(len(a.heights)-1, len(a.answers)-1)], " ")
		n, _ := strconv.Atoi(code)
		w.WriteHeader(n)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// client is cardattest.Open's client but for the signature and the report, which need the key and the reader: the
// node, the transactions and the HTTP are the real paths over the fake CLI and the fake attestor.
func client(url string, chain *chaincli.Chain) *cardattest.Client {
	return &cardattest.Client{URL: url, Address: kitAddress, Deps: cardattest.Deps{
		Get: cardattest.Get, Post: cardattest.Post,
		Head: func() (cardattest.Head, bool) { return cardattest.HeadOf(chain.Status()) },
		Sign: func(body []byte, height uint64) (map[string]string, error) {
			return map[string]string{"X-Dendra-Height": strconv.FormatUint(height, 10)}, nil
		},
		Body: func() []byte { return []byte(`{"schema":1}`) },
		Tx: func(hash string) (wire.Object, bool) {
			d, err := chain.Read("query", "tx", hash, "--output", "json")
			return d, err == nil
		},
		Sleep: func(time.Duration) {},
	}}
}

func stakes(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "stakes.log"))
	return strings.Join(strings.Fields(string(b)), " ")
}

// Since R273 every registration carries the stake the chain requires, card or not (0 in this welcome): the card only
// keeps it out of the cap, so whatever the attestor answers, the stake sent is the same; the requests still follow
// the attestor's answers.
func TestRegistrarStakeOverTheAttestorsAnswers(t *testing.T) {
	sent := `200 {"status":"sent","txhash":"` + attestHash + `"}`
	attested := `200 {"status":"attested","txhash":"` + attestHash + `"}`
	cases := []struct {
		name      string
		absent    bool
		health    string
		answers   []string
		recorded  int // -1: the chain shows no statement
		stake     string
		requested int
	}{
		{"attestor absent", true, "", nil, -1, "0", 0},
		{"attestor mute", false, "mute", []string{sent}, 1, "0", 0},
		{"503", false, "", []string{`503 {"error":"not sent"}`}, 1, "0", 1},
		{"409 at each block", false, "", []string{`409 {"error":"older than the last request"}`}, 1, "0", 4},
		{"not attested", false, "", []string{`200 {"status":"not attested"}`}, 1, "0", 1},
		{"sent, not recorded", false, "", []string{sent}, -1, "0", 1},
		{"sent, recorded 0", false, "", []string{sent}, 0, "0", 1},
		{"sent and recorded", false, "", []string{sent}, 1, "0", 1},
		{"attested and recorded", false, "", []string{attested}, 1, "0", 1},
		{"409, then attested", false, "", []string{`409 {"error":"older than the last request"}`, attested}, 1, "0", 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := cli(t, 0)
			if c.recorded >= 0 {
				statement(t, dir, c.recorded)
			}
			bench := &attestorBench{health: c.health, answers: c.answers}
			url := ""
			if c.absent {
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				url = "http://" + l.Addr().String()
				l.Close()
			} else {
				url = bench.serve(t)
			}
			chain := &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}
			r := &identity.Registrar{Chain: chain, ID: "dm1x", Addr: kitAddress, EncPub: "aa", VRFPub: "bb", StakeMax: 40000000,
				Sleep: func(time.Duration) {}, Attest: client(url, chain)}
			if st, why := r.Attempt(); st != identity.Registered || why != "" {
				t.Fatalf("%s %s", st, why)
			}
			if got := stakes(dir); got != c.stake {
				t.Fatalf("stakes sent %q, want %q", got, c.stake)
			}
			if len(bench.heights) != c.requested {
				t.Fatalf("%d requests, want %d", len(bench.heights), c.requested)
			}
			for i := 1; i < len(bench.heights); i++ {
				if bench.heights[i] <= bench.heights[i-1] {
					t.Fatalf("signed heights %v", bench.heights)
				}
			}
		})
	}
}

// The chain does not take the registration: the next attempt sends the stake the chain requires again, never
// min_stake, a stake the kit would guess (before R273 it fell back to it); the attestor is asked at each attempt
// under min_stake, its card keeping the registration out of the cap.
func TestRegistrarChainRefusesTheLowStake(t *testing.T) {
	dir := cli(t, 30000000)
	statement(t, dir, 1)
	bench := &attestorBench{answers: []string{`200 {"status":"attested","txhash":"` + attestHash + `"}`}}
	url := bench.serve(t)
	chain := &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}
	r := &identity.Registrar{Chain: chain, ID: "dm1x", Addr: kitAddress, EncPub: "aa", VRFPub: "bb", StakeMax: 40000000,
		Sleep: func(time.Duration) {}, Attest: client(url, chain)}
	for i := 0; i < 2; i++ {
		if st, why := r.Attempt(); st != identity.Refused || why != "chain_refused" {
			t.Fatalf("attempt %d: %s %s", i+1, st, why)
		}
	}
	if got := stakes(dir); got != "0 0 0 0 0 0" {
		t.Fatalf("stakes %q", got)
	}
}
