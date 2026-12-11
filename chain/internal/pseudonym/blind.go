package pseudonym

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sync"
)

// Blind tokens: a payment the issuer cannot link to the purchase. Prototype of the scheme in
// docs/chantiers/pseudonymat/blind-tokens.md; it is not wired to any money path.
//
// The scheme is Chaum's RSA blind signature over a full-domain hash. The buyer picks a random
// serial, hides its hash under a random factor, and has the issuer (the gateway) sign what it
// cannot read, after paying by an ordinary, linkable payment. The buyer removes the factor and holds
// a (serial, signature) pair that anyone with the public key can check, and that the issuer never
// saw. Spending it shows the serial and the signature; the issuer finds no purchase they belong to.
//
// There is one key per (epoch, value): the key is what says what a token is worth, because the
// issuer cannot read the message it signs. Rotating the epoch bounds the set of spent serials the
// issuer must remember, and it also bounds the anonymity set: a token is unlinkable among the
// tokens of its key that were issued and not yet spent.
//
// Not done here, and written where it belongs: RFC 9474 (`RSABSSA`, with `PSS` padding and a random
// message prefix) is the standardised form and the one to adopt before any real use; the standard
// library has no support for it, so the prototype keeps the older full-domain hash, which is sound in
// the random-oracle model (one-more-RSA assumption). The private-key operation is math/big, not
// constant time: an issuer must run it on a machine no other party can time.

// DefaultKeyBits is the modulus size of an issuer key.
const DefaultKeyBits = 2048

const (
	blindDomain = "dendra/blind-token/v1"
	serialLen   = 32
)

var (
	// ErrBadBlind is a value that is not a residue of the key's modulus.
	ErrBadBlind = errors.New("pseudonym: blinded value out of range")
	// ErrBadToken is a token that does not verify under the key.
	ErrBadToken = errors.New("pseudonym: token does not verify")
	// ErrSpent is a token already spent, or being spent.
	ErrSpent = errors.New("pseudonym: token already spent")
)

// PublicKey is what the issuer publishes for one (epoch, value).
type PublicKey struct {
	N     *big.Int
	E     int
	Epoch uint32
	Value uint64 // what a token of this key is worth, in udndr
}

// ID names the key in a token. It commits to the modulus, the exponent, the epoch and the value, so
// a token cannot be presented under a key of another value.
func (p *PublicKey) ID() string {
	h := sha256.New()
	h.Write([]byte(blindDomain + "/key"))
	var meta [16]byte
	binary.BigEndian.PutUint32(meta[:4], p.Epoch)
	binary.BigEndian.PutUint64(meta[4:12], p.Value)
	binary.BigEndian.PutUint32(meta[12:], uint32(p.E))
	h.Write(meta[:])
	h.Write(p.N.Bytes())
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// IssuerKey is the signing side. The gateway holds one per live (epoch, value).
type IssuerKey struct {
	priv  *rsa.PrivateKey
	epoch uint32
	value uint64
}

// NewIssuerKey generates a key for one epoch and one value.
func NewIssuerKey(bits int, epoch uint32, value uint64) (*IssuerKey, error) {
	if bits < 2048 {
		return nil, errors.New("pseudonym: issuer key under 2048 bits")
	}
	if value == 0 {
		return nil, errors.New("pseudonym: a token of value zero")
	}
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		return nil, err
	}
	return &IssuerKey{priv: priv, epoch: epoch, value: value}, nil
}

// Public returns the key to publish.
func (k *IssuerKey) Public() *PublicKey {
	return &PublicKey{N: new(big.Int).Set(k.priv.N), E: k.priv.E, Epoch: k.epoch, Value: k.value}
}

// SignBlinded signs a blinded value. It learns nothing of the message under the blinding factor.
// The caller has been paid for one token of this key before it calls.
func (k *IssuerKey) SignBlinded(blinded []byte) ([]byte, error) {
	b := new(big.Int).SetBytes(blinded)
	if b.Sign() <= 0 || b.Cmp(k.priv.N) >= 0 {
		return nil, ErrBadBlind
	}
	s := new(big.Int).Exp(b, k.priv.D, k.priv.N)
	return s.FillBytes(make([]byte, (k.priv.N.BitLen()+7)/8)), nil
}

// fdh is the full-domain hash of a serial under one key: the digest stretched to the modulus size
// plus 128 bits, reduced mod N (the bias is 2^-128), and bound to the key's ID so a signature of one
// key's message is no other key's.
func fdh(p *PublicKey, serial []byte) *big.Int {
	need := (p.N.BitLen()+7)/8 + 16
	var buf []byte
	id := p.ID()
	for ctr := uint32(0); len(buf) < need; ctr++ {
		h := sha256.New()
		var c [4]byte
		binary.BigEndian.PutUint32(c[:], ctr)
		h.Write(c[:])
		h.Write([]byte(blindDomain + "/msg" + id))
		h.Write(serial)
		buf = h.Sum(buf)
	}
	return new(big.Int).Mod(new(big.Int).SetBytes(buf[:need]), p.N)
}

