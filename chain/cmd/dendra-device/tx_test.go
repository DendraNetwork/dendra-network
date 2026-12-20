package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
)

func TestGasPriceGrammar(t *testing.T) {
	good := map[string]string{"0.0025udndr": "0.0025udndr", "1udndr": "1udndr"}
	for in, want := range good {
		if got, err := validGasPrice("dendra", in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"0.0025", "udndr", "0.0025uatom", "-1udndr", "1.0000000000000000001udndr", "0udndr", "0.000udndr", " 1udndr"} {
		if _, err := validGasPrice("dendra", bad); err == nil {
			t.Errorf("%q was accepted outside the testnet", bad)
		}
	}
	if _, err := validGasPrice("dendra", ""); err == nil {
		t.Error("no price was accepted outside the testnet")
	}
	// On the testnet, and only there, none or zero is a price of zero.
	for _, in := range []string{"", "0udndr"} {
		if got, err := validGasPrice(testnetChainID, in); err != nil || got != "" {
			t.Errorf("testnet %q: %q %v", in, got, err)
		}
	}
}

func TestGasFeeRoundsUp(t *testing.T) {
	cases := []struct {
		gas   uint64
		price string
		want  uint64
	}{{100_000, "0.0025udndr", 250}, {1, "0.0025udndr", 1}, {401, "0.0025udndr", 2}, {7, "2udndr", 14}, {5, "", 0}}
	for _, c := range cases {
		if got, err := gasFee(c.gas, c.price); err != nil || got != c.want {
			t.Errorf("gasFee(%d, %q) = %d, %v, want %d", c.gas, c.price, got, err, c.want)
		}
	}
}

func TestWidenGas(t *testing.T) {
	if g, err := widenGas(100_000); err != nil || g != 160_000 {
		t.Fatalf("widen 100000 = %d, %v", g, err)
	}
	for _, bad := range []uint64{0, maxGas, 1 << 40} {
		if _, err := widenGas(bad); err == nil {
			t.Errorf("a simulated gas of %d was accepted", bad)
		}
	}
}

// The transaction the node verifies is the one the device signed, for one chain id, one account
// number and one sequence: any of the three different and the signature does not verify. This is
// the guard against signing for the wrong chain, which a sabotage of the chain id breaks.
func TestTransactionSignatureBindsChainAccountAndSequence(t *testing.T) {
	key, _ := keyFromPhrase(pinned12)
	pub := key.PubKey().(*secp256k1.PubKey)
	addr, _ := addressOf(key)
	acct := account{Number: 7, Sequence: 3}
	raw, err := buildTx([]sdk.Msg{openJobMsg(addr, "jobx1", 1000, "m1")}, 160_000, sdk.NewCoins(sdk.NewInt64Coin(denom, 400)), pub, key, "dendra-one", acct, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := decodeTx(raw)
	if err != nil {
		t.Fatal(err)
	}
	sigs, _ := tx.(authsigning.SigVerifiableTx).GetSignaturesV2()
	sig := sigs[0].Data.(*signingtypes.SingleSignatureData).Signature
	cfg, _ := txConfig()
	verifies := func(chain string, a account) bool {
		data := authsigning.SignerData{Address: addr, ChainID: chain, AccountNumber: a.Number, Sequence: a.Sequence, PubKey: pub}
		bz, err := authsigning.GetSignBytesAdapter(context.Background(), cfg.SignModeHandler(), signingtypes.SignMode_SIGN_MODE_DIRECT, data, tx)
		return err == nil && pub.VerifySignature(bz, sig)
	}
	if !verifies("dendra-one", acct) {
		t.Fatal("the signature does not verify for the chain, account and sequence it was made for")
	}
	for name, ok := range map[string]bool{
		"another chain":   verifies("dendra-two", acct),
		"another account": verifies("dendra-one", account{8, 3}),
	} {
		if ok {
			t.Errorf("the signature verifies for %s", name)
		}
	}
	// In SIGN_MODE_DIRECT the sequence is inside the signed bytes (the transaction's auth info), not in
	// the signer data: the transaction must carry the sequence it was built for.
	if sigs[0].Sequence != acct.Sequence {
		t.Fatalf("the transaction carries sequence %d, want %d", sigs[0].Sequence, acct.Sequence)
	}
	other, err := buildTx([]sdk.Msg{openJobMsg(addr, "jobx1", 1000, "m1")}, 160_000, sdk.NewCoins(sdk.NewInt64Coin(denom, 400)), pub, key, "dendra-one", account{7, 4}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if otx, _ := decodeTx(other); func() bool {
		os, _ := otx.(authsigning.SigVerifiableTx).GetSignaturesV2()
		return bytes.Equal(os[0].Data.(*signingtypes.SingleSignatureData).Signature, sig)
	}() {
		t.Fatal("two sequences gave the same signature")
	}
	// Unsigned (a simulation) carries the signer slot and no signature.
	sim, err := buildTx([]sdk.Msg{openJobMsg(addr, "jobx1", 1000, "m1")}, maxGas, nil, pub, nil, "dendra-one", acct, 0)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := decodeTx(sim)
	ss, _ := st.(authsigning.SigVerifiableTx).GetSignaturesV2()
	if len(ss) != 1 || len(ss[0].Data.(*signingtypes.SingleSignatureData).Signature) != 0 {
		t.Fatal("a simulation carries a signature")
	}
}
