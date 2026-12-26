package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsign "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// walletVectors is wallet/tests/signing-vectors.json: what the wallet page signs, and the bytes of it.
type walletVectors struct {
	ChainID   string `json:"chain_id"`
	Signer    string `json:"signer"`
	PublicKey string `json:"public_key"`
	Vectors   []struct {
		Name   string   `json:"name"`
		Kind   string   `json:"kind"`
		To     string   `json:"to"`
		Amount string   `json:"amount"`
		Owner  string   `json:"owner"`
		Types  []string `json:"types"`
		End    string   `json:"end"`
		Grants []struct {
			Grantee string `json:"grantee"`
			Type    string `json:"type"`
		} `json:"grants"`
		Memo          string   `json:"memo"`
		AccountNumber string   `json:"account_number"`
		Sequence      string   `json:"sequence"`
		Fee           string   `json:"fee"`
		Gas           string   `json:"gas"`
		Messages      []string `json:"messages"`
		Body          string   `json:"body"`
		AuthDirect    string   `json:"auth_direct"`
		AuthAmino     string   `json:"auth_amino"`
		SignDirect    string   `json:"sign_direct"`
		SignAmino     string   `json:"sign_amino"`
	} `json:"vectors"`
}

// TestWalletBytes holds the vectors of the wallet page to the chain's own encoding: the messages, the two halves of the
// transaction, and what is signed, directly and in amino JSON. wallet/tests/wallet.test.mjs holds the page to the same
// file. This test never writes it: a file that one side writes proves nothing about that side.
func TestWalletBytes(t *testing.T) {
	folder := filepath.Join("..", "..", "wallet")
	if _, err := os.Stat(folder); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not in this tree: there is no wallet page to compare with", folder)
	}
	raw, err := os.ReadFile(filepath.Join(folder, "tests", "signing-vectors.json"))
	require.NoError(t, err)
	var file walletVectors
	require.NoError(t, json.Unmarshal(raw, &file))

	key, err := hex.DecodeString(file.PublicKey)
	require.NoError(t, err)
	pub := &secp256k1.PubKey{Key: key}
	signer := sdk.AccAddress(pub.Address())
	require.Equal(t, file.Signer, signer.String())
	own, err := jobstypes.DeriveMinerID(signer)
	require.NoError(t, err)
	config := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}).TxConfig()
	number := func(text string) uint64 {
		n, err := strconv.ParseUint(text, 10, 64)
		require.NoError(t, err)
		return n
	}

	seen, ownMiner := map[string]int{}, 0
	for _, v := range file.Vectors {
		seen[v.Kind]++
		if v.To == own {
			ownMiner++
		}
		account := func(text string) sdk.AccAddress {
			address, err := sdk.AccAddressFromBech32(text)
			require.NoError(t, err, v.Name)
			return address
		}
		var msgs []sdk.Msg
		switch v.Kind {
		case "send":
			msgs = append(msgs, banktypes.NewMsgSend(signer, account(v.To), sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(number(v.Amount))))))
		case "add":
			msgs = append(msgs, &jobstypes.MsgAddStake{Creator: file.Signer, MinerId: v.To, Amount: number(v.Amount)})
		case "withdraw":
			msgs = append(msgs, &jobstypes.MsgUnbondStake{Creator: file.Signer, MinerId: v.To, Amount: number(v.Amount)})
		case "grant":
			end := time.Unix(int64(number(v.End)), 0).UTC()
			for _, name := range v.Types {
				msg, err := authz.NewMsgGrant(signer, account(v.To), authz.NewGenericAuthorization(name), &end)
				require.NoError(t, err, v.Name)
				msgs = append(msgs, msg)
			}
		case "revoke":
			for _, g := range v.Grants {
				msg := authz.NewMsgRevoke(signer, account(g.Grantee), g.Type)
				msgs = append(msgs, &msg)
			}
		case "addFor", "withdrawFor":
			var inner sdk.Msg = &jobstypes.MsgAddStake{Creator: v.Owner, MinerId: v.To, Amount: number(v.Amount)}
			if v.Kind == "withdrawFor" {
				inner = &jobstypes.MsgUnbondStake{Creator: v.Owner, MinerId: v.To, Amount: number(v.Amount)}
			}
			msg := authz.NewMsgExec(signer, []sdk.Msg{inner})
			msgs = append(msgs, &msg)
		default:
			t.Fatalf("%s: unknown kind %q", v.Name, v.Kind)
		}
		for _, mode := range []struct {
			name       string
			mode       signing.SignMode
			auth, sign string
		}{
			{"direct", signing.SignMode_SIGN_MODE_DIRECT, v.AuthDirect, v.SignDirect},
			{"amino", signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON, v.AuthAmino, hex.EncodeToString([]byte(v.SignAmino))},
		} {
			name := v.Name + ", " + mode.name
			tx := config.NewTxBuilder()
			require.NoError(t, tx.SetMsgs(msgs...), name)
			tx.SetMemo(v.Memo)
			tx.SetGasLimit(number(v.Gas))
			tx.SetFeeAmount(sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(number(v.Fee)))))
			require.NoError(t, tx.SetSignatures(signing.SignatureV2{PubKey: pub, Sequence: number(v.Sequence),
				Data: &signing.SingleSignatureData{SignMode: mode.mode}}), name)
			signed, err := authsign.GetSignBytesAdapter(context.Background(), config.SignModeHandler(), mode.mode,
				authsign.SignerData{Address: file.Signer, ChainID: file.ChainID, AccountNumber: number(v.AccountNumber),
					Sequence: number(v.Sequence), PubKey: pub}, tx.GetTx())
			require.NoError(t, err, name)
			require.Equal(t, mode.sign, hex.EncodeToString(signed), "%s: signed bytes, here %s", name, signed)

			encoded, err := config.TxEncoder()(tx.GetTx())
			require.NoError(t, err, name)
			var halves txtypes.TxRaw
			require.NoError(t, halves.Unmarshal(encoded), name)
			require.Equal(t, v.Body, hex.EncodeToString(halves.BodyBytes), name)
			require.Equal(t, mode.auth, hex.EncodeToString(halves.AuthInfoBytes), name)
			var body txtypes.TxBody
			require.NoError(t, body.Unmarshal(halves.BodyBytes), name)
			require.Len(t, body.Messages, len(v.Messages), name)
			for i, want := range v.Messages {
				require.Equal(t, want, hex.EncodeToString(body.Messages[i].Value), "%s, message %d", name, i)
			}
		}
	}
	require.Positive(t, seen["send"])
	require.GreaterOrEqual(t, seen["add"], 5)
	require.GreaterOrEqual(t, seen["withdraw"], 4)
	require.GreaterOrEqual(t, seen["grant"], 3)
	require.GreaterOrEqual(t, seen["revoke"], 2)
	require.Positive(t, seen["addFor"])
	require.Positive(t, seen["withdrawFor"])
	require.Positive(t, ownMiner, "no vector names the miner of the signer")
}