// Pending is the buyer's state between the request and the signature: the serial and the blinding
// factor. It never leaves the device.
type Pending struct {
	serial []byte
	r      *big.Int
	msg    *big.Int
}

// NewRequest starts a purchase: it draws a serial and a blinding factor and returns the blinded
// value to send to the issuer with the payment.
func NewRequest(pub *PublicKey) (*Pending, []byte, error) {
	serial := make([]byte, serialLen)
	if _, err := rand.Read(serial); err != nil {
		return nil, nil, err
	}
	return newRequestFor(pub, serial)
}

func newRequestFor(pub *PublicKey, serial []byte) (*Pending, []byte, error) {
	msg := fdh(pub, serial)
	for {
		r, err := rand.Int(rand.Reader, pub.N)
		if err != nil {
			return nil, nil, err
		}
		if r.Cmp(big.NewInt(2)) < 0 || new(big.Int).GCD(nil, nil, r, pub.N).Cmp(big.NewInt(1)) != 0 {
			continue
		}
		re := new(big.Int).Exp(r, big.NewInt(int64(pub.E)), pub.N)
		blinded := new(big.Int).Mod(new(big.Int).Mul(msg, re), pub.N)
		return &Pending{serial: serial, r: r, msg: msg}, blinded.FillBytes(make([]byte, (pub.N.BitLen()+7)/8)), nil
	}
}

// Token is a spendable bearer token: whoever holds it can spend it, once.
type Token struct {
	KeyID  string
	Serial []byte
	Sig    []byte
}

// Finalize removes the blinding factor from the issuer's answer and checks the result: an issuer
// that signed wrongly, or signed with another key, is caught here, before any money is at stake.
func (p *Pending) Finalize(pub *PublicKey, blindSig []byte) (*Token, error) {
	s := new(big.Int).SetBytes(blindSig)
	rInv := new(big.Int).ModInverse(p.r, pub.N)
	if rInv == nil {
		return nil, ErrBadBlind
	}
	sig := new(big.Int).Mod(new(big.Int).Mul(s, rInv), pub.N)
	t := &Token{KeyID: pub.ID(), Serial: p.serial, Sig: sig.FillBytes(make([]byte, (pub.N.BitLen()+7)/8))}
	if !pub.Verify(t) {
		return nil, ErrBadToken
	}
	return t, nil
}

// Verify checks a token under the key: right key, right serial length, a signature of the right
// size and in range, and sig^e = FDH(serial).
func (p *PublicKey) Verify(t *Token) bool {
	if t == nil || t.KeyID != p.ID() || len(t.Serial) != serialLen || len(t.Sig) != (p.N.BitLen()+7)/8 {
		return false
	}
	sig := new(big.Int).SetBytes(t.Sig)
	if sig.Sign() <= 0 || sig.Cmp(p.N) >= 0 {
		return false
	}
	got := new(big.Int).Exp(sig, big.NewInt(int64(p.E)), p.N)
	return got.Cmp(fdh(p, t.Serial)) == 0
}

// SpentSet is the issuer's memory of serials. A serial is reserved before the work it pays for,
// committed when the work is done, and released if the work failed: a token is never lost to a fault
// and never used twice, including by two requests at once.
type SpentSet struct {
	mu      sync.Mutex
	pending map[string]bool
	spent   map[string]bool
}

// NewSpentSet returns an empty set.
func NewSpentSet() *SpentSet {
	return &SpentSet{pending: map[string]bool{}, spent: map[string]bool{}}
}

func spentKey(t *Token) string { return t.KeyID + "/" + hex.EncodeToString(t.Serial) }

// Reserve takes a verified token for one use. It fails with ErrSpent when the serial is committed or
// reserved by another request. The caller verifies the token under its key first.
func (s *SpentSet) Reserve(t *Token) error {
	k := spentKey(t)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spent[k] || s.pending[k] {
		return ErrSpent
	}
	s.pending[k] = true
	return nil
}

// Commit makes a reservation final.
func (s *SpentSet) Commit(t *Token) {
	k := spentKey(t)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, k)
	s.spent[k] = true
}

// Release gives a reservation back, for work that failed before it served anything.
func (s *SpentSet) Release(t *Token) {
	k := spentKey(t)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, k)
}

// Len is the number of committed serials: the memory an epoch costs the issuer.
func (s *SpentSet) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.spent)
}

// String names a token for a message: the key and a prefix of the serial, never the signature.
func (t *Token) String() string {
	return fmt.Sprintf("token %s/%x", t.KeyID, t.Serial[:4])
}
