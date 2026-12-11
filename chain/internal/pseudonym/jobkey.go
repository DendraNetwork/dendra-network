package pseudonym

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
)

// One key per job. A device that signs every job with one account lets the chain, the miners and
// anyone who reads blocks tell that the jobs are the same user's. Here the device keeps one master
// seed and derives, for job number n, a secret that no one without the seed can tie to job n+1.
//
// The derivation is HKDF-SHA256 (RFC 5869) with the salt "dendra/jobkey/v1", the seed as input key
// material and, as info, the job number (8 bytes big endian) and a retry counter (1 byte). The
// output is read as a secp256k1 scalar (the curve of the chain accounts) and retried with the next
// counter until it lies in [1, n-1]; the counter is almost always 0.
//
// What this does not hide, and the client must say so. The job's address needs a balance, and the
// transfer that funds it is a link on the chain: if one account funds job addresses 1 to 50, the
// graph says they belong together, whatever the keys look like. The keys are unlinkable; the
// funding is not, until the funding is itself unlinkable (blind tokens, see blind.go, or a shielded
// pool). The IP address of the connection is a second link, and the gateway sees it unless the
// client connects through SOCKS5 or Tor (see socks5.go).

const jobKeySalt = "dendra/jobkey/v1"

// MasterLen is the shortest master seed accepted, in bytes.
const MasterLen = 32

// secp256k1N is the order of the secp256k1 group.
var secp256k1N, _ = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)

// ErrShortMaster is a master seed under MasterLen bytes.
var ErrShortMaster = errors.New("pseudonym: master seed shorter than 32 bytes")

// DeriveJobSecret returns the 32-byte secp256k1 secret of job number index under the master seed.
// The same seed and index always give the same secret, so a device that lost its state can find
// its job keys again by walking the indexes.
func DeriveJobSecret(master []byte, index uint64) ([]byte, error) {
	if len(master) < MasterLen {
		return nil, ErrShortMaster
	}
	extract := hmac.New(sha256.New, []byte(jobKeySalt))
	extract.Write(master)
	return deriveWith(extract.Sum(nil), index, validScalar)
}

// validScalar is true for a value in [1, n-1], the range of a secp256k1 secret.
func validScalar(b []byte) bool {
	k := new(big.Int).SetBytes(b)
	return k.Sign() > 0 && k.Cmp(secp256k1N) < 0
}

// deriveWith expands the pseudo-random key for one job and keeps the first block that accept takes.
func deriveWith(prk []byte, index uint64, accept func([]byte) bool) ([]byte, error) {
	for counter := 0; counter < 256; counter++ {
		var info [9]byte
		binary.BigEndian.PutUint64(info[:8], index)
		info[8] = byte(counter)
		mac := hmac.New(sha256.New, prk)
		mac.Write(info[:])
		mac.Write([]byte{1}) // HKDF-Expand block 1: 32 bytes are all that is needed
		if out := mac.Sum(nil); accept(out) {
			return out, nil
		}
	}
	return nil, errors.New("pseudonym: no valid scalar in 256 tries") // probability 2^-32768
}
