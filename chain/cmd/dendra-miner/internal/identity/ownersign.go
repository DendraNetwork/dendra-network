package identity

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	kitwallet "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wallet"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Validate the prepared registration and its costs before signing in memory.

// FeeCap limits what the owner may pay in udndr when signing here.
const FeeCap = 1_000_000

// Opening funds an empty operator account in the registration transaction.
const Opening = 1

// SignPlan is one owner transaction checked and priced, ready for the words.
type SignPlan struct {
	Sub               string
	MinerID, Owner    string
	Operator, Payout  string
	Stake             uint64
	Open              bool // a transfer of Opening udndr to the operator goes in the same transaction
	Msgs              []sdk.Msg
	Gas               uint64
	Fee               sdk.Coins
	ChainID           string
	Account, Sequence uint64
	OwnerBalance      int64
	Record            Registration
}

// ErrNothingToSign means the operator and requested payout already match.
var ErrNothingToSign = errors.New("the chain already records this machine's key as the operator of the miner, with the payout the settings name: nothing to sign")

// MachineKeys reads the addresses present in the local keyring.
func MachineKeys(keyringDir string) []string {
	var out []string
	for _, sub := range []string{"keyring-file", "keyring-test"} {
		names, _ := filepath.Glob(filepath.Join(keyringDir, sub, "*.address"))
		for _, n := range names {
			raw, err := hex.DecodeString(strings.TrimSuffix(filepath.Base(n), ".address"))
			if err != nil || len(raw) != 20 {
				continue
			}
			if a, err := bech32.ConvertAndEncode(kitwallet.Prefix, raw); err == nil {
				out = append(out, a)
			}
		}
	}
	return out
}

func isMachineKey(list []string, a string) bool {
	for _, x := range list {
		if strings.EqualFold(x, a) {
			return true
		}
	}
	return false
}

// FeeOf rounds gas times price up to a whole coin unit.
func FeeOf(gas uint64, price string) (sdk.Coins, error) {
	if price == "" {
		return nil, errors.New("the gas price is missing")
	}
	p, err := sdkmath.LegacyNewDecFromStr(strings.TrimSuffix(price, "udndr"))
	if err != nil || !p.IsPositive() {
		return nil, fmt.Errorf("the gas price %q cannot be read", price)
	}
	amt := p.MulInt(sdkmath.NewIntFromUint64(gas)).Ceil().TruncateInt()
	return sdk.NewCoins(sdk.NewCoin("udndr", amt)), nil
}

