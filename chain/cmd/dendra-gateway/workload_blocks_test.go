package main

import (
	"crypto/sha256"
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

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmt "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	tx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/testutil/mock"
	sims "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	sigtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	auth "github.com/cosmos/cosmos-sdk/x/auth/types"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/app"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	emission "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const (
	blockNetwork = "workload-test"
	blockMiners  = 100
	blockBalance = 1_000_000_000
)

type workloadChain struct {
	a      *app.App
	vals   *cmt.ValidatorSet
	keys   map[string]*secp256k1.PrivKey
	payer  *secp256k1.PrivKey
	start  time.Time
	height int64
	batch  [][]byte
	rows   []workloadbudget.Receipt
	quoted sdk.Msg
}

func blockAddress(k *secp256k1.PrivKey) sdk.AccAddress { return sdk.AccAddress(k.PubKey().Address()) }

func startWorkloadChain(t *testing.T) *workloadChain {
	t.Helper()
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Hour)
	a := app.New(log.NewNopLogger(), dbm.NewMemDB(), true, sims.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(blockNetwork))
	t.Cleanup(func() { a.Close() })
	pk, err := mock.NewPV().GetPubKey()
	require.NoError(t, err)
	vals := cmt.NewValidatorSet([]*cmt.Validator{cmt.NewValidator(pk, 1)})
	var accounts []auth.GenesisAccount
	var balances []bank.Balance
	keys := map[string]*secp256k1.PrivKey{}
	var payer *secp256k1.PrivKey
	for i := 0; i <= blockMiners; i++ {
		k := secp256k1.GenPrivKey()
		addr := blockAddress(k)
		accounts = append(accounts, auth.NewBaseAccount(addr, k.PubKey(), uint64(i), 0))
		coins := sdk.NewCoins(sdk.NewInt64Coin("udndr", blockBalance))
		if i == 0 {
			coins = coins.Add(sdk.NewInt64Coin(sdk.DefaultBondDenom, 100_000_000_000))
		}
		balances = append(balances, bank.Balance{Address: addr.String(), Coins: coins})
		if i == blockMiners {
			payer = k
			break
		}
		id, err := jobs.DeriveMinerID(addr)
		require.NoError(t, err)
		keys[id] = k
	}
	balances = append(balances, bank.Balance{Address: auth.NewModuleAddress("emission").String(), Coins: sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(emission.GenesisReserveU)))})
	gen, err := sims.GenesisStateWithValSet(a.AppCodec(), a.DefaultGenesis(), vals, accounts, balances...)
	require.NoError(t, err)
	raw, err := json.Marshal(gen)
	require.NoError(t, err)
	_, err = a.InitChain(&abci.RequestInitChain{ChainId: blockNetwork, Time: start, InitialHeight: 1, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: raw})
	require.NoError(t, err)
	return &workloadChain{a: a, vals: vals, keys: keys, payer: payer, start: start}
}

func (b *workloadChain) at() time.Time {
	return b.start.Add(time.Duration(b.height) * 5030 * time.Millisecond)
}

func (b *workloadChain) block(t *testing.T) {
	t.Helper()
	b.height++
	res, err := b.a.FinalizeBlock(&abci.RequestFinalizeBlock{Height: b.height, Time: b.at(), Txs: b.batch, NextValidatorsHash: b.vals.Hash(), ProposerAddress: b.vals.Proposer.Address})
	require.NoError(t, err)
	require.Len(t, res.TxResults, len(b.batch))
	for i, r := range res.TxResults {
		require.Zero(t, r.Code, "block %d tx %d: %s", b.height, i, r.Log)
		tr, err := b.a.TxConfig().TxDecoder()(b.batch[i])
		require.NoError(t, err)
		switch tr.GetMsgs()[0].(type) {
		case *jobs.MsgOpenJob, *jobs.MsgSettleSemantic:
			body, err := b.a.TxConfig().TxJSONEncoder()(tr)
			require.NoError(t, err)
			raw, err := json.Marshal(map[string]any{"tx": json.RawMessage(body), "height": b.height, "code": r.Code, "events": r.Events, "timestamp": b.at(), "txhash": fmt.Sprintf("%X", sha256.Sum256(b.batch[i]))})
			require.NoError(t, err)
			var row workloadbudget.Receipt
			require.NoError(t, json.Unmarshal(raw, &row))
			b.rows = append(b.rows, row)
		}
	}
	_, err = b.a.Commit()
	require.NoError(t, err)
	b.batch = nil
}

