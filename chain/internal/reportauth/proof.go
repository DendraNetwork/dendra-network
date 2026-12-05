package reportauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// The proof of a signed report, the same one the relay and the capacity registry read: an amino document under a
// chain id no chain accepts, whose memo is the digest of a canonical message. services/modea/relay_canon.py
// and relay_carrier.py hold the form; dendra_hwreg_equiv_test.sh compares the two in both directions.
const (
	relayDomain    = "dendra/relay-write/v1"
	carrierChainID = "dendra/relay-write/v1"
	addressPrefix  = "dendra"
	pubKeyLen      = 33
	signatureLen   = 64

	hdrMiner  = "X-Dendra-Miner"
	hdrHeight = "X-Dendra-Height"
	hdrPubkey = "X-Dendra-Pubkey"
	hdrSig    = "X-Dendra-Sig"
	hdrAcct   = "X-Dendra-Acct"
	hdrSeq    = "X-Dendra-Seq"
)

var (
	reDigits  = regexp.MustCompile(`^[0-9]{1,20}$`)
	reAddress = regexp.MustCompile(`^[a-z0-9]+1[a-z0-9]+$`)
	reMinerID = regexp.MustCompile(`^dm1[a-z0-9]{6,58}$`)
)

// CanonicalMessage is the exact message the signature covers:
// LP(domain) | LP(kind) | LP(key) | LP(miner id) | sha256(body) | U64BE(height).
func CanonicalMessage(kind, key string, body []byte, minerID string, height uint64) []byte {
	lp := func(s string) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(s)))
		return append(out, s...)
	}
	digest := sha256.Sum256(body)
	out := lp(relayDomain)
	out = append(out, lp(kind)...)
	out = append(out, lp(key)...)
	out = append(out, lp(minerID)...)
	out = append(out, digest[:]...)
	return binary.BigEndian.AppendUint64(out, height)
}

// AminoDocument rebuilds, byte for byte, what dendrad tx sign --sign-mode amino-json signed: a self-transfer of one
// udndr. The address, the numbers and the memo are checked first because they are written into JSON unescaped.
func AminoDocument(note, address, account, sequence string) ([]byte, bool) {
	if !reAddress.MatchString(address) || !reDigits.MatchString(account) || !reDigits.MatchString(sequence) {
		return nil, false
	}
	if strings.ContainsAny(note, "\"\\") {
		return nil, false
	}
	return []byte(fmt.Sprintf(`{"account_number":"%s","chain_id":"%s","fee":{"amount":[],"gas":"200000"},"memo":"%s",`+
		`"msgs":[{"type":"cosmos-sdk/MsgSend","value":{"amount":[{"amount":"1","denom":"udndr"}],`+
		`"from_address":"%s","to_address":"%s"}}],"sequence":"%s"}`,
		account, carrierChainID, note, address, address, sequence)), true
}

func ReportDocumentKeyed(kind, key, minerID string, body []byte, height uint64, address, account, sequence string) ([]byte, bool) {
	digest := sha256.Sum256(CanonicalMessage(kind, key, body, minerID, height))
	return AminoDocument(hex.EncodeToString(digest[:]), address, account, sequence)
}

// ReportDocument is the document of one report: the key of the canonical message is the miner id, as in a capacity report.
func ReportDocument(kind, minerID string, body []byte, height uint64, address, account, sequence string) ([]byte, bool) {
	return ReportDocumentKeyed(kind, minerID, minerID, body, height, address, account, sequence)
}

// VerifyDocument uses the chain's own secp256k1 verifier, which refuses the malleable high-S form. It never panics:
// everything it reads comes from a request whose sender is not yet known.
func VerifyDocument(pub, doc, sig []byte) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if len(pub) != pubKeyLen || len(sig) != signatureLen {
		return false
	}
	key := secp256k1.PubKey{Key: pub}
	return key.VerifySignature(doc, sig)
}

// AddressOf derives the address from the key; a value that can be recomputed is never taken from the sender.
func AddressOf(pub []byte) (string, error) {
	if len(pub) != pubKeyLen {
		return "", fmt.Errorf("public key of %d bytes", len(pub))
	}
	key := secp256k1.PubKey{Key: pub}
	return bech32.ConvertAndEncode(addressPrefix, key.Address())
}

type SignedHeaders struct {
	Miner         string
	Height, Order uint64
	Pub, Sig      []byte
	Account, Seq  string
}

func HasSignatureHeader(h http.Header) bool {
	for _, k := range []string{hdrMiner, hdrHeight, hdrPubkey, hdrSig, hdrAcct, hdrSeq} {
		if strings.TrimSpace(h.Get(k)) != "" {
			return true
		}
	}
	return false
}

// ReadSigned reads the six headers; one missing or of the wrong form is no proof.
func ReadSigned(h http.Header) (SignedHeaders, bool) {
	var s SignedHeaders
	s.Miner = strings.TrimSpace(h.Get(hdrMiner))
	s.Account = strings.TrimSpace(h.Get(hdrAcct))
	s.Seq = strings.TrimSpace(h.Get(hdrSeq))
	if !reMinerID.MatchString(s.Miner) || !reDigits.MatchString(s.Account) || !reDigits.MatchString(s.Seq) {
		return s, false
	}
	var err error
	if s.Height, err = strconv.ParseUint(strings.TrimSpace(h.Get(hdrHeight)), 10, 64); err != nil {
		return s, false
	}
	if s.Order, err = strconv.ParseUint(s.Seq, 10, 64); err != nil {
		return s, false
	}
	if s.Pub, err = base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(h.Get(hdrPubkey))); err != nil {
		return s, false
	}
	if s.Sig, err = base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(h.Get(hdrSig))); err != nil {
		return s, false
	}
	return s, len(s.Pub) == pubKeyLen && len(s.Sig) == signatureLen
}

// ProvenAddress returns the address that signed this body under this kind, or false.
func ProvenAddress(kind string, s SignedHeaders, body []byte) (string, bool) {
	address, err := AddressOf(s.Pub)
	if err != nil {
		return "", false
	}
	doc, ok := ReportDocument(kind, s.Miner, body, s.Height, address, s.Account, s.Seq)
	if !ok || !VerifyDocument(s.Pub, doc, s.Sig) {
		return "", false
	}
	return address, true
}