// PlanOwnerSign checks the prepared message, simulates fees and verifies funds without signing.
func PlanOwnerSign(c *chaincli.Chain, keydir, keyringDir, owner, payout string, stakeMax uint64) (SignPlan, error) {
	p := SignPlan{Owner: owner, ChainID: c.ChainID}
	if owner == "" {
		return p, errors.New("no owner is set: the wallet signs the registration of an owner-mode miner only (the " +
			"owner setting of dendra-miner.conf)")
	}
	if c.ChainID == "" {
		return p, errors.New("the chain id is not known: the network of the settings file names it")
	}
	mid, err := MinerID(owner)
	if err != nil {
		return p, fmt.Errorf("the owner %s is not an address of this chain", owner)
	}
	p.MinerID = mid
	r := Registry(c, mid)
	p.Record = r
	switch r.State {
	case RegistryAbsent:
		p.Sub = "create-miner"
	case RegistryPresent:
		p.Sub = "update-miner"
		if !strings.EqualFold(r.Creator, owner) {
			return p, errors.New("this miner was registered by a different wallet, not by the owner in the settings. " +
				"Verify the owner settings and check " + hostcmd.Miner("stake read") + " before signing")
		}
	default:
		return p, fmt.Errorf("the registration of %s could not be read (%s): nothing is signed on a guess", mid, r.Why)
	}
	mine := MachineKeys(keyringDir)
	if len(mine) == 0 {
		return p, fmt.Errorf("no key of this machine was found in %s: start the miner once, so that it makes its key "+
			"and prepares the registration", keyringDir)
	}
	if p.Sub == "update-miner" && isMachineKey(mine, r.Operator) &&
		(payout == "" || strings.EqualFold(r.PayoutAddress, payout)) {
		return p, ErrNothingToSign
	}
	path := filepath.Join(keydir, OwnerTxFile[p.Sub])
	text, err := os.ReadFile(path)
	if err != nil {
		return p, fmt.Errorf("the daemon has not prepared the %s yet (%s is not there): it does, within a minute of "+
			"its start, once the chain can be read", p.Sub, path)
	}
	if why := CheckOwnerTx(string(text), p.Sub, owner, mid, false); why != "" {
		return p, fmt.Errorf("the prepared %s is refused: %s", p.Sub, why)
	}
	msgs, err := kitwallet.Messages(text)
	if err != nil || len(msgs) != 1 {
		return p, fmt.Errorf("the prepared %s cannot be read as one message", p.Sub)
	}
	if err := p.checkRegistration(msgs[0], payout, stakeMax); err != nil {
		return p, err
	}
	if !isMachineKey(mine, p.Operator) {
		return p, fmt.Errorf("the prepared %s names an operator that is not a key of this machine. Check for a "+
			"changed volume with "+hostcmd.Docker("volume ls")+" and verify "+
			hostcmd.Miner("selftest --only C3")+" before signing", p.Sub)
	}
	all := []sdk.Msg{msgs[0]}
	bal, read := Balance(c, p.Operator)
	if !read {
		return p, fmt.Errorf("the balance of this machine's key %s could not be read: nothing is signed on a guess",
			p.Operator)
	}
	if bal == 0 {
		p.Open = true
		all = append(all, &banktypes.MsgSend{FromAddress: owner, ToAddress: p.Operator,
			Amount: sdk.NewCoins(sdk.NewInt64Coin("udndr", Opening))})
	}
	p.Msgs = all
	err = p.priceRegistration(c)
	return p, err
}

func (p *SignPlan) checkRegistration(msg sdk.Msg, payout string, stakeMax uint64) error {
	owner, mid := p.Owner, p.MinerID
	switch m := msg.(type) {
	case *jobstypes.MsgCreateMiner:
		if p.Sub != "create-miner" {
			return errors.New("the prepared transaction is a create-miner, and the miner is already registered")
		}
		if m.Creator != owner || m.MinerId != mid {
			return errors.New("the prepared create-miner is not the owner's for this miner")
		}
		if m.Stake == 0 || m.Stake > stakeMax {
			return fmt.Errorf("the prepared create-miner bonds %d udndr, outside 0 < stake <= stake_max (%d)", m.Stake, stakeMax)
		}
		if !strings.EqualFold(m.PayoutAddress, payout) {
			return fmt.Errorf("the prepared create-miner pays %q, and the settings name %q", m.PayoutAddress, payout)
		}
		p.Operator, p.Payout, p.Stake = m.Operator, m.PayoutAddress, m.Stake
	case *jobstypes.MsgUpdateMiner:
		if p.Sub != "update-miner" {
			return errors.New("the prepared transaction is an update-miner, and the miner is not registered")
		}
		if m.Creator != owner || m.MinerId != mid {
			return errors.New("the prepared update-miner is not the owner's for this miner")
		}
		if m.Stake != 0 {
			return fmt.Errorf("the prepared update-miner changes the stake (%d udndr): the kit signs none that does", m.Stake)
		}
		if m.PayoutAddress != "" && !strings.EqualFold(m.PayoutAddress, payout) {
			return fmt.Errorf("the prepared update-miner pays %q, and the settings name %q", m.PayoutAddress, payout)
		}
		p.Operator, p.Payout = m.Operator, m.PayoutAddress
	default:
		return errors.New("the prepared transaction is not a create-miner or an update-miner")
	}
	return nil
}