func (b *workloadChain) committed(k *secp256k1.PrivKey) sdk.AccountI {
	// CheckTx can already hold the next sequence.
	a := b.a
	return a.AuthKeeper.GetAccount(sdk.NewContext(a.CommitMultiStore(), a.NewContext(true).BlockHeader(), false, log.NewNopLogger()), blockAddress(k))
}

func (b *workloadChain) sign(t *testing.T, k *secp256k1.PrivKey, f tx.Factory, msg sdk.Msg) {
	t.Helper()
	builder, err := f.BuildUnsignedTx(msg)
	require.NoError(t, err)
	const direct = sigtypes.SignMode_SIGN_MODE_DIRECT
	sig := sigtypes.SignatureV2{PubKey: k.PubKey(), Sequence: f.Sequence(), Data: &sigtypes.SingleSignatureData{SignMode: direct}}
	require.NoError(t, builder.SetSignatures(sig))
	data := authsigning.SignerData{Address: blockAddress(k).String(), ChainID: blockNetwork, AccountNumber: f.AccountNumber(), Sequence: f.Sequence(), PubKey: k.PubKey()}
	sig, err = tx.SignWithPrivKey(t.Context(), direct, data, builder, k, b.a.TxConfig(), f.Sequence())
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(sig))
	bz, err := b.a.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	check, err := b.a.CheckTx(&abci.RequestCheckTx{Tx: bz})
	require.NoError(t, err)
	require.Zero(t, check.Code, check.Log)
	b.batch = append(b.batch, bz)
}

func (b *workloadChain) factory(k *secp256k1.PrivKey) tx.Factory {
	acc := b.committed(k)
	return tx.Factory{}.WithChainID(blockNetwork).WithTxConfig(b.a.TxConfig()).WithAccountNumber(acc.GetAccountNumber()).WithSequence(acc.GetSequence()).WithGas(8_000_000).WithFees("20000udndr")
}

func (b *workloadChain) balance() int64 {
	return b.a.BankKeeper.GetBalance(b.a.NewContext(true), blockAddress(b.payer), "udndr").Amount.Int64()
}

func (b *workloadChain) serve(t *testing.T, c *chainClient) {
	c.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-cosmos-block-height", fmt.Sprint(b.height))
		switch {
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(w, `{"block":{"header":{"height":"%d","time":%q,"chain_id":%q}}}`, b.height, b.at().Format(time.RFC3339Nano), blockNetwork)
		case strings.Contains(r.URL.Path, "/account_info/"):
			acc := b.committed(b.payer)
			fmt.Fprintf(w, `{"info":{"address":%q,"sequence":"%d","account_number":"%d","pub_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":%q}}}`, c.cfg.paidClient, acc.GetSequence(), acc.GetAccountNumber(), base64.StdEncoding.EncodeToString(b.payer.PubKey().Bytes()))
		case strings.Contains(r.URL.Path, "/balances/"):
			fmt.Fprintf(w, `{"balance":{"denom":"udndr","amount":"%d"}}`, b.balance())
		case strings.HasSuffix(r.URL.Path, "/txs"):
			first, last := historyRange(t, r, c.cfg.paidClient)
			found := []workloadbudget.Receipt{}
			for _, row := range b.rows {
				h, _ := row.Height.Int64()
				if h >= first && h <= last {
					found = append(found, row)
				}
			}
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"total": fmt.Sprint(len(found)), "tx_responses": found}))
		case r.URL.Path == "/cosmos/tx/v1beta1/simulate":
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var req txtypes.SimulateRequest
			require.NoError(t, b.a.AppCodec().UnmarshalJSON(data, &req))
			require.Len(t, req.Tx.Body.Messages, 1)
			require.NoError(t, b.a.InterfaceRegistry().UnpackAny(req.Tx.Body.Messages[0], &b.quoted))
			bz, err := req.Tx.Marshal()
			require.NoError(t, err)
			gas, _, err := b.a.Simulate(bz)
			require.NoError(t, err)
			fmt.Fprintf(w, `{"gas_info":{"gas_used":"%d"}}`, gas.GasUsed)
		default:
			http.NotFound(w, r)
		}
	}))
}

