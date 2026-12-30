package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signing "github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/protobuf/encoding/protowire"
)

func occupantBytes(t *testing.T, key *secp256k1.PrivKey, addr, tc string) []byte {
	t.Helper()
	chain, acct := "dendra-local", account{Number: 2}
	switch tc {
	case "wrong signed chain":
		chain = "other-chain"
	case "wrong account number":
		acct.Number++
	case "wrong signed sequence":
		acct.Sequence++
	}
	raw, err := buildTx([]sdk.Msg{openJobMsg(addr, "other", 1, "text")}, 100, nil, key.PubKey().(*secp256k1.PubKey), key, chain, acct, 0)
	if err != nil {
		t.Fatal(err)
	}
	switch tc {
	case "malformed transaction":
		return append(raw, 0xff)
	case "forged signature", "wrong sign mode", "extra signer", "extra signature", "missing signature", "malformed signer info",
		"unordered transaction", "malformed body":
	default:
		return raw
	}
	var tx txtypes.TxRaw
	if err := proto.Unmarshal(raw, &tx); err != nil {
		t.Fatal(err)
	}
	switch tc {
	case "forged signature":
		tx.Signatures[0][0] ^= 1
	case "extra signature":
		tx.Signatures = append(tx.Signatures, tx.Signatures[0])
	case "missing signature":
		tx.Signatures = nil
	default:
		var auth txtypes.AuthInfo
		if err := proto.Unmarshal(tx.AuthInfoBytes, &auth); err != nil {
			t.Fatal(err)
		}
		switch tc {
		case "wrong sign mode":
			auth.SignerInfos[0].ModeInfo.GetSingle().Mode = signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON
		case "extra signer":
			auth.SignerInfos = append(auth.SignerInfos, auth.SignerInfos[0])
		case "unordered transaction":
			var body txtypes.TxBody
			if err := proto.Unmarshal(tx.BodyBytes, &body); err != nil {
				t.Fatal(err)
			}
			body.Unordered = true
			tx.BodyBytes, err = proto.Marshal(&body)
			if err != nil {
				t.Fatal(err)
			}
		case "malformed body":
			tx.BodyBytes = append(tx.BodyBytes, 0xff)
		}
		tx.AuthInfoBytes, err = proto.Marshal(&auth)
		if err != nil {
			t.Fatal(err)
		}
		if tc == "malformed signer info" {
			tx.AuthInfoBytes = append(tx.AuthInfoBytes, 0xff)
		}
		signDoc, err := proto.Marshal(&txtypes.SignDoc{BodyBytes: tx.BodyBytes, AuthInfoBytes: tx.AuthInfoBytes, ChainId: chain, AccountNumber: acct.Number})
		if err != nil {
			t.Fatal(err)
		}
		tx.Signatures[0], err = key.Sign(signDoc)
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err = proto.Marshal(&tx)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCloseOpeningBySequence(t *testing.T) {
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	addr := pinned12Addr
	pending, err := buildTx([]sdk.Msg{openJobMsg(addr, "job", 1, "text")}, 100, nil, key.PubKey().(*secp256k1.PubKey), key, "dendra-local", account{Number: 2}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{
		"confirmed", "unreadable job with proof", "unreadable job without proof", "same hash", "same hash with job", "same hash failed in block",
		"same hash with unreadable job", "wrong signer", "wrong sequence", "missing signer sequence",
		"index failed", "receipt failed", "missing code", "absent receipt", "no block", "ambiguous", "missing total", "malformed journal sequence",
		"wrong chain", "other chain took sequence", "legacy journal", "torn opening", "account behind",
		"forged receipt", "forged signature", "hash mismatch", "wrong signed sequence", "wrong account number", "wrong signed chain",
		"wrong sign mode", "extra signer", "extra signature", "missing signature", "aliased opening", "unreadable block", "wrong block height", "failed in block",
		"malformed transaction", "malformed signer info", "unordered transaction", "malformed body",
	} {
		t.Run(tc, func(t *testing.T) {
			raw := occupantBytes(t, key, addr, tc)
			ownOpening := strings.HasPrefix(tc, "same hash")
			if ownOpening || tc == "aliased opening" {
				raw = bytes.Clone(pending)
			}
			if tc == "aliased opening" {
				var tx txtypes.TxRaw
				if err := proto.Unmarshal(pending, &tx); err != nil {
					t.Fatal(err)
				}
				raw = protowire.AppendBytes(protowire.AppendTag(raw, 1, protowire.BytesType), tx.BodyBytes)
			}
			target, other := fmt.Sprintf("%X", sha256.Sum256(pending)), fmt.Sprintf("%X", sha256.Sum256(raw))
			if tc == "hash mismatch" || tc == "forged receipt" {
				other = strings.Repeat("B", 64)
			}
			if ownOpening {
				target = strings.ToLower(other)
			}

			j := sequenceJournal(t, tc, target, other)
			hc := sequenceProofClient(t, tc, other, key, pending, raw)
			d := device{net: &network{ChainID: "dendra-local"}, key: key, addr: addr, journal: j, node: &node{"http://127.0.0.1", hc}}
			pin, err := d.resolveEarlier(t.Context())
			log, rerr := os.ReadFile(j.path)
			if rerr != nil {
				t.Fatal(rerr)
			}
			closed := strings.Contains(string(log), " open-abandoned ")
			if tc == "confirmed" || tc == "legacy journal" || tc == "unreadable job with proof" || tc == "failed in block" {
				if err != nil || pin != nil || !closed || !strings.Contains(string(log), other) {
					t.Fatalf("unresolved: %v", err)
				}
			} else if tc == "same hash with job" || tc == "same hash failed in block" {
				wantStep := " opened "
				if tc == "same hash failed in block" {
					wantStep = " failed-in-block "
				}
				if err != nil || pin != nil || closed || !strings.Contains(string(log), wantStep) {
					t.Fatalf("the pending opening was not resolved as %s: %v\n%s", wantStep, err, log)
				}
			} else if closed || (err == nil && (pin == nil || tc == "unreadable job without proof")) {
				t.Fatalf("unproven closure: %s", log)
			}
			var wantError string
			switch tc {
			case "same hash":
				wantError = "the indexed opening succeeded but its job is not readable"
			case "same hash with unreadable job":
				wantError = "500"
			case "hash mismatch":
				wantError = "no transaction matching the hash"
			case "forged signature":
				wantError = "signature is invalid for this account"
			case "unreadable block":
				wantError = "500"
			case "malformed transaction":
				wantError = "transaction bytes could not be decoded"
			case "malformed signer info":
				wantError = "signer info could not be decoded"
			case "unordered transaction":
				wantError = "an unordered transaction does not use an account sequence"
			case "malformed body":
				wantError = "transaction body could not be decoded"
			}
			if wantError != "" && (err == nil || !strings.Contains(err.Error(), wantError)) {
				t.Fatalf("expected %q, got %v", wantError, err)
			}
		})
	}
}

func sequenceJournal(t *testing.T, tc, target, other string) *journal {
	t.Helper()
	j := &journal{filepath.Join(t.TempDir(), "journal.log"), time.Now}
	chain := "dendra-local"
	if tc == "wrong chain" {
		chain = "other-chain"
	}
	if tc != "legacy journal" {
		if err := j.note("job", "opening", "escrow_udndr=1 model= chain="+chain+" max_udndr=100"); err != nil {
			t.Fatal(err)
		}
	}
	seq := "0"
	if tc == "malformed journal sequence" {
		seq = "?"
	}
	if err := j.note("job", "open-signed", "tx="+target+" seq="+seq+" fee_udndr=1"); err != nil {
		t.Fatal(err)
	}
	if tc == "other chain took sequence" || tc == "legacy journal" {
		otherChain := "dendra-foreign"
		if tc == "legacy journal" {
			otherChain = "dendra-local"
		}
		for _, entry := range [][2]string{{"opening", "escrow_udndr=1 model= chain=" + otherChain + " max_udndr=100"}, {"open-signed", "seq=0 tx=" + other + " fee_udndr=1"}, {"opened", "fee_udndr=1"}} {
			if err := j.note("foreign", entry[0], entry[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if tc == "torn opening" {
		b, err := os.ReadFile(j.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(j.path, b[:len(b)-1], 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return j
}

func sequenceProofClient(t *testing.T, tc, h string, key *secp256k1.PrivKey, pending, raw []byte) *http.Client {
	t.Helper()
	addr := pinned12Addr
	searched := false
	return &http.Client{Transport: memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		var doc any
		switch p := r.URL.Path; {
		case strings.Contains(p, "/job/") && searched && tc == "same hash with job":
			doc = map[string]any{"job": map[string]any{"job_id": "job", "client": addr, "fee": 1}}
		case strings.Contains(p, "/job/") && searched && tc == "same hash with unreadable job":
			http.Error(w, "unreadable", 500)
			return
		case strings.Contains(p, "/job/") && strings.HasPrefix(tc, "unreadable job"):
			http.Error(w, "unreadable", 500)
			return
		case strings.HasSuffix(p, "/node_info"):
			doc = map[string]any{"default_node_info": map[string]string{"network": "dendra-local"}}
		case strings.Contains(p, "/account_info/"):
			s := 2
			if tc == "account behind" || tc == "unreadable job without proof" {
				s = 0
			}
			doc = map[string]any{"info": map[string]any{"address": addr, "account_number": "2", "sequence": s}}
		case strings.HasSuffix(p, "/txs"):
			searched = true
			if r.URL.Query().Get("query") != fmt.Sprintf("tx.acc_seq='%s/0'", addr) {
				t.Error("wrong sequence query")
			}
			row := map[string]any{"height": "30", "txhash": h, "code": 0}
			if tc == "index failed" || tc == "failed in block" || tc == "same hash failed in block" || tc == "same hash with unreadable job" {
				row["code"] = 5
			}
			index := map[string]any{"total": "1", "tx_responses": []any{row}}
			if tc == "ambiguous" {
				index["total"] = "2"
			}
			if tc == "missing total" {
				delete(index, "total")
			}
			doc = index
		case searched && strings.HasSuffix(p, "/"+h) && tc != "absent receipt" && tc != "other chain took sequence":
			receipt := map[string]any{"height": "30", "txhash": h, "code": 0}
			if tc == "receipt failed" || tc == "failed in block" || tc == "same hash failed in block" || tc == "same hash with unreadable job" {
				receipt["code"] = 5
			}
			if tc == "missing code" {
				delete(receipt, "code")
			}
			if tc == "no block" {
				receipt["height"] = "0"
			}
			pk := base64.StdEncoding.EncodeToString(key.PubKey().Bytes())
			if tc == "wrong signer" {
				pk = ""
			}
			signer := map[string]any{"public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": pk}, "sequence": "0"}
			if tc == "wrong sequence" {
				signer["sequence"] = "7"
			}
			if tc == "missing signer sequence" {
				delete(signer, "sequence")
			}
			doc = map[string]any{"tx_response": receipt, "tx": map[string]any{"auth_info": map[string]any{"signer_infos": []any{signer}}}}
		case p == "/cosmos/base/tendermint/v1beta1/blocks/30":
			if tc == "unreadable block" {
				http.Error(w, "unreadable", 500)
				return
			}
			height := "30"
			if tc == "wrong block height" {
				height = "31"
			}
			var txs [][]byte
			if tc != "forged receipt" {
				txs = [][]byte{pending, raw}
			}
			doc = map[string]any{"block": map[string]any{"header": map[string]string{"height": height}, "data": map[string]any{"txs": txs}}}
		default:
			http.NotFound(w, r)
			return
		}
		jsonOut(w, 200, doc)
	})}
}