func (p *SignPlan) priceRegistration(c *chaincli.Chain) error {
	owner := p.Owner
	price, err := chaincli.GasPrice(c.ChainID, os.Getenv(chaincli.GasPriceEnv))
	if err != nil {
		return fmt.Errorf("the transaction pays a fee and is not signed: %w", err)
	}
	draft, err := kitwallet.Unsigned(p.Msgs, 0, nil)
	if err != nil {
		return err
	}
	gas, said := simulateOwner(string(draft), owner, c.ChainID, c.NodeFlags())
	if said != "" {
		return fmt.Errorf("the chain refused the simulation of this %s: %s", p.Sub, said)
	}
	p.Gas = gas
	if p.Fee, err = FeeOf(gas, price); err != nil {
		return err
	}
	if fee := p.Fee.AmountOf("udndr"); fee.GT(sdkmath.NewInt(FeeCap)) {
		return fmt.Errorf("the fee would be %s udndr, above the cap of %d udndr the words may sign: sign it offline "+
			"instead ("+hostcmd.Miner("wallet recover")+" names the way)", fee, FeeCap)
	}
	an, seq, err := OwnerAccount(owner, c.NodeFlags())
	if err != nil {
		return err
	}
	if p.Account, err = strconv.ParseUint(an, 10, 64); err != nil {
		return errors.New("the owner's account number cannot be read")
	}
	if p.Sequence, err = strconv.ParseUint(seq, 10, 64); err != nil {
		return errors.New("the owner's sequence cannot be read")
	}
	b, read := Balance(c, owner)
	if !read {
		return fmt.Errorf("the balance of the wallet %s could not be read: nothing is signed on a guess", owner)
	}
	p.OwnerBalance = b
	need := p.Fee.AmountOf("udndr").Add(sdkmath.NewIntFromUint64(p.Stake))
	if p.Open {
		need = need.AddRaw(Opening)
	}
	if sdkmath.NewInt(b).LT(need) {
		return fmt.Errorf("the wallet %s holds %d udndr, and this %s needs %s udndr (stake, fee and opening): fund it "+
			"first", owner, b, p.Sub, need)
	}
	return nil
}

// Summary is what the wallet is asked to sign, shown before a word is typed.
func (p SignPlan) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "The wallet %s is asked to sign, on chain %s:\n", p.Owner, p.ChainID)
	if p.Sub == "create-miner" {
		fmt.Fprintf(&b, "  - the registration of the miner %s, bonding %d udndr from the wallet;\n", p.MinerID, p.Stake)
	} else {
		fmt.Fprintf(&b, "  - an update of the miner %s (no stake moves);\n", p.MinerID)
	}
	fmt.Fprintf(&b, "    its operator, the key of this machine that mines and signs the work: %s\n", p.Operator)
	switch {
	case p.Payout != "":
		fmt.Fprintf(&b, "    its income is paid to: %s\n", p.Payout)
	case p.Sub == "update-miner" && p.Record.PayoutAddress != "":
		fmt.Fprintf(&b, "    its income is paid, as the chain records now, to: %s\n", p.Record.PayoutAddress)
	case p.Sub == "update-miner":
		fmt.Fprintf(&b, "    its income is paid to the new operator, as the chain records no payout address: %s\n", p.Operator)
	default:
		fmt.Fprintf(&b, "    its income is paid to the operator\n")
	}
	if p.Open {
		fmt.Fprintf(&b, "  - a transfer of %d udndr to %s, which opens this machine's account on the chain;\n", Opening, p.Operator)
	}
	fmt.Fprintf(&b, "  - a fee of %s udndr (gas %d). The wallet holds %d udndr.\n", p.Fee.AmountOf("udndr"), p.Gas, p.OwnerBalance)
	return b.String()
}

// SignAndSend signs the approved plan and broadcasts it.
func SignAndSend(c *chaincli.Chain, p SignPlan, key kitwallet.PrivKey) (string, uint64, error) {
	signed, err := kitwallet.Signed(p.Msgs, p.Gas, p.Fee, key, p.ChainID, p.Account, p.Sequence)
	if err != nil {
		return "", 0, err
	}
	rc, out, stderr := ownerRun(string(signed), append([]string{"tx", "broadcast", "-", "--output", "json"}, c.NodeFlags()...)...)
	if rc != 0 {
		said := FirstLine(stderr, out)
		if said == "" {
			said = fmt.Sprintf("exit %d", rc)
		}
		return out, 0, fmt.Errorf("the chain refused the transaction: %s", said)
	}
	h, ok := c.Fate(out)
	if !ok {
		return out, h, fmt.Errorf("the transaction was not included with success: %s", FirstLine(out))
	}
	return out, h, nil
}
