package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

const deliveryHash = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

func TestMinerReusesRelayClient(t *testing.T) {
	m := miner{id: "m", relay: "http://localhost:80"}
	first, second := m.relayClient(), m.relayClient()
	if first != second {
		t.Fatal("a new relay client would lose the listing cache")
	}
}

func TestSealedDepositRetriesQuickly(t *testing.T) {
	m := miner{dir: t.TempDir()}
	fails := object{}
	for _, ceiling := range []float64{4, 10, 31, 31} {
		if err := m.fail(fails, deliveryKey, "deposit", "sealed response transport failed: connection refused", false, nil); err != nil {
			t.Fatal(err)
		}
		entry := obj(m.failures()[deliveryKey])
		last := entry["last_at"].(json.Number)
		next := entry["next_at"].(json.Number)
		lastAt, _ := last.Float64()
		nextAt, _ := next.Float64()
		if pause := nextAt - lastAt; pause < ceiling-1.001 || pause >= ceiling {
			t.Fatalf("deposit retry in %.3fs, want a jittered pause below %.0fs", pause, ceiling)
		}
	}
}

func TestExpiredDepositRetryDoesNotRun(t *testing.T) {
	now := time.Now()
	m := miner{id: "m1", dir: t.TempDir(), signer: &relay.Signer{}}
	for _, job := range []string{fmt.Sprintf("job%dx01234567", now.Add(-241*time.Second).UnixMilli()), "opaque"} {
		t.Run(job, func(t *testing.T) {
			key := job + "__m1"
			entry := object{"ts": now.Unix(), "request_seen_at": now.Add(-241 * time.Second).UnixMilli(),
				"sealed": object{"nonce": "aa", "ct": "bb"}}
			if job != "opaque" {
				entry["request_seen_at"] = now.UnixMilli()
			}
			prior := object{"kind": "deposit", "failures": 1, "next_at": 0}
			journal, fails := object{key: entry}, object{key: prior}
			if err := m.deliver(key, entry, journal, fails, false); err != nil {
				t.Fatal(err)
			}
			if got, _ := uintValue(obj(fails[key])["failures"]); got != 1 {
				t.Fatalf("an expired deposit retried or attempted to sign: %v", fails[key])
			}
			if journal[key] == nil || entry["deposited"] == true {
				t.Fatalf("expiry changed the pending delivery receipt: %v", journal)
			}
		})
	}
}

func TestLegacyDepositRetryAt31Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := miner{id: "m1", dir: t.TempDir(), signer: &relay.Signer{}}
		last := time.Now().Unix()
		entry := object{"ts": last, "sealed": object{"ct": "bb"}}
		journal := object{deliveryKey: entry}
		prior := object{"kind": "deposit", "failures": 1, "last_at": last, "next_at": last + 1800}
		if err := m.writeFailures(object{deliveryKey: prior}); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			elapsed  time.Duration
			attempts int
		}{
			{31*time.Second - time.Millisecond, 1},
			{31 * time.Second, 2},
		} {
			time.Sleep(time.Until(time.Unix(last, 0).Add(tc.elapsed)))
			if err := m.deliver(deliveryKey, entry, journal, m.failures(), false); err != nil {
				t.Fatal(err)
			}
			saved := obj(m.failures()[deliveryKey])
			if got, _ := uintValue(saved["failures"]); got != uint64(tc.attempts) {
				t.Fatalf("after %s, got %d attempts, want %d", tc.elapsed, got, tc.attempts)
			}
		}
	})
}

