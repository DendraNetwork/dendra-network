package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// The host calls this mode without a keyring, database or API credentials.
// fundsDeadline bounds the lifetime funding check; it must stay below the host step that runs it.
const fundsDeadline = 150 * time.Second

// fundingRows is the most incoming transfers the check reads, the oldest first. Anyone can send the signer a
// transfer, so a longer list is read only up to this bound rather than refused: a transfer left unread only lowers
// the spending bound, which asks for more balance, never less. The real fundings come first in height order.
const fundingRows = 1000

func checkFunds(args []string, rest string) error {
	if len(args) != 3 || rest == "" {
		return errors.New("expected a signer, lifetime budget, balance floor and node REST endpoint")
	}
	address := args[0]
	total, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || total < 1 || total > workloadbudget.LifetimeLimit {
		return errors.New("invalid lifetime budget")
	}
	floor, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || floor < workloadbudget.MinimumFloor {
		return errors.New("invalid balance floor")
	}
	ctx, cancel := context.WithTimeout(context.Background(), fundsDeadline)
	defer cancel()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(ctx context.Context, path string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, client, rest, path, height, out)
	}
	f, err := readFunding(ctx, get, address, "dendra")
	if err != nil {
		return fmt.Errorf("cannot verify lifetime workload spending: %w", err)
	}
	fmt.Printf("Block %d: balance %d udndr, indexed incoming transfers %d udndr (%d of %d read), spent at least %d udndr, floor %d udndr, proposed total %d udndr.\n",
		f.head, f.balance, f.received, f.read, f.indexed, f.spent, floor, total)
	if max(int64(0), total-f.spent) > f.balance-floor {
		return errors.New("remaining lifetime allowance exceeds the balance minus the floor")
	}
	return nil
}

// funding bounds the lifetime spending of the workload signer at one block (H73). The signer's whole debit
// history took 29 s to read on 2026-12-09 and more than 150 s on 2026-12-20; its incoming transfers were three
// transactions, read in 0.52 s on 2026-12-20.
//
// The chain debits a client account only in messages that account signs (msg_server_open_job.go::OpenJob takes
// the fee from msg.Creator, msg_server_settle_pay.go::SettlePay requires job.Client == msg.Creator), and credits
// it in transactions or at the end of a block. Both reads are pinned to the same block, so the indexed incoming
// transfers minus the balance equal every debit minus the end-block credits and the credits the index does not
// show. A refund paid inside a transaction (a payout, a dispute) is an indexed incoming transfer and stays in the
// bound, as the running driver also keeps it: the driver subtracts only the end-block refunds of expired jobs
// (budget.go: Spent = total minus the verified refunds), so the bound never exceeds what it counts. A credit the
// index does not show (genesis funds, a governance payment) only lowers the bound: the check then asks for more
// balance, never less.
type funding struct {
	head, received, balance, spent int64
	read, indexed                  int
}

type incoming struct {
	Hash   string `json:"txhash"`
	Height json.Number
	Code   *uint32
	Events []struct {
		Type       string
		Attributes []struct{ Key, Value string }
	}
}

var (
	fundingHash = regexp.MustCompile(`^[A-Fa-f0-9]{64}$`)
	fundingCoin = regexp.MustCompile(`^([0-9]+)([a-zA-Z][a-zA-Z0-9/:._-]{2,127})$`)
)

func readFunding(ctx context.Context, get workloadbudget.ReadJSON, address, network string) (funding, error) {
	var f funding
	var latest struct {
		Block struct {
			Header struct {
				Height  json.Number
				ChainID string `json:"chain_id"`
			}
		}
	}
	if err := get(ctx, "/cosmos/base/tendermint/v1beta1/blocks/latest", 0, &latest); err != nil {
		return f, err
	}
	head, err := latest.Block.Header.Height.Int64()
	if err != nil || head < 1 {
		return f, errors.New("unavailable block height")
	}
	if latest.Block.Header.ChainID != network {
		return f, errors.New("the node serves another network")
	}
	f.head = head
	seen := map[string]bool{}
	announced := -1
	for page := 1; ; page++ {
		query := url.Values{"query": {fmt.Sprintf("coin_received.receiver='%s' AND tx.height <= %d", address, head)},
			"order_by": {"ORDER_BY_ASC"}, "limit": {"100"}, "page": {strconv.Itoa(page)}}
		var data struct {
			Total    *string
			Receipts *[]incoming `json:"tx_responses"`
		}
		if err := get(ctx, "/cosmos/tx/v1beta1/txs?"+query.Encode(), head, &data); err != nil {
			return f, err
		}
		if data.Total == nil || data.Receipts == nil {
			return f, errors.New("incomplete page of incoming transfers")
		}
		total, err := strconv.Atoi(*data.Total)
		if err != nil || total < 0 {
			return f, errors.New("invalid count of incoming transfers")
		}
		if announced >= 0 && total != announced {
			return f, errors.New("the index changed between two pages pinned to one block")
		}
		announced = total
		f.indexed = total
		wanted := min(total, fundingRows)
		rows := *data.Receipts
		if len(rows) != min(100, wanted-len(seen)) {
			return f, errors.New("missing incoming transfers")
		}
		for _, r := range rows {
			hash := strings.ToUpper(r.Hash)
			height, err := r.Height.Int64()
			if !fundingHash.MatchString(hash) || seen[hash] || err != nil || height < 1 || height > head || r.Code == nil {
				return f, errors.New("invalid incoming transfer")
			}
			seen[hash] = true
			if *r.Code != 0 {
				// A failed transaction moved nothing to the signer.
				continue
			}
			n, err := r.credit(address)
			if err != nil {
				return f, err
			}
			if n > math.MaxInt64-f.received {
				return f, errors.New("incoming transfers overflow")
			}
			f.received += n
		}
		if len(seen) == wanted {
			break
		}
	}
	if f.balance, err = workloadbudget.BalanceAt(ctx, get, address, head); err != nil {
		return f, fmt.Errorf("cannot read the workload balance: %w", err)
	}
	f.read = len(seen)
	f.spent = max(0, f.received-f.balance)
	return f, ctx.Err()
}

// credit sums the udndr the transaction's bank events moved to address.
func (r incoming) credit(address string) (int64, error) {
	var total int64
	for _, e := range r.Events {
		if e.Type != "coin_received" {
			continue
		}
		var receiver, amount *string
		for _, a := range e.Attributes {
			switch a.Key {
			case "receiver":
				if receiver != nil {
					return 0, errors.New("duplicate receiver")
				}
				receiver = &a.Value
			case "amount":
				if amount != nil {
					return 0, errors.New("duplicate amount")
				}
				amount = &a.Value
			}
		}
		if receiver == nil || amount == nil {
			return 0, errors.New("bank credit lacks a receiver or an amount")
		}
		if *receiver != address || *amount == "" {
			continue
		}
		for _, coin := range strings.Split(*amount, ",") {
			m := fundingCoin.FindStringSubmatch(coin)
			if m == nil {
				return 0, errors.New("invalid bank credit")
			}
			if m[2] != "udndr" {
				continue
			}
			n, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil || strconv.FormatInt(n, 10) != m[1] || n > math.MaxInt64-total {
				return 0, errors.New("invalid bank credit")
			}
			total += n
		}
	}
	return total, nil
}