func (b *workloadChain) send(t *testing.T, c *chainClient, meters map[int]*txMeter, i int, opening bool) {
	logPath := os.Getenv("GW_LOG")
	t.Helper()
	id := blockJob(i)
	op, args := "settle-semantic", []string{id, "100", "8000"}
	var msg sdk.Msg = &jobs.MsgSettleSemantic{Creator: c.cfg.paidClient, JobId: id, Reward: 100, ThresholdBps: 8000}
	if opening {
		op, args = "open-job", args[:2]
		msg = &jobs.MsgOpenJob{Creator: c.cfg.paidClient, JobId: id, Fee: 100}
		root := filepath.Join(c.cfg.homeDir, "workload-receipts")
		require.NoError(t, os.MkdirAll(filepath.Join(root, id), 0700))
		lockPrivateBenchJob(t, root, id)
		meters[i] = &txMeter{workloadID: id, openingQuote: func() (int64, error) { return b.height + 2, nil }}
		require.NoError(t, c.reserveWorkload(meters[i], 100))
	} else {
		meters[i].delivery = &privateDelivery{Answer: "42"}
	}
	draft, err := b.factory(b.payer).BuildSimTx(msg)
	require.NoError(t, err)
	gas, _, err := b.a.Simulate(draft)
	t.Setenv("HEAD", fmt.Sprint(b.height))
	if err != nil {
		require.Contains(t, err.Error(), "account sequence mismatch")
		t.Setenv("DRY", err.Error())
		t.Setenv("RESULT", "1")
	} else {
		adjust := 1.10
		if opening {
			adjust = 1.12
		}
		t.Setenv("DRY", fmt.Sprintf("gas estimate: %d", uint64(float64(gas.GasUsed)*adjust)))
		t.Setenv("RESULT", "0")
	}
	_, err = c.txFrom(c.cfg.paidClient, op, args, nil, meters[i])
	require.NoError(t, err)
	line, err := os.ReadFile(logPath)
	require.NoError(t, err)
	cmd := &cobra.Command{}
	flags.AddTxFlagsToCmd(cmd)
	cmd.Flags().String("home", "", "")
	require.NoError(t, cmd.ParseFlags(strings.Fields(string(line))[3:]))
	offline, _ := cmd.Flags().GetBool("offline")
	ctx := client.Context{ChainID: blockNetwork, TxConfig: b.a.TxConfig(), Offline: offline}
	f, err := tx.NewFactoryCLI(ctx, cmd.Flags())
	require.NoError(t, err)
	if offline {
		require.Equal(t, msg, b.quoted, "the gas was priced on another message than the one signed")
	} else {
		f = f.WithSequence(b.committed(b.payer).GetSequence()).WithAccountNumber(b.committed(b.payer).GetAccountNumber())
	}
	require.Equal(t, b.a.AuthKeeper.GetAccount(b.a.NewContext(true), blockAddress(b.payer)).GetSequence(), f.Sequence())
	require.Equal(t, uint64(meters[i].debitUntil), f.TimeoutHeight())
	b.sign(t, b.payer, f, msg)
}
func blockJob(i int) string { return fmt.Sprintf("w%032x", i) }