func signedDepositMiner(t *testing.T, key string) *miner {
	t.Helper()
	m := miner{id: "m1", dir: t.TempDir(), relay: "http://localhost:80"}
	m.chain.ID = m.id
	fixture := secp256k1.GenPrivKey()
	address, err := bech32.ConvertAndEncode("dendra", fixture.PubKey().Address())
	if err != nil {
		t.Fatal(err)
	}
	m.address = address
	memo, err := relay.CanonicalDigestAt("res", key, m.id, []byte(`{"ct":"bb"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := relay.SignBytes(memo, address, 7, 3)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := fixture.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	fakeCLI(t, fmt.Sprintf(`case "$1 $2" in
    "query auth") echo '{"account":{"account_number":"7","sequence":"3"}}' ;;
    "tx sign") echo '{"auth_info":{"signer_infos":[{"public_key":{"key":"%s"},"mode_info":{"single":{"mode":"SIGN_MODE_LEGACY_AMINO_JSON"}}}]},"signatures":["%s"]}' ;;
    *) exit 2 ;;
    esac`, base64.StdEncoding.EncodeToString(fixture.PubKey().Bytes()), base64.StdEncoding.EncodeToString(sig)))
	return &m
}

func TestDepositFailureReason(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{
		{"conflict", "sealed response deposit returned HTTP 409. The relay did not confirm a successful request. Check the relay status and ask its operator about this HTTP code if it persists. See https://dendranetwork.com/docs/#relay-refusals"},
		{"timeout", "sealed response transport failed: http://localhost:80/res/" + deliveryKey + ": context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := signedDepositMiner(t, deliveryKey)
			workPeer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/res/"+deliveryKey {
					t.Errorf("unexpected relay request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"why":"exists"}`)
			})
			if tc.name == "timeout" {
				http.DefaultTransport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
					return nil, context.DeadlineExceeded
				}
			}
			entry := object{"request_seen_at": time.Now().UnixMilli(), "sealed": object{"ct": "bb"}}
			if err := m.deliver(deliveryKey, entry, object{deliveryKey: entry}, object{}, false); err != nil {
				t.Fatal(err)
			}
			failure := obj(m.failures()[deliveryKey])
			for _, record := range []object{failure, obj(failure["first_failure"])} {
				if record["kind"] != "deposit" || record["why"] != tc.want {
					t.Errorf("recorded %v: %v, want deposit: %s", record["kind"], record["why"], tc.want)
				}
			}
			journal, err := m.journal()
			pending := obj(journal[deliveryKey])
			if err != nil || pending["deposited"] == true || obj(pending["sealed"])["ct"] != "bb" {
				t.Fatalf("pending response = %v, error = %v, want original sealed response for retry", pending, err)
			}
		})
	}
}

func TestDepositRetryPostDeadline(t *testing.T) {
	// Start with a fresh shared transport so the signed POST stays in memory.
	if os.Getenv("DENDRA_TEST_RETRY_POST") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDepositRetryPostDeadline$")
		cmd.Env = append(os.Environ(), "DENDRA_TEST_RETRY_POST=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	const key = "job1700000000000__m1"
	m := signedDepositMiner(t, key)
	synctest.Test(t, func(t *testing.T) {
		var posted atomic.Bool
		base := http.DefaultTransport.(*http.Transport).Clone()
		http.DefaultTransport = base
		base.DialContext = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				req, err := http.ReadRequest(bufio.NewReader(server))
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := io.Copy(io.Discard, req.Body); err != nil {
					t.Error(err)
					return
				}
				posted.Store(req.Method == "POST" && req.URL.Path == "/res/"+key)
				// Leave the response pending until the client closes the connection.
				_, _ = server.Read(make([]byte, 1))
			}()
			return client, nil
		}
		time.Sleep(time.Until(time.Unix(1700000000+239, 0)))
		start := time.Now()
		entry := object{"request_seen_at": start.UnixMilli(), "sealed": object{"ct": "bb"}, "deposit_started": true}
		fails := object{}
		if err := m.deliver(key, entry, object{key: entry}, fails, false); err != nil {
			t.Fatal(err)
		}
		if !posted.Load() || time.Since(start) != time.Second || obj(fails[key])["kind"] != "deposit" {
			t.Fatalf("posted=%v after %s, failure=%v", posted.Load(), time.Since(start), fails[key])
		}
	})
}

func callCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

