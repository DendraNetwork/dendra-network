package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// fakeTerm is a terminal whose answers are given: what it was shown is kept, as the person in front of it saw it.
type fakeTerm struct {
	shown         bytes.Buffer
	lines, hidden []string
	hiddenPrompts []string
}

func (f *fakeTerm) Write(p []byte) (int, error) { return f.shown.Write(p) }

func (f *fakeTerm) Line(prompt string) (string, error) {
	f.shown.WriteString(prompt)
	if len(f.lines) == 0 {
		return "", nil
	}
	a := f.lines[0]
	f.lines = f.lines[1:]
	return a, nil
}

func (f *fakeTerm) Hidden(prompt string) (string, error) {
	f.shown.WriteString(prompt)
	f.hiddenPrompts = append(f.hiddenPrompts, prompt)
	if len(f.hidden) == 0 {
		return "", errors.New("the terminal was closed")
	}
	a := f.hidden[0]
	f.hidden = f.hidden[1:]
	return a, nil
}

// fixed makes the next phrase seven24 and the words asked back positions 1, 6 and 24.
func fixed(t *testing.T) []string {
	t.Helper()
	savedE, savedP := Entropy, Pick
	t.Cleanup(func() { Entropy, Pick = savedE, savedP })
	Entropy = bytes.NewReader(bytes.Repeat([]byte{0x7f}, 32))
	Pick = func(n, k int) ([]int, error) { return []int{0, 5, 23}, nil }
	return strings.Fields(seven24)
}

// captured runs f with the process's standard output and error sent to files, and returns what reached them.
func captured(t *testing.T, f func()) string {
	t.Helper()
	dir := t.TempDir()
	o, _ := os.Create(filepath.Join(dir, "stdout"))
	e, _ := os.Create(filepath.Join(dir, "stderr"))
	so, se := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = o, e
	f()
	os.Stdout, os.Stderr = so, se
	o.Close()
	e.Close()
	a, _ := os.ReadFile(o.Name())
	b, _ := os.ReadFile(e.Name())
	return string(a) + string(b)
}

// Decision 3: the creation shows the 24 words on the terminal once, asks three back, and returns the address only;
// no word reaches the standard output or error, the environment, or a file of the working directory.
func TestCreateShowsTheWordsOnTheTerminalOnly(t *testing.T) {
	words := fixed(t)
	want, _ := Address(words)
	cwd := t.TempDir()
	t.Chdir(cwd)
	f := &fakeTerm{lines: []string{""}, hidden: []string{words[0], words[5], words[23]}}
	var addr string
	var err error
	leaked := captured(t, func() { addr, err = Create(f) })
	if err != nil || addr != want {
		t.Fatalf("address %q, err %v, want %s", addr, err, want)
	}
	// The positive control: the person in front of the terminal saw every word, numbered.
	for i, w := range words {
		if !strings.Contains(f.shown.String(), strings.TrimSpace(fmtCell(i, w))) {
			t.Fatalf("word %d is not shown on the terminal", i+1)
		}
	}
	if !strings.Contains(f.shown.String(), ClearScreen) {
		t.Fatal("the screen is not cleared before the words are asked back")
	}
	if len(f.hiddenPrompts) != Asked {
		t.Fatalf("%d words asked back, want %d", len(f.hiddenPrompts), Asked)
	}
	for _, w := range []string{"legal", "winner", "sausage", "useful", "title"} {
		if strings.Contains(leaked, w) {
			t.Fatalf("a word reached the standard output or error: %q", leaked)
		}
		for _, kv := range os.Environ() {
			if strings.Contains(kv, w) {
				t.Fatalf("a word is in the environment: %s", kv)
			}
		}
	}
	if leaked != "" {
		t.Fatalf("the creation wrote outside the terminal: %q", leaked)
	}
	if ents, _ := os.ReadDir(cwd); len(ents) != 0 {
		t.Fatalf("the creation wrote %d files", len(ents))
	}
}

// Decision 3: words not given back are no wallet: after Rounds the creation ends with no address.
func TestCreateRefusesWordsNotGivenBack(t *testing.T) {
	words := fixed(t)
	var hidden []string
	for i := 0; i < Rounds; i++ {
		hidden = append(hidden, words[0], words[5], words[22])
	}
	f := &fakeTerm{hidden: hidden}
	addr, err := Create(f)
	if !errors.Is(err, ErrNotWritten) || addr != "" {
		t.Fatalf("address %q, err %v", addr, err)
	}
	if strings.Count(f.shown.String(), "24 words of your new wallet") != Rounds {
		t.Fatal("the words are not shown again after a wrong answer")
	}
}

// One wrong answer shows the words again, and the second round can succeed.
func TestCreateShowsTheWordsAgainAfterAMiss(t *testing.T) {
	words := fixed(t)
	f := &fakeTerm{hidden: []string{words[0], "zoo", words[23], words[0], words[5], words[23]}}
	if addr, err := Create(f); err != nil || addr == "" {
		t.Fatalf("address %q, err %v", addr, err)
	}
}

