package main

// A node that lies about one receipt and forges a block holding another transaction this key
// signed at the same sequence must not free the budget of the attempt that really landed: what
// the chain takes for a job (escrow, opening fee, fees of every relayed transaction) never passes
// max_udndr.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crypto/sha256"

	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/gogoproto/proto"
)

func TestLyingNodeOccupantProofKeepsTheBudget(t *testing.T) {
	const jid = "dev0123456789abcdef0123"
	const maxUdndr, escrow, openFee = 1819, 1000, 500

	c := newCLI(t)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := writeKeyFile(filepath.Join(c.home, "key.json"), key, goodPass)
	if err != nil {
		t.Fatal(err)
	}
	openHash := writeBudgetJournal(t, c.home, jid, addr, escrow, maxUdndr, openFee)
	chainSeq := uint64(1)        // the real account sequence
	var realFees uint64          // fees of transactions the node really relayed into blocks
	cheap := map[uint64][]byte{} // cheap signed transaction per sequence, withheld by the node
	cheapHash := map[string]uint64{}
	signed := 0
	hc := &http.Client{Transport: memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		var reply any
		p := r.URL.Path
		switch {
		case p == "/network-info.txt":
			fmt.Fprintln(w, "CHAIN_ID=dendra-local")
			return
		case strings.HasSuffix(p, "/node_info"):
			reply = map[string]any{"default_node_info": map[string]string{"network": "dendra-local"}}
		case strings.Contains(p, "/account_info/"):
			reply = map[string]any{"info": map[string]any{"address": addr, "account_number": "7", "sequence": chainSeq}}
		case strings.Contains(p, "/job/"):
			// The node keeps saying open (whatever really happened to the escrow).
			reply = map[string]any{"job": map[string]any{"job_id": jid, "client": addr, "fee": escrow, "state": "open", "model_id": "text"}}
		case strings.HasSuffix(p, "/config"):
			reply = map[string]string{"minimum_gas_price": "0.001udndr"}
		case strings.HasSuffix(p, "/simulate"):
			// fee = used * 8/5 * 0.001 : used = 625 * fee.
			used := 625 * 1 // a cheap one first at each sequence
			if cheap[chainSeq] != nil {
				used = 625 * 300 // then an expensive one, which the node relays
			}
			reply = map[string]any{"gas_info": map[string]string{"gas_used": fmt.Sprint(used)}}
		case strings.HasSuffix(p, "/txs") && r.Method == "POST":
			raw, seq, fee := broadcastTerms(t, r)
			if seq != chainSeq {
				t.Fatalf("signed at %d while the account is at %d", seq, chainSeq)
			}
			signed++
			if cheap[seq] == nil {
				cheap[seq] = raw // withheld
				cheapHash[fmt.Sprintf("%X", sha256.Sum256(raw))] = seq
			} else {
				realFees += fee // relayed and included: the fee is taken
				chainSeq++
			}
			http.Error(w, "broadcast failed", http.StatusBadGateway)
			return
		case strings.HasSuffix(p, "/txs") && r.Method == "GET":
			var n uint64
			q := r.URL.Query().Get("query")
			if _, err := fmt.Sscanf(q[strings.LastIndex(q, "/")+1:], "%d", &n); err != nil || cheap[n] == nil {
				http.NotFound(w, r)
				return
			}
			h := fmt.Sprintf("%X", sha256.Sum256(cheap[n]))
			reply = map[string]any{"total": "1", "tx_responses": []any{map[string]any{"txhash": h, "code": 5, "height": fmt.Sprint(30 + n)}}}
		case strings.Contains(p, "/cosmos/base/tendermint/v1beta1/blocks/"):
			var hgt uint64
			fmt.Sscanf(filepath.Base(p), "%d", &hgt)
			reply = map[string]any{"block": map[string]any{"header": map[string]string{"height": fmt.Sprint(hgt)}, "data": map[string]any{"txs": [][]byte{cheap[hgt-30]}}}}
		case strings.Contains(p, "/cosmos/tx/v1beta1/txs/"):
			h := strings.ToUpper(filepath.Base(p))
			if h == openHash {
				reply = map[string]any{"tx_response": map[string]any{"txhash": h, "code": 0, "height": "20"}}
				break
			}
			if seq, ok := cheapHash[h]; ok && seq < chainSeq {
				signer := map[string]any{"public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": key.PubKey().Bytes()}, "sequence": fmt.Sprint(seq)}
				reply = map[string]any{
					"tx_response": map[string]any{"txhash": h, "code": 5, "height": fmt.Sprint(30 + seq)},
					"tx":          map[string]any{"auth_info": map[string]any{"signer_infos": []any{signer}}},
				}
				break
			}
			http.NotFound(w, r) // lies about the expensive one, true about a withheld cheap one
			return
		default:
			t.Logf("404 %s %s", r.Method, p)
			http.NotFound(w, r)
			return
		}
		jsonOut(w, 200, reply)
	})}
	args := append([]string{"settle"}, c.common()...)
	args = append(args, "--info-url", "http://127.0.0.1/network-info.txt", jid)
	var last bytes.Buffer
	for i := 0; i < 8; i++ {
		last.Reset()
		e := &env{configDir: c.configDir, stdin: strings.NewReader(""), stdout: io.Discard, stderr: &last, now: time.Now, httpClient: hc}
		run(args, e)
		t.Logf("run %d: signed %d, real fees %d, chain seq %d: %s", i+1, signed, realFees, chainSeq, strings.TrimSpace(last.String()))
	}
	if realFees == 0 {
		t.Fatal("the fixture did not relay a settlement")
	}
	if total := escrow + openFee + realFees; total > maxUdndr {
		t.Fatalf("the chain took %d udndr for this job (escrow %d + opening %d + settlement fees %d), above max_udndr=%d", total, escrow, openFee, realFees, maxUdndr)
	}
}

func writeBudgetJournal(t *testing.T, home, jid, addr string, escrow, maxUdndr, openFee uint64) string {
	t.Helper()
	openHash := strings.Repeat("A", 64)
	history := []string{
		fmt.Sprintf("opening escrow_udndr=%d model=text chain=dendra-local max_udndr=%d client=%s", escrow, maxUdndr, addr),
		fmt.Sprintf("open-signed tx=%s seq=0 fee_udndr=%d limit=500", openHash, openFee),
		"opened fee_udndr=1000",
		"verified miner1",
	}
	log := ""
	for _, line := range history {
		log += "2026-01-01T00:00:00Z " + jid + " " + line + "\n"
	}
	if err := os.WriteFile(filepath.Join(home, "journal.log"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}

	return openHash
}

func broadcastTerms(t *testing.T, r *http.Request) ([]byte, uint64, uint64) {
	t.Helper()
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(body["tx_bytes"])
	if err != nil {
		t.Fatal(err)
	}
	var tx txtypes.TxRaw
	var auth txtypes.AuthInfo
	if proto.Unmarshal(raw, &tx) != nil || proto.Unmarshal(tx.AuthInfoBytes, &auth) != nil {
		t.Fatal("undecodable transaction")
	}
	seq := auth.SignerInfos[0].Sequence
	fee := auth.Fee.Amount.AmountOf("udndr").Uint64()

	return raw, seq, fee
}
