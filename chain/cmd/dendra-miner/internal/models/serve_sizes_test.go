package models

import (
	"io/fs"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// statOf is a stat that reports the size it is given, as a file system in error could.
type statOf int64

func (s statOf) Name() string       { return "sha256-x" }
func (s statOf) Size() int64        { return int64(s) }
func (s statOf) Mode() fs.FileMode  { return 0 }
func (s statOf) ModTime() time.Time { return time.Unix(1, 0) }
func (s statOf) IsDir() bool        { return false }
func (s statOf) Sys() any           { return nil }

// A size that reads negative is never converted with its sign: it is not read, and the gate measures nothing on
// it (a converted -1 would be a file of 18446744073709551615 bytes).
func TestASizeThatReadsNegativeIsNotRead(t *testing.T) {
	if n, ok := fileSize(statOf(-1)); ok || n != 0 {
		t.Fatalf("a size of -1 read as %d (%v)", n, ok)
	}
	if n, ok := fileSize(statOf(0)); !ok || n != 0 {
		t.Fatalf("a size of 0 read as %d (%v)", n, ok)
	}
	if n, ok := fileSize(statOf(math.MaxInt64)); !ok || n != math.MaxInt64 {
		t.Fatalf("the largest size read as %d (%v)", n, ok)
	}
	g := &Gate{}
	if _, err := g.factsOf("/nowhere/sha256-x", statOf(-1)); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("a negative size was measured: %v", err)
	}
}

// A field of 32 bits takes math.MaxUint32 and refuses one more, never truncated to 0.
func TestAFieldOf32BitsIsNeverTruncated(t *testing.T) {
	read := func(v string) (uint32, bool) {
		d, err := wire.Parse([]byte(`{"parallel_slots":` + v + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return uint32Of(d, "parallel_slots", "parallelSlots")
	}
	if n, ok := read(`"4294967295"`); !ok || n != math.MaxUint32 {
		t.Fatalf("math.MaxUint32 read as %d (%v)", n, ok)
	}
	if n, ok := read(`"4294967296"`); ok || n != 0 {
		t.Fatalf("2^32 read as %d (%v)", n, ok)
	}
	if n, ok := read(`4`); !ok || n != 4 {
		t.Fatalf("4 read as %d (%v)", n, ok)
	}
}