// An unlisted commitment from 2001 must produce no more chain traffic, even after restart.
func TestDeliveryExpiresUnlistedCommit(t *testing.T) {
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			fmt.Fprint(w, `{"req":[],"res":[]}`)
			return
		}
		w.WriteHeader(404)
	})
	old := "job1000000000000__m1"
	if err := m.writeJournal(object{old: object{"commit": deliveryHash, "deposited": true}}); err != nil {
		t.Fatal(err)
	}
	m.chain.ChainID = "dendra"
	dir := t.TempDir()
	tx, q := filepath.Join(dir, "tx"), filepath.Join(dir, "q")
	fakeCLI(t, `case "$*" in *"tx jobs create-commit"*) echo a >> "`+tx+`"; echo '{"code":18,"raw_log":"index already set","txhash":"`+deliveryHash+`"}';; *"query jobs get-commit"*) echo q >> "`+q+`"; echo '{"commit":{"result_commit":"ffff"}}';; *) exit 1;; esac`)
	m.writeFailures(object{old: object{"kind": "anchor", "why": "commit refused (code 18)", "last_at": 1, "next_at": 0}})
	const rounds = 40
	for i := 0; i < rounds; i++ {
		if err := m.pass(); err != nil {
			t.Fatal(err)
		}
		if i == rounds/2 {
			m = &miner{id: m.id, dir: m.dir, relay: m.relay, chain: m.chain, engine: m.engine, epochAt: time.Now(), done: map[string]bool{}}
		}
		f := m.failures()
		if obj(f[old]) == nil {
			t.Fatal("expiry lost the first refusal")
		}
		obj(f[old])["next_at"] = 0
		m.writeFailures(f)
	}
	broadcasts, queries := callCount(t, tx), callCount(t, q)
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	q0, t0 := callCount(t, q), callCount(t, tx)
	for i := 0; i < 10; i++ {
		if err := m.pass(); err != nil {
			t.Fatal(err)
		}
	}
	j, _ := m.journal()
	f := obj(m.failures()[old])
	t.Logf("Delivery due_passes=%d broadcasts=%d queries=%d backoff_passes=10 backoff_queries=%d backoff_broadcasts=%d journal_kept=%v abandoned=%v counted=%v why=%v",
		rounds, broadcasts, queries, callCount(t, q)-q0, callCount(t, tx)-t0, j[old] != nil, f["abandoned"], f["counted"], f["why"])
	if callCount(t, tx) != 0 || callCount(t, q) != 0 || j[old] != nil || f["abandoned"] != true {
		t.Fatalf("expired commitment replayed or retained: broadcasts=%d queries=%d journal=%v abandoned=%v", callCount(t, tx), callCount(t, q), j[old] != nil, f["abandoned"])
	}
	if first := obj(f["first_failure"]); text(first["why"]) != "commit refused (code 18)" || text(first["kind"]) != "anchor" {
		t.Fatalf("expiry lost the first refusal: %v", first)
	}
}

// A leftover failure record cannot vouch for a newly computed response.
func TestDeliveryRequiresDepositBeforeCommit(t *testing.T) {
	for _, staleAnchor := range []bool{false, true} {
		t.Run(fmt.Sprint("stale_anchor_", staleAnchor), func(t *testing.T) {
			sk, envelope := sealedDelivery(t)
			var posts atomic.Int32
			m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/list":
					deliveryList(w)
				case r.URL.Path == "/req/"+deliveryKey:
					json.NewEncoder(w).Encode(envelope)
				case strings.HasPrefix(r.URL.Path, "/res/"):
					posts.Add(1)
					w.WriteHeader(200)
				default:
					w.WriteHeader(404)
				}
			})
			m.sk = sk
			base := commitAnswerFlags
			t.Cleanup(func() { commitAnswerFlags = base })
			commitAnswerFlags = func(h string) []string { return []string{"--answer-hash", h} }
			if staleAnchor {
				m.writeFailures(object{deliveryKey: object{"kind": "anchor", "why": "commit inclusion not confirmed", "last_at": 1, "next_at": 0, "failures": 1, "counted": 0}})
			}
			m.chain.ChainID = "dendra"
			tx := filepath.Join(t.TempDir(), "tx")
			fakeCLI(t, `case "$*" in *"tx jobs create-commit"*) echo a >> "`+tx+`"; echo '{"code":0,"txhash":"`+deliveryHash+`"}';; *"query tx "*) echo '{"height":"1","code":0,"txhash":"`+deliveryHash+`"}';; *) exit 1;; esac`)
			if err := m.pass(); err != nil {
				t.Fatal(err)
			}
			f := obj(m.failures()[deliveryKey])
			if posts.Load() != 0 || callCount(t, tx) != 0 || f["kind"] != "deposit" {
				t.Fatalf("commit without deposit: broadcasts=%d stage=%v", callCount(t, tx), f["kind"])
			}
			t.Logf("Delivery stale_anchor=%v deposits_posted=%d commit_broadcasts=%d stage=%v why=%v", staleAnchor, posts.Load(), callCount(t, tx), f["kind"], f["why"])
		})
	}
}