// Decision 5: the words of an existing wallet are typed one by one; a word off the list is asked again, and a phrase
// whose checksum fails twice is refused.
func TestReadPhrase(t *testing.T) {
	words := strings.Fields(seven24)
	f := &fakeTerm{hidden: append([]string{"legall"}, words...)}
	got, err := ReadPhrase(f)
	if err != nil || strings.Join(got, " ") != seven24 {
		t.Fatalf("%v %v", got, err)
	}
	if !strings.Contains(f.shown.String(), "not a word of the list") {
		t.Fatal("a word off the list was not asked again")
	}
	bad := strings.Fields(strings.Replace(seven24, "title", "useful", 1))
	f = &fakeTerm{hidden: append(append([]string{}, bad...), bad...)}
	if _, err := ReadPhrase(f); !errors.Is(err, ErrChecksum) {
		t.Fatalf("a phrase whose checksum fails: %v", err)
	}
}

// Decision 4: the flag of a rented host, by its variable or its file; a file that cannot be read sets it too.
func TestRentedHostFlag(t *testing.T) {
	saved := RentedHostFile
	t.Cleanup(func() { RentedHostFile = saved })
	dir := t.TempDir()
	RentedHostFile = filepath.Join(dir, "rented-host")
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == RentedHostEnv {
				return v
			}
			return ""
		}
	}
	if why := RentedHost(env("")); why != "" {
		t.Fatalf("no flag: %q", why)
	}
	if why := RentedHost(env("0")); why != "" {
		t.Fatalf("flag 0: %q", why)
	}
	if why := RentedHost(env("1")); !strings.Contains(why, RentedHostEnv) {
		t.Fatalf("flag 1: %q", why)
	}
	if err := os.WriteFile(RentedHostFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if why := RentedHost(env("")); !strings.Contains(why, "exists") {
		t.Fatalf("file: %q", why)
	}
	RentedHostFile = filepath.Join(dir, "rented-host", "below-a-file")
	if why := RentedHost(env("")); !strings.Contains(why, "cannot be read") {
		t.Fatalf("unreadable: %q", why)
	}
}

// The real terminal check refuses a pipe: the test binary's standard input is not a terminal.
func TestOpenTerminalRefusesAPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	saved := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = saved }()
	if _, _, err := OpenTerminal(); !errors.Is(err, ErrNoTerminal) {
		t.Fatalf("a pipe was taken for a terminal: %v", err)
	}
}

// The signature is the one the ante checks in SIGN_MODE_DIRECT: the SignDoc of the body, the auth info, the chain id
// and the account number, verified here with the signer's public key, independently of the SDK's signing helpers.
func TestSignedIsWhatTheAnteVerifies(t *testing.T) {
	key, from, err := Key(strings.Fields(seven24))
	if err != nil {
		t.Fatal(err)
	}
	defer Clear(key)
	to, _ := Address(strings.Fields(ones24))
	msgs := []sdk.Msg{&banktypes.MsgSend{FromAddress: from, ToAddress: to, Amount: sdk.NewCoins(sdk.NewInt64Coin("udndr", 1))}}
	fee := sdk.NewCoins(sdk.NewInt64Coin("udndr", 5))
	js, err := Signed(msgs, 1601, fee, key, "dendra-1", 9, 4)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := TxConfig()
	tx, err := cfg.TxJSONDecoder()(js)
	if err != nil {
		t.Fatal(err)
	}
	bz, err := cfg.TxEncoder()(tx)
	if err != nil {
		t.Fatal(err)
	}
	var raw txtypes.TxRaw
	if err := raw.Unmarshal(bz); err != nil || len(raw.Signatures) != 1 {
		t.Fatalf("%v, %d signatures", err, len(raw.Signatures))
	}
	verify := func(chainID string, account uint64) bool {
		doc := txtypes.SignDoc{BodyBytes: raw.BodyBytes, AuthInfoBytes: raw.AuthInfoBytes, ChainId: chainID, AccountNumber: account}
		b, _ := doc.Marshal()
		return key.PubKey().VerifySignature(b, raw.Signatures[0])
	}
	if !verify("dendra-1", 9) {
		t.Fatal("the signature does not verify")
	}
	if verify("dendra-2", 9) || verify("dendra-1", 8) {
		t.Fatal("the signature verifies for another chain or account: the check proves nothing")
	}
	var info txtypes.AuthInfo
	if err := info.Unmarshal(raw.AuthInfoBytes); err != nil || info.SignerInfos[0].Sequence != 4 || info.Fee.GasLimit != 1601 || !info.Fee.Amount.Equal(fee) {
		t.Fatalf("auth info %v %v", info, err)
	}
	if bytes.Contains(js, []byte(seven24)) || bytes.Contains(js, key.Key) {
		t.Fatal("the signed transaction carries the phrase or the key")
	}
}

func fmtCell(i int, w string) string { return fmt.Sprintf("%2d. %s", i+1, w) }
