package wallet

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// The phrases of dendra/onchain-staging/dendra_wallet_vector_test.sh: the 12 words whose address the site's wallet
// pins (wallet/build-vendor.sh), and three of 24 words.
const (
	pinned12     = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	pinned12Addr = "dendra19rl4cm2hmr8afy4kldpxz3fka4jguq0ax8k3fr"
	zero24       = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"
	seven24      = "legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth title"
	ones24       = "zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo vote"
)

// keysAddRecover is the address `dendrad keys add --recover` gives a phrase: the SDK keyring's own path, from the
// phrase to the record, at the same BIP-44 path.
func keysAddRecover(t *testing.T, phrase string) string {
	t.Helper()
	reg := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(reg)
	kr := keyring.NewInMemory(codec.NewProtoCodec(reg))
	rec, err := kr.NewAccount("w", phrase, "", hd.CreateHDPath(118, 0, 0).String(), hd.Secp256k1)
	if err != nil {
		t.Fatal(err)
	}
	a, err := rec.GetAddress()
	if err != nil {
		t.Fatal(err)
	}
	s, err := bech32.ConvertAndEncode(Prefix, a)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Decision 3 and 5: the words the kit makes and reads give the address the site's wallet and dendrad give.
func TestDerivationIsTheVector(t *testing.T) {
	if _, a, err := derive(pinned12); err != nil || a != pinned12Addr {
		t.Fatalf("pinned vector: %q %v, want %s", a, err, pinned12Addr)
	}
	for _, p := range []string{zero24, seven24, ones24} {
		key, a, err := Key(strings.Fields(p))
		if err != nil {
			t.Fatal(err)
		}
		Clear(key)
		if want := keysAddRecover(t, p); a != want {
			t.Fatalf("%.20s...: %s, dendrad keys add --recover gives %s", p, a, want)
		}
	}
}

// A new phrase is 24 words from 256 bits of entropy: the zero entropy is the zero24 vector.
func TestNewPhraseIs256Bits(t *testing.T) {
	saved := Entropy
	defer func() { Entropy = saved }()
	Entropy = bytes.NewReader(make([]byte, 32))
	w, err := NewPhrase()
	if err != nil || strings.Join(w, " ") != zero24 {
		t.Fatalf("%v %v", w, err)
	}
	Entropy = bytes.NewReader(make([]byte, 31))
	if _, err := NewPhrase(); err == nil {
		t.Fatal("a phrase from 31 bytes of entropy")
	}
}

// A phrase that is not 24 words of the list with its checksum gives no key.
func TestKeyRefusesWhatIsNotAPhrase(t *testing.T) {
	bad := strings.Fields(strings.Replace(zero24, " art", " abandon", 1))
	if _, _, err := Key(bad); !errors.Is(err, ErrChecksum) {
		t.Fatalf("checksum: %v", err)
	}
	notWord := strings.Fields(strings.Replace(zero24, " art", " arts", 1))
	if _, _, err := Key(notWord); err == nil {
		t.Fatal("a word off the list was taken")
	}
	if _, _, err := Key(strings.Fields(pinned12)); err == nil {
		t.Fatal("12 words were taken where 24 are required")
	}
}

func TestClearOverwritesTheKey(t *testing.T) {
	key, _, err := Key(strings.Fields(seven24))
	if err != nil {
		t.Fatal(err)
	}
	b := key.Key
	Clear(key)
	if key.Key != nil || !bytes.Equal(b, make([]byte, len(b))) {
		t.Fatal("the key bytes are still there")
	}
}
