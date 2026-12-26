package app

import (
	"bytes"
	"context"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsign "github.com/cosmos/cosmos-sdk/x/auth/signing"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const (
	// The public test words of BIP-39. They hold nothing, and everybody knows them.
	deviceWords   = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	devicePath    = "44'/118'/0'/0/0"
	deviceAddress = "dendra19rl4cm2hmr8afy4kldpxz3fka4jguq0ax8k3fr"
	deviceChainID = "dendra"
)

// Signatures the device app v2.39.4 gave in the simulator, played by dendra/onchain-staging/dendra_device_simulator.sh.
// They let this test hold the chain to what the device signs, without a simulator.
var deviceRecorded = map[string]string{
	"send":    "7rFv0SRZHtzaq1OwRtsse7CX6+9U9n5tn/Y1kI6o3/xjrDZbvCMnegn+UK43Z9ndccvgNYrlpD5K9RjuFyoUbg==",
	"stake":   "n76gmEwR9DUXAC8mB7ER23Z6zXXYEAwt/N8/QihG9tZQI3GvbwXAahpAiUbmy946pJ4J2PBxoP7xjPeyJpt+yQ==",
	"unstake": "of53PmvEmyfafqsgHJ+P3XHpjIcZMb69inpC8yn6VWoUmlLUKTdir4SWEK7wEARf3bfbPvgtrokzKs4Hwv2y+Q==",
}

// TestDeviceAmino gives CheckTx the transactions a hardware device signs. With DENDRA_DEVICE_URL, the device app signs
// them in the simulator at that address, and the screens go to DENDRA_DEVICE_OUT. Without it, the recorded signatures
// are used.
func TestDeviceAmino(t *testing.T) {
	seed, err := hd.Secp256k1.Derive()(deviceWords, "", "m/"+devicePath)
	require.NoError(t, err)
	pub := (&secp256k1.PrivKey{Key: seed}).PubKey()
	addr := sdk.AccAddress(pub.Address())
	require.Equal(t, deviceAddress, addr.String())

	state, valSet, actors := freeGenesis(t)
	c := startGuardChain(t, New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()},
		baseapp.SetChainID(deviceChainID), baseapp.SetMinGasPrices("0.0025udndr")), deviceChainID, guardStart, state, valSet)
	account := c.app.AuthKeeper.NewAccountWithAddress(c.headCtx(), addr)
	require.NoError(t, account.SetAccountNumber(4242))
	c.app.AuthKeeper.SetAccount(c.headCtx(), account)
	rich, err := sdk.AccAddressFromBech32(actors[0].address)
	require.NoError(t, err)
	require.NoError(t, c.app.BankKeeper.SendCoins(c.headCtx(), rich, addr, sdk.NewCoins(sdk.NewInt64Coin("udndr", 100_000))))

	var dev *device
	if url := os.Getenv("DENDRA_DEVICE_URL"); url != "" {
		dev = &device{t: t, url: url, out: os.Getenv("DENDRA_DEVICE_OUT")}
		key, shown := dev.address(false)
		require.Equal(t, pub.Bytes(), key)
		require.Equal(t, deviceAddress, shown)
		_, shown = dev.address(true)
		require.Equal(t, deviceAddress, shown)
	}

	// A fixed recipient: the other accounts of this chain have new keys at each run, and the signatures are recorded.
	to := sdk.AccAddress(bytes.Repeat([]byte{1}, 20))
	id, err := jobstypes.DeriveMinerID(addr)
	require.NoError(t, err)
	for i, k := range []struct {
		name string
		msg  sdk.Msg
	}{
		{"send", banktypes.NewMsgSend(addr, to, sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(1_234_567))))},
		{"stake", &jobstypes.MsgAddStake{Creator: deviceAddress, MinerId: id, Amount: 50_000_000}},
		{"unstake", &jobstypes.MsgUnbondStake{Creator: deviceAddress, MinerId: id, Amount: 20_000_000}},
	} {
		tx := c.app.TxConfig().NewTxBuilder()
		require.NoError(t, tx.SetMsgs(k.msg))
		tx.SetMemo("bench")
		tx.SetGasLimit(freeGas)
		tx.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("udndr", 500)))
		mode := signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON
		put := func(signature []byte) {
			require.NoError(t, tx.SetSignatures(signing.SignatureV2{PubKey: pub, Sequence: uint64(i),
				Data: &signing.SingleSignatureData{SignMode: mode, Signature: signature}}))
		}
		put(nil)
		doc, err := authsign.GetSignBytesAdapter(context.Background(), c.app.TxConfig().SignModeHandler(), mode,
			authsign.SignerData{Address: deviceAddress, ChainID: deviceChainID, AccountNumber: account.GetAccountNumber(),
				Sequence: uint64(i), PubKey: pub}, tx.GetTx())
		require.NoError(t, err)

		if dev != nil && i == 0 {
			refused, code := dev.sign("refused", doc, false)
			require.Equal(t, uint16(0x6986), code, "a refusal on the device has its own code")
			require.Empty(t, refused)
		}
		signature, err := base64.StdEncoding.DecodeString(deviceRecorded[k.name])
		require.NoError(t, err)
		if dev != nil {
			der, code := dev.sign(k.name, doc, true)
			require.Equal(t, uint16(0x9000), code, k.name)
			signature = rawSignature(t, der)
			t.Logf("%s signature %s", k.name, base64.StdEncoding.EncodeToString(signature))
			t.Logf("%s document %s", k.name, doc)
		}
		require.Len(t, signature, 64, k.name)

		// One changed bit first: the chain must read the signature, not only accept the transaction.
		put(append([]byte{signature[0] ^ 1}, signature[1:]...))
		require.NotZero(t, checkTx(t, c, encode(t, c, tx.GetTx())).Code, k.name)
		put(signature)
		rsp := checkTx(t, c, encode(t, c, tx.GetTx()))
		require.Zero(t, rsp.Code, "%s: %s", k.name, rsp.Log)
	}
}

