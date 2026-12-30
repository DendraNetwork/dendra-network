package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

var pendingSequence = regexp.MustCompile(`account sequence mismatch, expected ([0-9]+), got ([0-9]+): incorrect account sequence`)

// A mismatch is a hint, never permission to sign. Check the committed account at
// the quote height and simulate the same message against CheckTx's next number.
// The SDK only honors explicit numbers in offline mode, which cannot simulate.
// With fixed gas it still signs and broadcasts through the configured RPC client.
func (c *chainClient) simulatePending(dry, address, op string, args, flags []string, head, until int64, adjustment, price string) (int64, []string, error) {
	match := pendingSequence.FindAllStringSubmatch(dry, -1)
	if len(match) != 1 || head < 1 {
		return 0, nil, fmt.Errorf("read %d sequence hints at height %d, need one at a positive height; retry after a block", len(match), head)
	}
	next, e1 := strconv.ParseUint(match[0][1], 10, 64)
	prior, e2 := strconv.ParseUint(match[0][2], 10, 64)
	if e1 != nil || e2 != nil || next <= prior || next == math.MaxUint64 || next-prior > workloadbudget.MaxConcurrency {
		return 0, nil, fmt.Errorf("sequence %s after %s must advance by 1 to %d; retry after a block", match[0][1], match[0][2], workloadbudget.MaxConcurrency)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var account struct {
		Info struct {
			Address, Sequence string
			Number            string `json:"account_number"`
		}
	}
	if err := workloadbudget.GetAt(ctx, c.http, c.restBase(), "/cosmos/auth/v1beta1/account_info/"+address, head, &account); err != nil {
		return 0, nil, err
	}
	info := account.Info
	number, err := strconv.ParseUint(info.Number, 10, 64)
	if err != nil || info.Address != address || info.Sequence != strconv.FormatUint(prior, 10) {
		return 0, nil, fmt.Errorf("account %q number %q sequence %q, need %q with a number and sequence %d; refresh the account", info.Address, info.Number, info.Sequence, address, prior)
	}
	msg := map[string]string{"creator": address, "job_id": args[0]}
	switch {
	case op == "open-job" && len(flags) >= 2 && flags[0] == "--model-id":
		msg["@type"], msg["model_id"], msg["fee"] = "/dendra.jobs.v1.MsgOpenJob", flags[1], args[1]
	case op == "settle-semantic" && len(args) == 3:
		msg["@type"], msg["reward"], msg["threshold_bps"] = "/dendra.jobs.v1.MsgSettleSemantic", args[1], args[2]
	default:
		return 0, nil, fmt.Errorf("cannot simulate %q with %d arguments; check the model and transaction fields", op, len(args))
	}
	// Match the CLI dry run's default gas limit and empty secp256k1 signature.
	const gas = 200000
	fee, ok := gasFee(gas, price)
	if !ok {
		return 0, nil, errGasPrice
	}
	draft := map[string]any{
		"body": map[string]any{"messages": []any{msg}, "timeout_height": fmt.Sprint(until)},
		"auth_info": map[string]any{
			"signer_infos": []any{map[string]any{
				"public_key": map[string]string{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": ""},
				"mode_info":  map[string]any{"single": map[string]string{"mode": "SIGN_MODE_UNSPECIFIED"}},
				"sequence":   fmt.Sprint(next),
			}},
			"fee": map[string]any{
				"gas_limit": fmt.Sprint(gas),
				"amount":    []any{map[string]string{"denom": "udndr", "amount": fmt.Sprint(fee)}},
			},
		},
		"signatures": []string{""},
	}
	data, err := json.Marshal(map[string]any{"tx": draft})
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.restBase()+"/cosmos/tx/v1beta1/simulate", bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	var reply struct {
		Code  json.RawMessage
		Error json.RawMessage
		Gas   struct {
			Used json.Number `json:"gas_used"`
		} `json:"gas_info"`
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil || len(raw) >= 1<<20 || res.StatusCode != 200 || json.Unmarshal(raw, &reply) != nil || reply.Code != nil || reply.Error != nil {
		return 0, nil, fmt.Errorf("sequence %d simulation returned HTTP %d, need HTTP 200 with gas usage; retry after a block", next, res.StatusCode)
	}
	used, err := reply.Gas.Used.Int64()
	factor, parseErr := strconv.ParseFloat(adjustment, 64)
	if err != nil || used <= 0 || parseErr != nil || factor < 1 || float64(used)*factor >= math.MaxInt64 {
		return 0, nil, fmt.Errorf("simulation gas %q at %s must fit a positive gas limit; check the node", reply.Gas.Used, adjustment)
	}
	return int64(float64(used) * factor), []string{"--offline", "--account-number", strconv.FormatUint(number, 10), "--sequence", strconv.FormatUint(next, 10)}, nil
}