func TestDeliveryDepositRetention(t *testing.T) {
	t.Setenv("DENDRA_RELAY_RETENTION", "")
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			fmt.Fprint(w, `{"req":[],"res":[]}`)
			return
		}
		t.Errorf("unexpected relay request: %s", r.URL.Path)
		w.WriteHeader(404)
	})
	for _, tc := range []struct {
		name    string
		age     time.Duration
		expired bool
	}{
		{"restart in retention", 7*24*time.Hour - time.Minute, false},
		{"past retention", 7*24*time.Hour + time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := object{"ts": time.Now().Add(-tc.age).Unix(), "commit": deliveryHash, "sealed": object{"nonce": "aa", "ct": "bb"}}
			if err := m.writeJournal(object{deliveryKey: entry}); err != nil {
				t.Fatal(err)
			}
			m.writeFailures(object{})
			if err := m.pass(); err != nil {
				t.Fatal(err)
			}
			j, err := m.journal()
			f := obj(m.failures()[deliveryKey])
			if err != nil || (j[deliveryKey] == nil) != tc.expired || (f["abandoned"] == true) != tc.expired || (!tc.expired && f["kind"] != "deposit") {
				t.Fatalf("wrong deposit retention: journal=%v kind=%v abandoned=%v err=%v", j[deliveryKey] != nil, f["kind"], f["abandoned"], err)
			}
		})
	}
}

func TestDeliveryRepeatedRefusalPreservesNewerDiagnostic(t *testing.T) {
	m := miner{dir: t.TempDir()}
	var last object
	m.failureNote = func(f object) { last = f }
	fails := object{}
	m.fail(fails, "old", "anchor", "commit refused (code 18)", false, nil)
	m.fail(fails, "new", "fetch", "relay returned HTTP 503", false, nil)
	m.fail(m.failures(), "old", "anchor", "commit refused (code 18)", false, nil)
	if last["job"] != "new" {
		t.Fatalf("repeated refusal replaced newer diagnostic: %v", last)
	}
	f := obj(m.failures()["old"])
	attempts, _ := uintValue(f["failures"])
	if attempts != 2 || obj(f["first_failure"])["why"] != "commit refused (code 18)" {
		t.Fatalf("retry history lost: %v", f)
	}
}

func TestDeliveryLegacyRetentionSurvivesRestart(t *testing.T) {
	t.Setenv("DENDRA_RELAY_RETENTION", "691200") // Eight days.
	m := miner{id: "m1", dir: t.TempDir()}
	j := object{deliveryKey: object{"commit": deliveryHash}}
	start := time.Now()
	for _, elapsed := range []time.Duration{0, 7*24*time.Hour + time.Minute, 8*24*time.Hour + time.Second} {
		expired, err := m.expireDelivery(deliveryKey, obj(j[deliveryKey]), j, m.failures(), start.Add(elapsed))
		if err != nil || expired != (elapsed > 8*24*time.Hour) {
			t.Fatalf("legacy delivery at %v: expired=%v err=%v", elapsed, expired, err)
		}
		j, err = m.journal()
		if err != nil {
			t.Fatal(err)
		}
		if !expired {
			ts, _ := uintValue(obj(j[deliveryKey])["ts"])
			if int64(ts) != start.Unix() {
				t.Fatalf("legacy retry window moved: timestamp=%d", ts)
			}
		}
	}
}

func TestDeliveryKeepsJournalIfExpiryCannotBeRecorded(t *testing.T) {
	m := miner{id: "m1", dir: t.TempDir()}
	j := object{deliveryKey: object{"ts": 1, "commit": deliveryHash}}
	if err := m.writeJournal(j); err != nil {
		t.Fatal(err)
	}
	fails := m.failures()
	if err := os.Mkdir(filepath.Join(m.dir, failuresName), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := m.expireDelivery(deliveryKey, obj(j[deliveryKey]), j, fails, time.Now())
	saved, readErr := m.journal()
	if err == nil || readErr != nil || saved[deliveryKey] == nil {
		t.Fatalf("expiry discarded pending answer before saving refusal: %v, %v", err, readErr)
	}
}
