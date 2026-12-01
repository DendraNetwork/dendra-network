package main

// The canonical message of a signed relay write: the exact bytes a signature covers.
//
// message = LP(domain) || LP(kind) || LP(key) || LP(miner_id) || sha256(body)[32] || U64(height)
//
// Length prefixes (U32BE) make the encoding injective: kind "a|b" over key "c" and kind "a" over
// key "b|c" produce different messages, so no pair of writes can share a signature. The domain
// carries the version, so a change of form invalidates every old signature. The height sits inside
// the signed bytes, which bounds a captured message to its block.

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// domain is the versioned domain of relay writes. It is the first field of every message.
var domain = []byte("dendra/relay-write/v1")

// maxField caps every variable-width field, so a multi-megabyte key cannot be parsed before any
// signature check is paid for.
const maxField = 65535

// lengthPrefix returns the U32BE-prefixed form of x, refusing a field past the cap.
func lengthPrefix(x []byte) ([]byte, error) {
	if len(x) > maxField {
		return nil, fmt.Errorf("field of %d bytes exceeds the cap of %d", len(x), maxField)
	}
	out := make([]byte, 4+len(x))
	binary.BigEndian.PutUint32(out, uint32(len(x)))
	copy(out[4:], x)
	return out, nil
}

// canonicalMessage builds the exact message the signature covers. The body enters as its sha256
// digest, a fixed 32-byte field, so the message size never follows the payload size.
func canonicalMessage(kind, key string, body []byte, minerID string, height uint64) ([]byte, error) {
	var out []byte
	for _, field := range [][]byte{domain, []byte(kind), []byte(key), []byte(minerID)} {
		lp, err := lengthPrefix(field)
		if err != nil {
			return nil, err
		}
		out = append(out, lp...)
	}
	sum := sha256.Sum256(body)
	out = append(out, sum[:]...)
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], height)
	return append(out, h[:]...), nil
}

// messageDigest is the sha256 of the canonical message. It is what a seen-before set keys on: a
// replay reproduces the exact digest, with no clock involved.
func messageDigest(kind, key string, body []byte, minerID string, height uint64) ([]byte, []byte, error) {
	message, err := canonicalMessage(kind, key, body, minerID, height)
	if err != nil {
		return nil, nil, err
	}
	d := sha256.Sum256(message)
	return message, d[:], nil
}

// decodeMessage reads a canonical message back into its fields. The round trip is the proof of
// injectivity: two distinct inputs cannot both be reconstructed from one output.
func decodeMessage(message []byte) (dom, kind, key, minerID, bodyDigest []byte, height uint64, err error) {
	i := 0
	readLP := func() ([]byte, error) {
		if i+4 > len(message) {
			return nil, fmt.Errorf("truncated message (length prefix)")
		}
		n := binary.BigEndian.Uint32(message[i:])
		i += 4
		if i+int(n) > len(message) {
			return nil, fmt.Errorf("truncated message (a field of %d bytes was announced)", n)
		}
		out := message[i : i+int(n)]
		i += int(n)
		return out, nil
	}
	if dom, err = readLP(); err != nil {
		return
	}
	if kind, err = readLP(); err != nil {
		return
	}
	if key, err = readLP(); err != nil {
		return
	}
	if minerID, err = readLP(); err != nil {
		return
	}
	if i+32+8 != len(message) {
		err = fmt.Errorf("unexpected message tail (%d bytes, 40 expected)", len(message)-i)
		return
	}
	bodyDigest = message[i : i+32]
	height = binary.BigEndian.Uint64(message[i+32 : i+40])
	return
}

// messageHeight re-reads the height from the signed bytes. The replay high-water anchors on what
// the signature covers, so the value is read back from the message and never taken from a caller.
func messageHeight(message []byte) (uint64, error) {
	_, _, _, _, _, h, err := decodeMessage(message)
	return h, err
}
