package pseudonym

import (
	"encoding/binary"
	"errors"
	"math"
)

// Fixed-step padding of what is sealed: the length of a ciphertext is the length of its prompt plus
// 16 bytes, so a relay operator or a network observer reads the size of every prompt and answer.
// Padding the plaintext to a fixed ladder of sizes before sealing makes the ciphertext length name
// a step, not a length.
//
// A padded plaintext is a frame:
//
//	0xD7 0x01 | payload length, 4 bytes big endian | payload | zeros up to the step
//
// 0xD7 0x01 is not valid UTF-8, so no prompt and no answer (both are text) can start with it: a
// reader that finds it knows the frame is padded, and a reader that does not find it holds an
// unpadded legacy plaintext, returned as it is. A new reader therefore opens both, and the writer
// can be switched on once the readers are known to strip.

// frameMagic opens a padded frame.
var frameMagic = [2]byte{0xD7, 0x01}

// HeaderLen is the size of the frame header.
const HeaderLen = 2 + 4

// MinStep is the smallest step and MaxStep the end of the powers of two; above it the step is a
// multiple of MaxStep.
const (
	MinStep = 1 << 10
	MaxStep = 1 << 20
)

// ErrBadFrame is a frame that opens with the magic but is not well formed.
var ErrBadFrame = errors.New("pseudonym: malformed padded frame")

// Step returns the smallest size of the ladder that holds n bytes: 1 KiB, 2 KiB, 4 KiB ... 1 MiB,
// then whole MiB. The ladder is fixed and public; it never depends on a key or on the traffic.
func Step(n int) int {
	if n <= MinStep {
		return MinStep
	}
	if n <= MaxStep {
		s := MinStep
		for s < n {
			s <<= 1
		}
		return s
	}
	return (n + MaxStep - 1) / MaxStep * MaxStep
}

// ErrTooLarge is a payload whose length the four bytes of the header cannot name.
var ErrTooLarge = errors.New("pseudonym: payload too large for a padded frame")

// frameLength is the header's length field for a payload of n bytes, refused when four bytes cannot hold it.
func frameLength(n int64) (uint32, error) {
	if n < 0 || n > math.MaxUint32 {
		return 0, ErrTooLarge
	}
	return uint32(n), nil
}

// Pad returns the frame of a payload, of exactly Step(len(payload)+HeaderLen) bytes.
func Pad(payload []byte) ([]byte, error) {
	n, err := frameLength(int64(len(payload)))
	if err != nil {
		return nil, err
	}
	out := make([]byte, Step(len(payload)+HeaderLen))
	out[0], out[1] = frameMagic[0], frameMagic[1]
	binary.BigEndian.PutUint32(out[2:HeaderLen], n)
	copy(out[HeaderLen:], payload)
	return out, nil
}

// Unpad returns the payload of a frame. A plaintext that does not open with the magic is a legacy
// unpadded one and comes back unchanged. A frame whose length field overruns it, whose size is not
// a step of the ladder, or whose padding holds a non-zero byte is refused: the padding carries
// nothing, so a byte there is a second channel.
func Unpad(frame []byte) ([]byte, error) {
	if len(frame) < 2 || frame[0] != frameMagic[0] || frame[1] != frameMagic[1] {
		return frame, nil
	}
	if len(frame) < HeaderLen {
		return nil, ErrBadFrame
	}
	n := int64(binary.BigEndian.Uint32(frame[2:HeaderLen]))
	if n > int64(len(frame)-HeaderLen) || len(frame) != Step(len(frame)) {
		return nil, ErrBadFrame
	}
	for _, b := range frame[HeaderLen+int(n):] {
		if b != 0 {
			return nil, ErrBadFrame
		}
	}
	return frame[HeaderLen : HeaderLen+int(n)], nil
}