func encode(t *testing.T, c *guardChain, tx sdk.Tx) []byte {
	t.Helper()
	raw, err := c.app.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return raw
}

// rawSignature turns the device's DER signature into the 64 bytes the chain reads.
func rawSignature(t *testing.T, der []byte) []byte {
	t.Helper()
	var parts struct{ R, S *big.Int }
	rest, err := asn1.Unmarshal(der, &parts)
	require.NoError(t, err)
	require.Empty(t, rest)
	out := make([]byte, 64)
	parts.R.FillBytes(out[:32])
	parts.S.FillBytes(out[32:])
	return out
}

// device speaks to the app through the simulator's HTTP interface.
type device struct {
	t        *testing.T
	url, out string
}

func (d *device) do(method, path string, body any) []byte {
	d.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(d.t, err)
	req, err := http.NewRequest(method, d.url+path, bytes.NewReader(raw))
	require.NoError(d.t, err)
	req.Header.Set("Content-Type", "application/json")
	rsp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	require.NoError(d.t, err)
	defer rsp.Body.Close()
	answer, err := io.ReadAll(rsp.Body)
	require.NoError(d.t, err)
	require.Equal(d.t, http.StatusOK, rsp.StatusCode, "%s %s: %s", method, path, answer)
	return answer
}

func (d *device) apdu(ins, p1 byte, data []byte) ([]byte, uint16) {
	d.t.Helper()
	require.LessOrEqual(d.t, len(data), 250)
	command := append([]byte{0x55, ins, p1, 0, byte(len(data))}, data...)
	var answer struct{ Data string }
	require.NoError(d.t, json.Unmarshal(d.do(http.MethodPost, "/apdu", map[string]string{"data": hex.EncodeToString(command)}), &answer))
	raw, err := hex.DecodeString(answer.Data)
	require.NoError(d.t, err)
	require.GreaterOrEqual(d.t, len(raw), 2)
	n := len(raw) - 2
	return raw[:n], binary.BigEndian.Uint16(raw[n:])
}

func devicePathBytes() []byte {
	var out []byte
	for _, v := range []uint32{44 | 1<<31, 118 | 1<<31, 0 | 1<<31, 0, 0} {
		out = binary.LittleEndian.AppendUint32(out, v)
	}
	return out
}

func devicePrefix() []byte {
	return append([]byte{byte(len(AccountAddressPrefix))}, AccountAddressPrefix...)
}

func (d *device) address(show bool) ([]byte, string) {
	d.t.Helper()
	p1 := byte(0)
	if show {
		p1 = 1
	}
	var answer []byte
	var code uint16
	ask := func() { answer, code = d.apdu(0x04, p1, append(devicePrefix(), devicePathBytes()...)) }
	if show {
		d.review("address", true, ask)
	} else {
		ask()
	}
	require.Equal(d.t, uint16(0x9000), code)
	require.Greater(d.t, len(answer), 33)
	return answer[:33], string(answer[33:])
}

func (d *device) sign(name string, doc []byte, approve bool) ([]byte, uint16) {
	d.t.Helper()
	_, code := d.apdu(0x02, 0, append(devicePathBytes(), devicePrefix()...))
	require.Equal(d.t, uint16(0x9000), code)
	for len(doc) > 250 {
		_, code = d.apdu(0x02, 1, doc[:250])
		require.Equal(d.t, uint16(0x9000), code)
		doc = doc[250:]
	}
	var answer []byte
	d.review(name, approve, func() { answer, code = d.apdu(0x02, 2, doc) })
	return answer, code
}

var (
	deviceYes = regexp.MustCompile(`(?i)^(approve|confirm|sign transaction|sign message)`)
	deviceNo  = regexp.MustCompile(`(?i)^(reject|cancel)`)
)

// review runs a command that waits for the person, reads every screen, and answers on the button asked for.
func (d *device) review(name string, approve bool, command func()) {
	d.t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); command() }()
	want := deviceNo
	if approve {
		want = deviceYes
	}
	var log []string
	defer func() { d.keep(name+".txt", []byte(strings.Join(log, "\n")+"\n")) }()
	for i := 0; i < 80; i++ {
		select {
		case <-done:
			return
		case <-time.After(700 * time.Millisecond):
		}
		var screen struct{ Events []struct{ Text string } }
		require.NoError(d.t, json.Unmarshal(d.do(http.MethodGet, "/events?currentscreenonly=true", nil), &screen))
		var lines []string
		for _, e := range screen.Events {
			lines = append(lines, e.Text)
		}
		text := strings.Join(lines, " | ")
		log = append(log, fmt.Sprintf("%02d %s", i, text))
		d.keep(fmt.Sprintf("%s-%02d.png", name, i), d.do(http.MethodGet, "/screenshot", nil))
		button := "right"
		if want.MatchString(text) {
			button = "both"
		}
		d.do(http.MethodPost, "/button/"+button, map[string]string{"action": "press-and-release"})
	}
	d.t.Fatalf("%s: no answer after 80 screens:\n%s", name, strings.Join(log, "\n"))
}

func (d *device) keep(name string, content []byte) {
	if d.out != "" {
		require.NoError(d.t, os.WriteFile(filepath.Join(d.out, name), content, 0o644))
	}
}
