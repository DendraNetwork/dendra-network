package identity

import (
	"bytes"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	kitwallet "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wallet"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The owner's words (the seven24 vector of dendra/onchain-staging/dendra_wallet_vector_test.sh) and this machine's
// key (the ones24 vector's address); another address that is neither.
const (
	ownerWords   = "legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth title"
	machineWords = "zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo vote"
	strangeWords = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"
)

func addrOf(t *testing.T, words string) string {
	t.Helper()
	a, err := kitwallet.Address(strings.Fields(words))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// signCase is a chain and a keys volume as `wallet sign` finds them.
type signCase struct {
	owner, operator, mid string
	keydir, keyring      string
	registry             string // the answer of query jobs get-miner, a shell fragment
	opBalance            string // the balances list of the operator
	ownerBalance         string
	price                string
	stakeMax             uint64
	dir                  string // the fake dendrad's directory
}

func newSignCase(t *testing.T) *signCase {
	t.Helper()
	s := &signCase{owner: addrOf(t, ownerWords), operator: addrOf(t, machineWords), stakeMax: 10_000_000,
		opBalance: "[]", ownerBalance: "50000000", price: "0.0025udndr",
		registry: `echo 'Error: rpc error: code = NotFound desc = no such miner' >&2; exit 1`}
	var err error
	if s.mid, err = MinerID(s.owner); err != nil {
		t.Fatal(err)
	}
	s.keydir, s.keyring = t.TempDir(), t.TempDir()
	_, raw, err := bech32.DecodeAndConvert(s.operator)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.keyring, "keyring-file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.keyring, "keyring-file", hex.EncodeToString(raw)+".address"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *signCase) prepare(t *testing.T, file string, m sdk.Msg) {
	t.Helper()
	js, err := kitwallet.Unsigned([]sdk.Msg{m}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.keydir, file), append(js, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *signCase) create(stake uint64, operator, payout string) *jobstypes.MsgCreateMiner {
	return &jobstypes.MsgCreateMiner{Creator: s.owner, MinerId: s.mid, Operator: operator, Region: "eu", Stake: stake,
		EncPubkey: "enc", PayoutAddress: payout}
}

func (s *signCase) chain(t *testing.T) *chaincli.Chain {
	t.Helper()
	t.Setenv(chaincli.GasPriceEnv, s.price)
	s.dir = fake(t, `case "$*" in
  "query jobs get-miner"*) `+s.registry+` ;;
  "query bank balances `+s.operator+`"*) echo '{"balances":`+s.opBalance+`}' ;;
  "query bank balances `+s.owner+`"*) echo '{"balances":[{"denom":"udndr","amount":"`+s.ownerBalance+`"}]}' ;;
  "tx simulate"*) cat > "$(dirname "$0")/sim.json"; echo '{"gas_info":{"gas_used":"1000"}}' ;;
  "query auth account"*) echo '{"account":{"address":"`+s.owner+`","account_number":"9","sequence":"4"}}' ;;
  "tx broadcast"*) cat > "$(dirname "$0")/broadcast.json"; echo '{"code":0,"txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"}' ;;
  "query tx"*) echo '{"txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB","height":"7","code":0}' ;;
  *) exit 9 ;;
esac`)
	return &chaincli.Chain{ChainID: "dendra-1"}
}

// files is every file under the directories, with its content.
func files(t *testing.T, dirs ...string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, d := range dirs {
		_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				b, _ := os.ReadFile(p)
				out[p] = b
			}
			return nil
		})
	}
	return out
}

