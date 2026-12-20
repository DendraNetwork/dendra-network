package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"

	"github.com/cosmos/cosmos-sdk/client"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/codec"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/std"
	sdk "github.com/cosmos/cosmos-sdk/types"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/tx/signing"
	"github.com/cosmos/gogoproto/proto"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The transactions the device signs: open-job (the escrow) and settle-semantic. They are built and
// signed in process, in SIGN_MODE_DIRECT, the bytes the chain's ante handler checks against the
// account number, the sequence and the chain id; no other binary is run.

var (
	txOnce sync.Once
	txConf client.TxConfig
	txErr  error
)

func txConfig() (client.TxConfig, error) {
	txOnce.Do(func() {
		reg, err := codectypes.NewInterfaceRegistryWithOptions(codectypes.InterfaceRegistryOptions{
			ProtoFiles: proto.HybridResolver,
			SigningOptions: signing.Options{
				AddressCodec:          addresscodec.NewBech32Codec(addrPrefix),
				ValidatorAddressCodec: addresscodec.NewBech32Codec(addrPrefix + "valoper"),
			},
		})
		if err != nil {
			txErr = errors.New("the transaction encoding could not be built")
			return
		}
		std.RegisterInterfaces(reg)
		banktypes.RegisterInterfaces(reg)
		jobstypes.RegisterInterfaces(reg)
		txConf = authtx.NewTxConfig(codec.NewProtoCodec(reg), []signingtypes.SignMode{signingtypes.SignMode_SIGN_MODE_DIRECT})
	})
	return txConf, txErr
}

// openJobMsg is the escrow of one job: the payer, the id, the fee, the model.
func openJobMsg(creator, jid string, fee uint64, model string) sdk.Msg {
	return &jobstypes.MsgOpenJob{Creator: creator, JobId: jid, Fee: fee, ModelId: model}
}

// settleMsg asks the chain to pay the committee out of the escrow, on its own verdict.
func settleMsg(creator, jid string, reward, thresholdBps uint64) sdk.Msg {
	return &jobstypes.MsgSettleSemantic{Creator: creator, JobId: jid, Reward: reward, ThresholdBps: thresholdBps}
}

// buildTx is the transaction of msgs at gas and fee, with the signer's slot named and, when key
// is given, signed. Without a key the slot has an empty signature: what a simulation reads. A
// timeout height other than zero is part of what is signed: the chain's ante handler refuses the
// transaction in any block above it (x/auth/ante/basic.go::TxTimeoutHeightDecorator, in the chain
// of x/auth/ante/ante.go::NewAnteHandler, which app/ante.go::newAnteHandler builds), so past that
// height it can never be included.
func buildTx(msgs []sdk.Msg, gas uint64, fee sdk.Coins, pub *secp256k1.PubKey, key *secp256k1.PrivKey,
	chainID string, acct account, timeoutHeight uint64) ([]byte, error) {
	cfg, err := txConfig()
	if err != nil {
		return nil, err
	}
	b := cfg.NewTxBuilder()
	if err := b.SetMsgs(msgs...); err != nil {
		return nil, errors.New("the messages could not be put in a transaction")
	}
	b.SetGasLimit(gas)
	b.SetFeeAmount(fee)
	b.SetTimeoutHeight(timeoutHeight)
	empty := signingtypes.SignatureV2{PubKey: pub, Sequence: acct.Sequence,
		Data: &signingtypes.SingleSignatureData{SignMode: signingtypes.SignMode_SIGN_MODE_DIRECT}}
	if err := b.SetSignatures(empty); err != nil {
		return nil, errors.New("the signer could not be named in the transaction")
	}
	if key != nil {
		addr, err := addresscodec.NewBech32Codec(addrPrefix).BytesToString(pub.Address())
		if err != nil {
			return nil, errors.New("the signer's address could not be written")
		}
		data := authsigning.SignerData{Address: addr, ChainID: chainID, AccountNumber: acct.Number, Sequence: acct.Sequence, PubKey: pub}
		sig, err := clienttx.SignWithPrivKey(context.Background(), signingtypes.SignMode_SIGN_MODE_DIRECT, data, b, key, cfg, acct.Sequence)
		if err != nil {
			return nil, errors.New("the transaction could not be signed")
		}
		if err := b.SetSignatures(sig); err != nil {
			return nil, errors.New("the signature could not be put in the transaction")
		}
	}
	return cfg.TxEncoder()(b.GetTx())
}

// The gas price grammar is the one the node and the kit read: a plain decimal above zero, at most
// 18 decimals, then udndr.
var gasPricePattern = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?udndr$`)

const (
	gasMaxDecimals = 18
	// testnetChainID is the one chain whose nodes start at a zero price: an absent or zero price is
	// allowed there and nowhere else.
	testnetChainID = "dendra-testnet"
	// gasAdjustment widens the simulated gas: a transaction that runs out of gas pays its fee for
	// nothing. The gateway applies the same factor (1.6) to its public transactions.
	gasAdjustNum, gasAdjustDen = 8, 5
	// maxGas bounds what one transaction may ask for, whatever a node's simulation claims.
	maxGas = 5_000_000
)

// validGasPrice returns the price to pay at, "" when none is to be sent (the testnet only).
func validGasPrice(chainID, raw string) (string, error) {
	testnet := chainID == testnetChainID
	if raw == "" {
		if testnet {
			return "", nil
		}
		return "", fmt.Errorf("the node states no minimum gas price and chain %q is not the testnet: pass --gas-price", chainID)
	}
	m := gasPricePattern.FindStringSubmatch(raw)
	if m == nil {
		return "", fmt.Errorf("the gas price %q must be a plain decimal followed by udndr", raw)
	}
	if len(m[2]) > gasMaxDecimals {
		return "", fmt.Errorf("the gas price %q has more than %d decimals", raw, gasMaxDecimals)
	}
	if strings.Trim(m[1]+m[2], "0") == "" {
		if testnet {
			return "", nil
		}
		return "", fmt.Errorf("the gas price %q is zero, refused outside the testnet", raw)
	}
	return raw, nil
}

// gasFee is the fee a transaction of this gas pays at this price, rounded up as the SDK rounds it.
func gasFee(gas uint64, price string) (uint64, error) {
	if price == "" {
		return 0, nil
	}
	m := gasPricePattern.FindStringSubmatch(price)
	if m == nil || gas == 0 {
		return 0, errors.New("no fee can be computed")
	}
	p, ok := new(big.Rat).SetString(m[1] + "." + m[2] + "0")
	if !ok {
		return 0, errors.New("the gas price is not a number")
	}
	fee := new(big.Rat).Mul(p, new(big.Rat).SetUint64(gas))
	q, r := new(big.Int).QuoRem(fee.Num(), fee.Denom(), new(big.Int))
	if r.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsUint64() || q.Sign() <= 0 {
		return 0, errors.New("the fee does not fit")
	}
	return q.Uint64(), nil
}

// widenGas applies the adjustment to a simulated gas and refuses what no transaction of this client
// needs: a gas limit above maxGas is never signed, whatever the node's simulation claims.
func widenGas(used uint64) (uint64, error) {
	if used == 0 || used > maxGas { // the second test keeps the product below from overflowing
		return 0, fmt.Errorf("the simulated gas (%d) is outside what a transaction of this client costs", used)
	}
	g := (used*gasAdjustNum + gasAdjustDen - 1) / gasAdjustDen
	if g > maxGas {
		return 0, fmt.Errorf("the simulated gas (%d) widens to %d, above the %d a transaction of this client may ask for", used, g, maxGas)
	}
	return g, nil
}
