package types_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// chunkPattern is the content of the fixed vectors: byte i is i % 251, so no two neighbouring chunks are
// equal and a swapped or duplicated chunk changes the tree.
func chunkPattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// leaf and node are the two hashes of the tree, written here again rather than read from the code, so
// each expected root below is composed by hand for its shape.
func leaf(chunk []byte) []byte {
	s := sha256.Sum256(append([]byte{0x00}, chunk...))
	return s[:]
}

func node(left, right []byte) []byte {
	buf := append([]byte{0x01}, left...)
	s := sha256.Sum256(append(buf, right...))
	return s[:]
}

func rootOf(t *testing.T, data []byte) string {
	t.Helper()
	got, err := types.WeightsMerkleRoot(bytes.NewReader(data))
	require.NoError(t, err)
	return got
}

// The fixed vectors: each expected root is composed by hand for the shape of its input, and pinned in
// hex as computed by a separate implementation of the same rules (Python, hashlib), so the kit and the
// trace audit (H7) have numbers to match.
func TestWeightsMerkleRootFixedVectors(t *testing.T) {
	const mib = types.WeightsChunkBytes
	require.Equal(t, 1<<20, mib, "the chunk is one mebibyte")

	cases := []struct {
		name   string
		size   int
		shape  func(d []byte) []byte
		pinned string
	}{
		{"one short chunk", 1000, func(d []byte) []byte { return leaf(d) },
			"34b0b8f3b21fde0beb7b6fe915cd36fd1c5eab1526f0dbdadaf6c3ba077e9458"},
		{"exactly one chunk", mib, func(d []byte) []byte { return leaf(d) },
			"f4e53704c07aef05b5b12a89d6c1e54292fa7d9d8c3ee431c40b6f6ef6d19280"},
		{"one chunk and one byte", mib + 1, func(d []byte) []byte { return node(leaf(d[:mib]), leaf(d[mib:])) },
			"c782cd77b0f9139f9d7fab306f384a6cab7f6c65426252d0f67ef5aadffcc3f3"},
		{"three chunks, the odd one promoted", 2*mib + 5, func(d []byte) []byte {
			return node(node(leaf(d[:mib]), leaf(d[mib:2*mib])), leaf(d[2*mib:]))
		}, "69017930f60e393d7e6f3e37f7634777e1d50d0eddba8f8777bb2d11f0e5a44e"},
		{"five chunks, promoted over two levels", 4*mib + 1, func(d []byte) []byte {
			n01 := node(leaf(d[:mib]), leaf(d[mib:2*mib]))
			n23 := node(leaf(d[2*mib:3*mib]), leaf(d[3*mib:4*mib]))
			return node(node(n01, n23), leaf(d[4*mib:]))
		}, "422d0e82b1b4d0e0646d22d60376dfd0a495add9a4160e90fb3607320261a3bc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := chunkPattern(tc.size)
			got := rootOf(t, data)
			require.Equal(t, hex.EncodeToString(tc.shape(data)), got, "the root composed by hand for this shape")
			require.Equal(t, tc.pinned, got, "the root computed by the separate implementation")
			require.Regexp(t, `^[0-9a-f]{64}$`, got, "64 lowercase hex digits")
		})
	}
}

// An odd node is promoted, never paired with a copy of itself: three chunks and the same three chunks
// with the last one repeated (the known collision of trees that duplicate) give two roots.
func TestWeightsMerkleRootNeverDuplicatesTheOddNode(t *testing.T) {
	const mib = types.WeightsChunkBytes
	three := chunkPattern(3 * mib)
	l0, l1, l2 := leaf(three[:mib]), leaf(three[mib:2*mib]), leaf(three[2*mib:])
	got := rootOf(t, three)
	require.NotEqual(t, hex.EncodeToString(node(node(l0, l1), node(l2, l2))), got, "the odd leaf is not paired with itself")

	four := append(append([]byte(nil), three...), three[2*mib:]...)
	require.NotEqual(t, got, rootOf(t, four), "a repeated last chunk is another file, with another root")
}

// One byte changed anywhere gives another root, and the root does not depend on how the reader cuts its
// reads.
func TestWeightsMerkleRootFollowsEveryByte(t *testing.T) {
	const mib = types.WeightsChunkBytes
	data := chunkPattern(2*mib + 5)
	ref := rootOf(t, data)
	for _, at := range []int{0, mib - 1, mib, 2*mib + 4} {
		other := append([]byte(nil), data...)
		other[at] ^= 0x01
		require.NotEqual(t, ref, rootOf(t, other), "byte %d changed", at)
	}
	require.NotEqual(t, ref, rootOf(t, data[:len(data)-1]), "one byte shorter")

	for name, r := range map[string]io.Reader{
		"one byte per read":  iotest.OneByteReader(bytes.NewReader(data)),
		"half of each read":  iotest.HalfReader(bytes.NewReader(data)),
		"error with the end": iotest.DataErrReader(bytes.NewReader(data)),
	} {
		got, err := types.WeightsMerkleRoot(r)
		require.NoError(t, err, name)
		require.Equal(t, ref, got, name)
	}
}

// Nothing to commit to is refused, and a read error is never a root.
func TestWeightsMerkleRootRefusesEmptyAndBrokenReaders(t *testing.T) {
	_, err := types.WeightsMerkleRoot(bytes.NewReader(nil))
	require.ErrorContains(t, err, "empty")

	broken := errors.New("disk read failed")
	_, err = types.WeightsMerkleRoot(io.MultiReader(bytes.NewReader(chunkPattern(10)), iotest.ErrReader(broken)))
	require.ErrorIs(t, err, broken)
	_, err = types.WeightsMerkleRoot(iotest.ErrReader(broken))
	require.ErrorIs(t, err, broken)
}
