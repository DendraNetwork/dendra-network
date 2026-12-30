package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// Serve the actual clients without binding a socket.
func workPeer(t *testing.T, handle http.HandlerFunc) {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = &http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			r, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			w := httptest.NewRecorder()
			handle(w, r)
			w.Result().Write(server)
		}()
		return client, nil
	}}
}

func TestPayableDeposit(t *testing.T) {
	const sealed = `{"ct":"bb","nonce":"aa"}`
	for _, tc := range []struct {
		name      string
		age, head int
		state     string
		listed    bool
		posts     int
		delivered bool
	}{
		{"retry after the first wait", 250, 197, "open", false, 2, true},
		{"two blocks left", 250, 198, "open", false, 1, false},
		{"closed", 250, 110, "refunded", false, 1, false},
		{"hard stop", 600, 110, "open", false, 1, false},
		{"receipt after timeout", 601, 200, "open", true, 1, true},
		{"unreadable chain", 250, 0, "open", false, 1, false},
		{"no fee", 250, 197, "open", false, 1, false},
		{"another job", 250, 197, "open", false, 1, false},
		{"checked just now", 250, 197, "open", false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := miner{id: "m1", dir: t.TempDir(), relay: "http://localhost", done: map[string]bool{}}
			m.chain.ID, m.chain.ChainID, m.chain.Node = m.id, "bench", "http://localhost"
			fixture := secp256k1.GenPrivKey()
			m.address, _ = bech32.ConvertAndEncode("dendra", fixture.PubKey().Address())
			memo, _ := relay.CanonicalDigestAt("res", deliveryKey, m.id, []byte(sealed), 0)
			msg, _ := relay.SignBytes(memo, m.address, 7, 3)
			sig, _ := fixture.Sign(msg)
			fee, id := "1", "w123"
			switch tc.name {
			case "no fee":
				fee = "0"
			case "another job":
				id = "w124"
			}
			fakeCLI(t, fmt.Sprintf(`case "$1 $2 $3" in
      "status "*) echo '{"node_info":{"network":"bench"},"sync_info":{"catching_up":false,"latest_block_height":"%d","latest_block_time":"%s"}}' ;;
      "query jobs params") echo '{"params":{"job_early_expiry_blocks":"100"}}' ;;
      "query jobs get-job") echo '{"job":{"job_id":"%s","state":"%s","fee":"%s"}}' ;;
      "query auth account") echo '{"account":{"account_number":"7","sequence":"3"}}' ;;
      "tx sign "*) echo '{"auth_info":{"signer_infos":[{"public_key":{"key":"%s"},"mode_info":{"single":{"mode":"SIGN_MODE_LEGACY_AMINO_JSON"}}}]},"signatures":["%s"]}' ;;
      *) exit 1 ;;
   esac`, tc.head, time.Now().UTC().Format(time.RFC3339), id, tc.state, fee, base64.StdEncoding.EncodeToString(fixture.PubKey().Bytes()), base64.StdEncoding.EncodeToString(sig)))
			var posts atomic.Int32
			workPeer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/abci_query":
					key := []byte("job_pool_freeze_height/value/" + deliveryJob)
					if r.URL.Query().Get("data") != "0x"+hex.EncodeToString(key) {
						t.Error(r.URL)
					}
					fmt.Fprintf(w, `{"result":{"response":{"height":"%d","key":"%s","value":"%s"}}}`, tc.head, base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, 99)))
				case "/res/" + deliveryKey:
					if r.Method == "GET" {
						fmt.Fprint(w, sealed)
						return
					}
					b, _ := io.ReadAll(r.Body)
					if string(b) != sealed {
						t.Errorf("changed answer %s", b)
					}
					if posts.Add(1) == 1 {
						w.WriteHeader(503)
					}
				default:
					t.Error(r.URL)
				}
			})
			entry := object{"ts": time.Now().Unix(), "request_seen_at": time.Now().Add(-time.Duration(tc.age) * time.Second).UnixMilli(), "sealed": object{"nonce": "aa", "ct": "bb"}}
			journal, fails := object{deliveryKey: entry}, object{}
			if err := m.deliver(deliveryKey, entry, journal, fails, false); err != nil {
				t.Fatal(err)
			}
			journal, err := m.journal()
			if err != nil {
				t.Fatal(err)
			}
			entry, fails = obj(journal[deliveryKey]), m.failures()
			obj(fails[deliveryKey])["next_at"] = 0
			if tc.name == "checked just now" {
				obj(fails[deliveryKey])["check_after"] = json.Number(strconv.FormatInt(time.Now().Unix()+30, 10)) // as the file gives it back
			}
			if err := m.deliver(deliveryKey, entry, journal, fails, tc.listed); err != nil {
				t.Fatal(err)
			}
			if int(posts.Load()) != tc.posts || (entry["deposited"] == true) != tc.delivered {
				t.Fatalf("posts=%d, receipt=%v, failures=%v", posts.Load(), entry["deposited"], fails)
			}
		})
	}
}

func TestUnreadableDepositBound(t *testing.T) {
	m := miner{id: "m1", dir: t.TempDir(), signer: &relay.Signer{}}
	e := object{"ts": time.Now().Unix(), "sealed": object{"ct": "bb"}}
	for range 8 {
		f := m.failures()
		if prior := obj(f[deliveryKey]); prior != nil {
			prior["next_at"] = 0
		}
		if err := m.deliver(deliveryKey, e, object{deliveryKey: e}, f, false); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := uintValue(obj(m.failures()[deliveryKey])["failures"]); n != 3 {
		t.Fatalf("got %d attempts, want three", n)
	}
}
