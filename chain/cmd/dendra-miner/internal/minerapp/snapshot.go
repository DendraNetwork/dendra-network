//go:build linux

package minerapp

import (
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// The active node can be on the container network. Keep all RPC reads
// inside the verified miner and pin the queries to a checked mainnet tip.
type nodeReader func(path string) map[string]any

func nodeFor(status []byte, wait time.Duration) (nodeReader, string) {
	d := decode(status)
	node := endpoint(value(d, "blocks", "identity", "active_node"))
	id := word(value(d, "blocks", "identity", "id"))
	return func(path string) map[string]any {
		if node == "" || id == "" || value(d, "schema") != "1" {
			return nil
		}
		base := strings.Replace(node, "tcp://", "http://", 1)
		raw, code, err := wire.NetworkJSON("GET", strings.TrimRight(base, "/")+path, nil, nil, wait, 8<<20)
		if err != nil || code != 200 {
			return nil
		}
		result, _ := decode(raw)["result"].(map[string]any)
		return result
	}, id
}

func (read nodeReader) query(height, path string, key []byte) []byte {
	q := url.Values{"path": {strconv.Quote(path)}, "height": {height}, "data": {"0x" + hex.EncodeToString(key)}}
	r, _ := read("/abci_query?" + q.Encode())["response"].(map[string]any)
	if value(r, "height") != height || value(r, "code") != "0" {
		return nil
	}
	if strings.HasPrefix(path, "/store/") && value(r, "key") != base64.StdEncoding.EncodeToString(key) {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(value(r, "value"))
	if err != nil || len(raw) == 0 {
		return nil
	}
	return raw
}

func (read nodeReader) miner(h, id string) *jobs.Miner {
	key, err := (&jobs.QueryGetMinerRequest{MinerId: id}).Marshal()
	var rec jobs.QueryGetMinerResponse
	if err != nil || rec.Unmarshal(read.query(h, "/dendra.jobs.v1.Query/GetMiner", key)) != nil {
		return nil
	}
	m := &rec.Miner
	if m.MinerId != id || account(m.Creator) == "" || account(m.Operator) == "" {
		return nil
	}
	return m
}

// MonitorStake adds current stake to the existing status response.
func MonitorStake(doc map[string]any, status []byte, role string) {
	// A node that hangs must not hide the status the miner wrote.
	read, id := nodeFor(status, time.Second)
	tip := read("/status")
	h, at := chainTip(tip)
	if h == "" {
		return
	}
	doc["tip"] = tip
	if m := read.miner(h, id); m != nil {
		doc["miner"] = m
	}
	r := map[string]jobs.StakeRole{"miner": jobs.StakeRole_STAKE_ROLE_MINER, "judge": jobs.StakeRole_STAKE_ROLE_JUDGE, "both": jobs.StakeRole_STAKE_ROLE_BOTH}[role]
	if r == 0 {
		return
	}
	key, err := (&jobs.QueryRequiredStakeRequest{Role: r, AtTime: at.Unix()}).Marshal()
	var req jobs.QueryRequiredStakeResponse
	if err == nil && req.Unmarshal(read.query(h, "/dendra.jobs.v1.Query/RequiredStake", key)) == nil && req.AtTime == at.Unix() {
		doc["required"] = req
	}
}

// SampleIncome uses one node for the installed identities and their wallets.
// Each argument is a name, then a colon and the last block already counted
// for it. sampleBudget leaves time for the reading in progress when it ends:
// the app waits for the answer during sampleLimit.
func SampleIncome(status []byte, args []string) map[string]any {
	until := time.Now().Add(sampleBudget)
	read, _ := nodeFor(status, 3*time.Second)
	return read.samples(args, until)
}

const (
	sampleBudget = 15 * time.Second
	sampleLimit  = 45 * time.Second
	maxSamples   = 128
)

// paid is one answer. Miners is how many registered miners, on any rig, are
// paid to the wallet; it stays zero when the list could not be read.
type paid struct {
	Balance string  `json:"balance,omitempty"`
	Wallet  string  `json:"wallet,omitempty"`
	Miners  int     `json:"miners,omitempty"`
	Ledger  *ledger `json:"ledger,omitempty"`
}

func (read nodeReader) samples(args []string, until time.Time) map[string]any {
	ids := make([]string, len(args))
	from := map[string]int64{}
	for k, arg := range args {
		id, cursor, _ := strings.Cut(arg, ":")
		n, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || n < 0 {
			return nil
		}
		ids[k], from[id] = id, n
	}
	tip := read("/status")
	h, _ := chainTip(tip)
	if h == "" || len(ids) > maxSamples {
		return nil
	}
	result := map[string]any{"tip": tip}
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[string]bool{}
	for _, id := range ids {
		if word(strings.TrimPrefix(id, walletMark)) == "" || seen[id] {
			return nil
		}
		seen[id] = true
	}
	miners := map[string]*jobs.Miner{}
	each := func(do func(id string)) {
		work := make(chan string, len(ids))
		for _, id := range ids {
			work <- id
		}
		close(work)
		for range min(4, len(ids)) {
			wg.Go(func() {
				for id := range work {
					do(id)
				}
			})
		}
		wg.Wait()
	}
	each(func(id string) {
		if strings.HasPrefix(id, walletMark) {
			return
		}
		m := read.miner(h, id)
		mu.Lock()
		miners[id] = m
		mu.Unlock()
	})
	wallets := read.wallets(h)
	each(func(id string) {
		var row paid
		if strings.HasPrefix(id, walletMark) {
			row.Ledger = read.ledger(tip, id, from[id], until)
			mu.Lock()
			result[id] = row
			mu.Unlock()
			return
		}
		m := miners[id]
		if m == nil {
			return
		}
		pay := payout(m)
		row.Wallet, row.Miners = account(pay), wallets[pay]
		if account(pay) != "" {
			key, err := (&bank.QueryBalanceRequest{Address: pay, Denom: "udndr"}).Marshal()
			var b bank.QueryBalanceResponse
			if err == nil && b.Unmarshal(read.query(h, "/cosmos.bank.v1beta1.Query/Balance", key)) == nil && b.Balance != nil && b.Balance.Denom == "udndr" && !b.Balance.Amount.IsNil() && b.Balance.Amount.IsUint64() {
				row.Balance = b.Balance.Amount.String()
			}
		}
		row.Ledger = read.ledger(tip, id, from[id], until)
		mu.Lock()
		result[id] = row
		mu.Unlock()
	})
	return result
}

// wallets counts the registered miners paid to each wallet, on any rig.
func (read nodeReader) wallets(h string) map[string]int {
	key, err := (&jobs.QueryAllMinerRequest{Pagination: &query.PageRequest{Limit: 100000}}).Marshal()
	var all jobs.QueryAllMinerResponse
	if err != nil || all.Unmarshal(read.query(h, "/dendra.jobs.v1.Query/ListMiner", key)) != nil || all.Pagination == nil || len(all.Pagination.NextKey) > 0 {
		return nil
	}
	n := map[string]int{}
	for k := range all.Miner {
		n[payout(&all.Miner[k])]++
	}
	return n
}

func payout(m *jobs.Miner) string {
	if m.PayoutAddress != "" {
		return m.PayoutAddress
	}
	return m.Operator
}
