package app

import (
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/stretchr/testify/require"
)

// The replay comparison must see every field the next headers commit to, and nothing else: a field it
// misses lets a fork through, a field outside consensus would turn a log line into a false divergence.
func TestSanctionResponseDifference(t *testing.T) {
	response := func() *abci.ResponseFinalizeBlock {
		return &abci.ResponseFinalizeBlock{
			AppHash: []byte{1, 2, 3},
			TxResults: []*abci.ExecTxResult{
				{Code: 0, Data: []byte("first"), GasWanted: 20_000_000, GasUsed: 81_000, Log: "ok"},
				{Code: 0, Data: []byte("second"), GasWanted: 20_000_000, GasUsed: 93_000, Log: "ok"},
			},
			ValidatorUpdates:      []abci.ValidatorUpdate{abci.Ed25519ValidatorUpdate(make([]byte, 32), 10)},
			ConsensusParamUpdates: &cmtproto.ConsensusParams{Block: &cmtproto.BlockParams{MaxBytes: 4_000_000, MaxGas: 2_000_000_000}},
		}
	}
	require.Empty(t, sanctionResponseDifference(response(), response()))

	outside := []struct {
		name   string
		mutate func(*abci.ResponseFinalizeBlock)
	}{
		{"log", func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Log = "another log" }},
		{"info", func(r *abci.ResponseFinalizeBlock) { r.TxResults[1].Info = "another info" }},
		{"codespace", func(r *abci.ResponseFinalizeBlock) { r.TxResults[1].Codespace = "jobs" }},
		{"transaction events", func(r *abci.ResponseFinalizeBlock) {
			r.TxResults[0].Events = append(r.TxResults[0].Events, abci.Event{Type: "verdict_sealed"})
		}},
		{"block events", func(r *abci.ResponseFinalizeBlock) {
			r.Events = append(r.Events, abci.Event{Type: "audit_round_opened"})
		}},
	}
	for _, tc := range outside {
		right := response()
		tc.mutate(right)
		require.Empty(t, sanctionResponseDifference(response(), right), "%s is outside consensus", tc.name)
	}

	inside := []struct {
		name   string
		mutate func(*abci.ResponseFinalizeBlock)
		want   string
	}{
		{"app hash", func(r *abci.ResponseFinalizeBlock) { r.AppHash = []byte{1, 2, 4} }, "app hash 010203 / 010204"},
		// The class of app/sanction_replay_test.go's blind spot: same state, another gas sum.
		{"gas used", func(r *abci.ResponseFinalizeBlock) { r.TxResults[1].GasUsed++ },
			"tx 1 code 0 / 0, data 7365636F6E64 / 7365636F6E64, gas_wanted 20000000 / 20000000, gas_used 93000 / 93001"},
		{"gas wanted", func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].GasWanted = 1 }, "tx 0 code 0 / 0, data 6669727374 / 6669727374, gas_wanted 20000000 / 1"},
		{"code", func(r *abci.ResponseFinalizeBlock) { r.TxResults[1].Code = 5 }, "tx 1 code 0 / 5"},
		{"data", func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Data = []byte("other") }, "tx 0 code 0 / 0, data 6669727374 / 6F74686572"},
		{"one result fewer", func(r *abci.ResponseFinalizeBlock) { r.TxResults = r.TxResults[:1] }, "2 / 1 transaction results"},
		{"validator power", func(r *abci.ResponseFinalizeBlock) { r.ValidatorUpdates[0].Power = 11 }, "validator updates"},
		{"validator dropped", func(r *abci.ResponseFinalizeBlock) { r.ValidatorUpdates = nil }, "validator updates"},
		{"consensus parameter", func(r *abci.ResponseFinalizeBlock) { r.ConsensusParamUpdates.Block.MaxGas = 1 }, "consensus parameter updates"},
		{"consensus parameters dropped", func(r *abci.ResponseFinalizeBlock) { r.ConsensusParamUpdates = nil }, "consensus parameter updates"},
	}
	for _, tc := range inside {
		right := response()
		tc.mutate(right)
		got := sanctionResponseDifference(response(), right)
		require.Contains(t, got, tc.want, "%s is committed to by the next header", tc.name)
		require.NotEmpty(t, sanctionResponseDifference(right, response()), "%s, read from the other side", tc.name)
	}
}