// The application runs in memory. The command stub passes the application's dry run
// back to the gateway and records the flags for the SDK signer below.
func TestWorkloadBlocksAtFiveSeconds(t *testing.T) {
	const count = 144
	b := startWorkloadChain(t)
	b.block(t)
	for id, k := range b.keys {
		addr := blockAddress(k).String()
		b.sign(t, k, b.factory(k), &jobs.MsgCreateMiner{Creator: addr, Operator: addr, MinerId: id, Stake: 1_000_000, EncPubkey: strings.Repeat("ab", 32)})
		if len(b.batch) == 5 {
			b.block(t)
		}
	}
	b.block(t)
	c := privateOpeningCLI(t, "ok")
	c.chainIDv = blockNetwork
	c.cfg.gasReserve = 100_000
	c.cfg.dayBudget, c.cfg.totalBudget = workloadbudget.DailyLimit, workloadbudget.LifetimeLimit
	c.cfg.paidClient = blockAddress(b.payer).String()
	c.stopping = t.Context()
	t.Setenv("DENDRA_WORKLOAD_AUDIT_SOCKET", "")
	logPath := os.Getenv("GW_LOG")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(logPath), "dendrad"), []byte(`#!/bin/sh
if [ "$1" = query ]; then echo '{"height":"'"$HEAD"'"}'; exit 0; fi
case " $* " in *" --dry-run "*) echo "$DRY" >&2; exit "$RESULT";; esac
echo "$*" > "$GW_LOG"
echo '{"txhash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","code":0}'
`), 0700))
	b.serve(t, c)
	meters := map[int]*txMeter{}
	run := func(offset, count int, pause bool) {
		for i := 0; i < count+3; i++ {
			if i < count {
				b.send(t, c, meters, offset+i, true)
			}
			if i >= 3 {
				b.send(t, c, meters, offset+i-3, false)
			}
			if i >= 2 && i < count+2 {
				id := blockJob(offset + i - 2)
				draw, err := keeper.NewQueryServerImpl(b.a.JobsKeeper).AssignedCommittee(b.a.NewContext(true), &jobs.QueryAssignedCommitteeRequest{JobId: id})
				require.NoError(t, err)
				require.NotEmpty(t, draw.Members)
				k := b.keys[draw.Members[0]]
				b.sign(t, k, b.factory(k), &jobs.MsgCreateCommit{Creator: blockAddress(k).String(), JobId: id + "__" + draw.Members[0], ResultCommit: strings.Repeat("a", 64), AnswerHash: strings.Repeat("b", 64)})
			}
			before := len(b.rows)
			stopped := b.at()
			if pause && i == 3 {
				// Both signatures are in CheckTx. The height stays fixed for ten minutes.
				b.start = b.start.Add(10 * time.Minute)
			}
			b.block(t)
			if pause && i == 3 {
				require.GreaterOrEqual(t, b.at().Sub(stopped), 10*time.Minute)
			}
			if i >= 3 && i < count {
				require.Equal(t, 2, len(b.rows)-before)
			}
			h, err := c.budgetSnapshot(c.cfg.paidClient, "")
			require.NoError(t, err)
			require.Equal(t, int64(blockBalance)-b.balance(), h.Total)
			require.Equal(t, h.Total, h.Today)
		}
	}
	first := b.height
	run(0, count, false)
	require.Len(t, b.rows, 2*count)
	require.GreaterOrEqual(t, float64(count)*86400/(float64(b.height-first)*5.03), float64(blockMiners*168))
	t.Logf("%d consecutive pairs, %d jobs, %d udndr debited", count-3, count, blockBalance-b.balance())
	// Keep the halt outside the rate measurement.
	run(count, 4, true)
	require.Len(t, b.rows, 2*(count+4))
}
