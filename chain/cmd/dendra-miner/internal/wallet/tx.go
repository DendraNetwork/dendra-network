package wallet

import (
	"context"
	"errors"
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

// The transactions the wallet signs in memory: the owner's create-miner or update-miner that the daemon prepared, and
// the transfer that opens the account of this machine's key. They are read and written in the JSON of `dendrad tx
// --generate-only`, so that `dendrad tx simulate` and `dendrad tx broadcast` take them as they take the owner mode's
// offline transactions; only the signature is made here, in SIGN_MODE_DIRECT, the bytes the ante handler checks
// (x/auth/ante/sigverify.go) against the account number, the sequence and the chain id.

var (
	txOnce sync.Once
	txConf client.TxConfig
	txErr  error
)

// TxConfig is the encoding of those transactions: the chain's two message modules and the standard types.
func TxConfig() (client.TxConfig, error) {
	txOnce.Do(func() {
		reg, err := codectypes.NewInterfaceRegistryWithOptions(codectypes.InterfaceRegistryOptions{
			ProtoFiles: proto.HybridResolver,
			SigningOptions: signing.Options{
				AddressCodec:          addresscodec.NewBech32Codec(Prefix),
				ValidatorAddressCodec: addresscodec.NewBech32Codec(Prefix + "valoper"),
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

// Messages are the messages of an unsigned transaction in that JSON.
func Messages(unsigned []byte) ([]sdk.Msg, error) {
	cfg, err := TxConfig()
	if err != nil {
		return nil, err
	}
	tx, err := cfg.TxJSONDecoder()(unsigned)
	if err != nil {
		return nil, errors.New("not the JSON of a transaction this kit reads")
	}
	return tx.GetMsgs(), nil
}

// build is the transaction of msgs at gas and fee, unsigned.
func build(msgs []sdk.Msg, gas uint64, fee sdk.Coins) (client.TxBuilder, client.TxConfig, error) {
	cfg, err := TxConfig()
	if err != nil {
		return nil, nil, err
	}
	b := cfg.NewTxBuilder()
	if err := b.SetMsgs(msgs...); err != nil {
		return nil, nil, errors.New("the messages could not be put in a transaction")
	}
	b.SetGasLimit(gas)
	b.SetFeeAmount(fee)
	return b, cfg, nil
}

// Unsigned is the JSON of the transaction of msgs at gas and fee, with no signature: what `dendrad tx simulate` reads.
func Unsigned(msgs []sdk.Msg, gas uint64, fee sdk.Coins) ([]byte, error) {
	b, cfg, err := build(msgs, gas, fee)
	if err != nil {
		return nil, err
	}
	return cfg.TxJSONEncoder()(b.GetTx())
}

// Signed is the JSON of the transaction of msgs signed by key, the one signer, for chainID at the account's number and
// sequence: what `dendrad tx broadcast` reads. The key is not cleared here: the caller clears it (Clear).
func Signed(msgs []sdk.Msg, gas uint64, fee sdk.Coins, key *secp256k1.PrivKey, chainID string, account, sequence uint64) ([]byte, error) {
	if key == nil || len(key.Key) != 32 || chainID == "" {
		return nil, errors.New("nothing to sign with")
	}
	b, cfg, err := build(msgs, gas, fee)
	if err != nil {
		return nil, err
	}
	addr, err := addresscodec.NewBech32Codec(Prefix).BytesToString(key.PubKey().Address())
	if err != nil {
		return nil, errors.New("the signer's address could not be written")
	}
	// The signer's slot first, with no signature, so that the bytes signed carry its key and sequence.
	empty := signingtypes.SignatureV2{PubKey: key.PubKey(), Sequence: sequence,
		Data: &signingtypes.SingleSignatureData{SignMode: signingtypes.SignMode_SIGN_MODE_DIRECT}}
	if err := b.SetSignatures(empty); err != nil {
		return nil, errors.New("the signer could not be named in the transaction")
	}
	data := authsigning.SignerData{Address: addr, ChainID: chainID, AccountNumber: account, Sequence: sequence, PubKey: key.PubKey()}
	sig, err := clienttx.SignWithPrivKey(context.Background(), signingtypes.SignMode_SIGN_MODE_DIRECT, data, b, key, cfg, sequence)
	if err != nil {
		return nil, errors.New("the transaction could not be signed")
	}
	if err := b.SetSignatures(sig); err != nil {
		return nil, errors.New("the signature could not be put in the transaction")
	}
	return cfg.TxJSONEncoder()(b.GetTx())
}