func names(m map[string][]byte) []string {
	var n []string
	for k := range m {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// Decision 3 and 6: the wallet signs the owner's create-miner in memory, with the transfer that opens this machine's
// account, at the fee of the simulated gas; the chain gets a transaction the ante verifies, and no key, no word and no
// new file is left on the machine.
func TestWalletSignsTheRegistrationInMemory(t *testing.T) {
	s := newSignCase(t)
	s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
	c := s.chain(t)
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	before := files(t, s.keydir, s.keyring, home, tmp)

	p, err := PlanOwnerSign(c, s.keydir, s.keyring, s.owner, s.owner, s.stakeMax)
	if err != nil {
		t.Fatal(err)
	}
	if p.Sub != "create-miner" || !p.Open || len(p.Msgs) != 2 || p.Gas != 1601 || p.Fee.AmountOf("udndr").Int64() != 5 {
		t.Fatalf("plan %+v", p)
	}
	for _, want := range []string{s.mid, s.operator, "5000000 udndr", "1 udndr", "fee of 5 udndr"} {
		if !strings.Contains(p.Summary(), want) {
			t.Fatalf("the summary does not say %q:\n%s", want, p.Summary())
		}
	}
	key, addr, err := kitwallet.Key(strings.Fields(ownerWords))
	if err != nil || addr != s.owner {
		t.Fatal(addr, err)
	}
	priv := append([]byte(nil), key.Key...)
	pub := key.PubKey()
	_, height, err := SignAndSend(c, p, key)
	kitwallet.Clear(key)
	if err != nil || height != 7 {
		t.Fatalf("height %d, %v", height, err)
	}

	// What the chain got: the two messages, signed by the owner for this chain, account and sequence.
	js, err := os.ReadFile(filepath.Join(s.dir, "broadcast.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := kitwallet.TxConfig()
	tx, err := cfg.TxJSONDecoder()(js)
	if err != nil {
		t.Fatal(err)
	}
	msgs := tx.GetMsgs()
	cm, ok1 := msgs[0].(*jobstypes.MsgCreateMiner)
	send, ok2 := msgs[1].(*banktypes.MsgSend)
	if !ok1 || !ok2 || cm.Operator != s.operator || send.FromAddress != s.owner || send.ToAddress != s.operator || send.Amount.String() != "1udndr" {
		t.Fatalf("messages %v", msgs)
	}
	bz, _ := cfg.TxEncoder()(tx)
	var raw txtypes.TxRaw
	if err := raw.Unmarshal(bz); err != nil {
		t.Fatal(err)
	}
	doc := txtypes.SignDoc{BodyBytes: raw.BodyBytes, AuthInfoBytes: raw.AuthInfoBytes, ChainId: "dendra-1", AccountNumber: 9}
	db, _ := doc.Marshal()
	if !pub.VerifySignature(db, raw.Signatures[0]) {
		t.Fatal("the broadcast transaction does not verify against the owner's key")
	}

	// Nothing of the wallet was left: no new file, and no file carries the key or a word.
	after := files(t, s.keydir, s.keyring, home, tmp)
	if strings.Join(names(before), "\n") != strings.Join(names(after), "\n") {
		t.Fatalf("files before:\n%v\nafter:\n%v", names(before), names(after))
	}
	all := files(t, s.keydir, s.keyring, home, tmp, s.dir)
	for p, b := range all {
		if bytes.Contains(b, priv) || bytes.Contains(b, []byte(hex.EncodeToString(priv))) || bytes.Contains(b, []byte("sausage")) {
			t.Fatalf("%s carries the key or a word", p)
		}
	}
	for _, kv := range os.Environ() {
		if strings.Contains(kv, "sausage") || strings.Contains(kv, hex.EncodeToString(priv)) {
			t.Fatalf("the environment carries the key or a word: %s", kv)
		}
	}
}

// The transfer is there only for a key with no account: a funded operator gets none.
func TestWalletSignOpensOnlyAnEmptyAccount(t *testing.T) {
	s := newSignCase(t)
	s.opBalance = `[{"denom":"udndr","amount":"3"}]`
	s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
	p, err := PlanOwnerSign(s.chain(t), s.keydir, s.keyring, s.owner, s.owner, s.stakeMax)
	if err != nil || p.Open || len(p.Msgs) != 1 || strings.Contains(p.Summary(), "opens this machine's account") {
		t.Fatalf("%+v %v", p, err)
	}
}

// Decision 7: a replaced machine is an update-miner signed by the wallet, naming the new key, no stake moving.
func TestWalletSignsTheOperatorReplacement(t *testing.T) {
	s := newSignCase(t)
	old := addrOf(t, strangeWords)
	s.registry = `echo '{"miner":{"miner_id":"` + s.mid + `","creator":"` + s.owner + `","operator":"` + old + `","region":"eu","stake":"5000000","payout_address":"` + s.owner + `"}}'`
	s.prepare(t, OwnerTxFile["update-miner"], &jobstypes.MsgUpdateMiner{Creator: s.owner, MinerId: s.mid, Operator: s.operator, Region: "eu"})
	p, err := PlanOwnerSign(s.chain(t), s.keydir, s.keyring, s.owner, s.owner, s.stakeMax)
	if err != nil || p.Sub != "update-miner" || p.Operator != s.operator || p.Stake != 0 {
		t.Fatalf("%+v %v", p, err)
	}
	if !strings.Contains(p.Summary(), "no stake moves") || !strings.Contains(p.Summary(), s.owner) {
		t.Fatal(p.Summary())
	}
}

// A miner the chain records as operated by this machine, paid where the settings say, has nothing to sign.
func TestWalletSignHasNothingToSign(t *testing.T) {
	s := newSignCase(t)
	s.registry = `echo '{"miner":{"miner_id":"` + s.mid + `","creator":"` + s.owner + `","operator":"` + s.operator + `","region":"eu","stake":"5000000","payout_address":"` + s.owner + `"}}'`
	if _, err := PlanOwnerSign(s.chain(t), s.keydir, s.keyring, s.owner, s.owner, s.stakeMax); err != ErrNothingToSign {
		t.Fatalf("%v", err)
	}
}

// Every field the words would sign is checked first: a refusal names why, and nothing reaches the chain.
func TestWalletSignRefuses(t *testing.T) {
	cases := []struct {
		name, want string
		set        func(t *testing.T, s *signCase)
	}{
		{"an operator that is not this machine's key", "not a key of this machine", func(t *testing.T, s *signCase) {
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, addrOf(t, strangeWords), s.owner))
		}},
		{"no stake", "outside 0 < stake", func(t *testing.T, s *signCase) {
			s.prepare(t, OwnerTxFile["create-miner"], s.create(0, s.operator, s.owner))
		}},
		{"a stake above stake_max", "outside 0 < stake", func(t *testing.T, s *signCase) {
			s.prepare(t, OwnerTxFile["create-miner"], s.create(s.stakeMax+1, s.operator, s.owner))
		}},
		{"another payout", "the settings name", func(t *testing.T, s *signCase) {
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, addrOf(t, strangeWords)))
		}},
		{"a fee above the cap", "above the cap", func(t *testing.T, s *signCase) {
			s.price = "1000udndr"
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
		{"no price", "pays a fee", func(t *testing.T, s *signCase) {
			s.price = ""
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
		{"a wallet that cannot pay", "fund it first", func(t *testing.T, s *signCase) {
			s.ownerBalance = "5000005"
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
		{"an operator balance not read", "could not be read", func(t *testing.T, s *signCase) {
			s.opBalance = `"broken`
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
		{"a registry not read", "could not be read", func(t *testing.T, s *signCase) {
			s.registry = `echo 'connection refused' >&2; exit 2`
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
		{"a miner registered by another wallet", "not by the owner", func(t *testing.T, s *signCase) {
			s.registry = `echo '{"miner":{"miner_id":"` + s.mid + `","creator":"` + addrOf(t, strangeWords) + `","operator":"x","region":"eu","stake":"1"}}'`
		}},
		{"an update that moves the stake", "changes the stake", func(t *testing.T, s *signCase) {
			s.registry = `echo '{"miner":{"miner_id":"` + s.mid + `","creator":"` + s.owner + `","operator":"x","region":"eu","stake":"5000000"}}'`
			s.prepare(t, OwnerTxFile["update-miner"], &jobstypes.MsgUpdateMiner{Creator: s.owner, MinerId: s.mid, Operator: s.operator, Region: "eu", Stake: 7})
		}},
		{"a create-miner where an update is due", "not /dendra.jobs.v1.MsgUpdateMiner", func(t *testing.T, s *signCase) {
			s.registry = `echo '{"miner":{"miner_id":"` + s.mid + `","creator":"` + s.owner + `","operator":"x","region":"eu","stake":"5000000"}}'`
			s.prepare(t, OwnerTxFile["update-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
		{"nothing prepared", "has not prepared", func(t *testing.T, s *signCase) {}},
		{"no key on this machine", "no key of this machine", func(t *testing.T, s *signCase) {
			s.keyring = t.TempDir()
			s.prepare(t, OwnerTxFile["create-miner"], s.create(5_000_000, s.operator, s.owner))
		}},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			s := newSignCase(t)
			k.set(t, s)
			_, err := PlanOwnerSign(s.chain(t), s.keydir, s.keyring, s.owner, s.owner, s.stakeMax)
			if err == nil || !strings.Contains(err.Error(), k.want) {
				t.Fatalf("err %v, want %q", err, k.want)
			}
			if strings.Contains(calls(t, s.dir), "tx broadcast") {
				t.Fatal("a refused transaction reached the chain")
			}
		})
	}
	if _, err := PlanOwnerSign(&chaincli.Chain{ChainID: "dendra-1"}, t.TempDir(), t.TempDir(), "", "", 1); err == nil {
		t.Fatal("signed with no owner")
	}
}

// The fee is gas times the price rounded up, as the ante computes it.
func TestFeeOfRoundsUp(t *testing.T) {
	for _, c := range []struct {
		gas   uint64
		price string
		want  int64
	}{{1601, "0.0025udndr", 5}, {1000, "0.001udndr", 1}, {1000, "1udndr", 1000}, {1, "0.000000000000000001udndr", 1}} {
		f, err := FeeOf(c.gas, c.price)
		if err != nil || f.AmountOf("udndr").Int64() != c.want {
			t.Fatalf("%d x %s: %v %v, want %d", c.gas, c.price, f, err, c.want)
		}
	}
	if f, err := FeeOf(1000, ""); err == nil {
		t.Fatalf("computed a fee without a price: %v", f)
	}
}

// The summary shown before the words names who is paid once the update is applied: the recorded payout address when
// there is one, else the new operator, never the operator it replaces (x/jobs/keeper/payee.go::PayeeOf).
func TestWalletSignSummaryNamesThePayeeAfterTheUpdate(t *testing.T) {
	p := SignPlan{Owner: "w", ChainID: "c", MinerID: "dm1x", Sub: "update-miner", Operator: "dendra1newoperator",
		Record: Registration{Operator: "dendra1oldoperator"}}
	got := p.Summary()
	if !strings.Contains(got, "paid to the new operator, as the chain records no payout address: dendra1newoperator") ||
		strings.Contains(got, "dendra1oldoperator") {
		t.Fatalf("an update with no payout recorded names the wrong payee:\n%s", got)
	}
	p.Record.PayoutAddress = "dendra1thewallet"
	if got := p.Summary(); !strings.Contains(got, "as the chain records now, to: dendra1thewallet") {
		t.Fatalf("an update keeps the recorded payout, and the summary does not say so:\n%s", got)
	}
}
