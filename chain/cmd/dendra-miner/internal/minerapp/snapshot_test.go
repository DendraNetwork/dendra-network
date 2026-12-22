//go:build linux

package minerapp

import (
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestIncomeQueries(t *testing.T) {
	s := rig(t)
	tip, _ := os.ReadFile(filepath.Join(s.install.root, "tip"))
	const id = "dm1card-b"
	held := jobs.UnbondingEntry{Seq: 7, MinerId: id, Amount: 123456, CompletionTime: 1924992000, Held: true, Recipient: operator}
	var records, balances int
	var read nodeReader = func(path string) map[string]any {
		if path == "/status" {
			return decode(tip)
		}
		if path == "/abci_info" {
			return map[string]any{"response": map[string]any{"last_block_height": "48"}}
		}
		u, _ := url.Parse(path)
		q := u.Query()
		if q.Get("height") != "48" {
			t.Error("unpinned read")
		}
		key, _ := hex.DecodeString(strings.TrimPrefix(q.Get("data"), "0x"))
		var raw []byte
		switch strings.Trim(q.Get("path"), string(rune(34))) {
		case "/dendra.jobs.v1.Query/GetMiner":
			records++
			var req jobs.QueryGetMinerRequest
			if req.Unmarshal(key) != nil || req.MinerId != id {
				t.Error("wrong miner")
			}
			raw, _ = (&jobs.QueryGetMinerResponse{Miner: jobs.Miner{MinerId: id, Creator: owner, Operator: operator, PayoutAddress: payee}}).Marshal()
		case "/dendra.jobs.v1.Query/ListMiner":
			raw, _ = (&jobs.QueryAllMinerResponse{Pagination: &query.PageResponse{}}).Marshal()
		case "/cosmos.bank.v1beta1.Query/Balance":
			balances++
			var req bank.QueryBalanceRequest
			if req.Unmarshal(key) != nil || req.Address != payee || req.Denom != "udndr" {
				t.Error("wrong wallet")
			}
			coin := sdk.NewInt64Coin("udndr", 99)
			raw, _ = (&bank.QueryBalanceResponse{Balance: &coin}).Marshal()
		case "/store/jobs/subspace":
			full, _ := collections.EncodeKeyWithPrefix(jobs.UnbondingHeldKey.Bytes(), heldCodec, collections.Join3(id, int64(1924992000), uint64(7)))
			if string(key) != string(full[:len(full)-16]) {
				t.Error("wrong held prefix")
			}
			pair := protowire.AppendBytes([]byte{10}, full)
			raw = protowire.AppendBytes([]byte{10}, pair)
		case "/store/jobs/key":
			want, _ := collections.EncodeKeyWithPrefix(jobs.UnbondingQueueKey.Bytes(), collections.Uint64Key, uint64(7))
			if string(key) != string(want) {
				t.Error("wrong queue key")
			}
			raw, _ = held.Marshal()
		default:
			t.Error(path)
		}
		return map[string]any{"response": map[string]any{"height": "48", "code": "0", "value": base64.StdEncoding.EncodeToString(raw), "key": base64.StdEncoding.EncodeToString(key)}}
	}
	wallet := walletMark + payee
	got := read.samples([]string{id + ":0", wallet + ":0"}, time.Now().Add(time.Minute))
	if row, ok := got[wallet].(paid); !ok || row != (paid{}) || read.samples([]string{walletMark + ":0"}, time.Now()) != nil {
		t.Error("wallet request", got)
	}
	row := got[id].(paid)
	if row.Balance != "99" || row.Wallet != payee || row.Miners != 0 || row.Ledger != nil || records != 1 || balances != 1 {
		t.Error(got)
	}
	if doc := read.releases(id); doc == nil || doc["amount"] != "123456" || doc["due"] != "1924992000" {
		t.Error(doc)
	}
	held.MinerId = "other"
	if read.releases(id) != nil {
		t.Error("foreign queue entry counted")
	}
}
