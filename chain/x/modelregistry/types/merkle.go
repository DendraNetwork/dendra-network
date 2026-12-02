package types

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// WeightsChunkBytes is the size of one chunk of the weights tree: one mebibyte. The last chunk of a file
// is shorter when the size is not a multiple of it.
const WeightsChunkBytes = 1 << 20

// Domain bytes of the tree: a leaf hash and a node hash never share an input, so a node cannot be passed
// off as a chunk.
const (
	merkleLeafPrefix byte = 0x00
	merkleNodePrefix byte = 0x01
)

// WeightsMerkleRoot is the merkle root of a weights or adapter file, the value `Artifact.merkle_root`
// commits to. It is the one reference of the construction for the chain, the kit that checks a download
// and the trace audit (H7) that proves one chunk against the chain: nothing else may build this tree.
//
// The file is cut into chunks of WeightsChunkBytes, the last one shorter. A leaf is
// sha256(0x00 || chunk) and a node is sha256(0x01 || left || right). A level with an odd count promotes
// its last node unchanged to the next level: it is never paired with a copy of itself, which closes the
// known collision of the trees that duplicate it (a file and the same file with its last chunk repeated
// would share a root). The root is 64 lowercase hex digits. An empty reader has no root, and a read error
// is returned as is.
//
// The chain never holds the file, so it checks only the form of the root (`Artifact.ValidateBasic`).
func WeightsMerkleRoot(r io.Reader) (string, error) {
	var level [][sha256.Size]byte
	buf := make([]byte, WeightsChunkBytes)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			h := sha256.New()
			h.Write([]byte{merkleLeafPrefix})
			h.Write(buf[:n])
			var leaf [sha256.Size]byte
			copy(leaf[:], h.Sum(nil))
			level = append(level, leaf)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("weights merkle root: read: %w", err)
		}
	}
	if len(level) == 0 {
		return "", errors.New("weights merkle root: the file is empty, there is nothing to commit to")
	}
	for len(level) > 1 {
		next := make([][sha256.Size]byte, 0, (len(level)+1)/2)
		for i := 0; i+1 < len(level); i += 2 {
			h := sha256.New()
			h.Write([]byte{merkleNodePrefix})
			h.Write(level[i][:])
			h.Write(level[i+1][:])
			var node [sha256.Size]byte
			copy(node[:], h.Sum(nil))
			next = append(next, node)
		}
		if len(level)%2 == 1 {
			next = append(next, level[len(level)-1])
		}
		level = next
	}
	return hex.EncodeToString(level[0][:]), nil
}
