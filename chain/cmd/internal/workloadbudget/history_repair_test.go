package workloadbudget

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// refused reads a total that must be refused because a higher one was proved.
func (x *signerIndex) refused(reader *Reader) error {
	x.t.Helper()
	h, err := x.read(reader, "")
	if err == nil || !strings.Contains(err.Error(), "went backwards") || h.Total != 0 {
		x.t.Fatalf("total %d, error %v", h.Total, err)
	}
	return err
}

// Blocks can pass between a read and the comparison it starts. The file written at the end is
// still one that a restart resumes from, and its total still cannot go down.
func TestHistoryFileAfterAComparison(t *testing.T) {
	compared := func() (*signerIndex, *Reader, string) {
		x := newSignerIndex(t, 30000, 40)
		path := filepath.Join(t.TempDir(), "history.jsonl")
		reader := keptReader(t, path)
		reader.pause = time.Microsecond
		x.mustRead(reader, "")
		x.advance(30000+blocksPerDay, 40)
		x.mustRead(reader, "")
		return x, reader, path
	}
	check := func(x *signerIndex, reader *Reader) {
		x.advance(x.head+1, 40)
		reader.CheckDaily(t.Context(), x.get)
		waitCheck(t, reader)
	}

	x, reader, path := compared()
	check(x, reader)
	if !reader.prefix.checked.After(blockTime(30000)) {
		t.Fatal("the comparison did not count")
	}
	reader = restart(t, reader, path)
	x.mustRead(reader, "")
	if x.searches > 2 { // The last receipt and the new block.
		t.Fatalf("%d searches after a comparison and a restart", x.searches)
	}

	x, reader, path = compared()
	check(x, reader)
	x.debits = map[int]int64{len(x.blocks) - 1: 1}
	x.refused(restart(t, reader, path))

	// The comparison finds a difference, then the next read asks a node one block behind.
	x, reader, path = compared()
	x.debits = map[int]int64{17: 4}
	check(x, reader)
	x.head--
	x.mustRead(reader, "")
	x.mustRead(restart(t, reader, path), "")
	if x.searches > 1 {
		t.Fatalf("%d searches after a difference and a restart", x.searches)
	}
}

// New receipts do not replace the comparison of the last one of the file.
func TestHistoryLastReceiptChangedBeforeNewOnes(t *testing.T) {
	for name, debit := range map[string]int64{"higher": 5, "lower": 1} {
		t.Run(name, func(t *testing.T) {
			x := newSignerIndex(t, 30000, 40)
			path := filepath.Join(t.TempDir(), "history.jsonl")
			reader := keptReader(t, path)
			x.mustRead(reader, "")
			x.debits = map[int]int64{len(x.blocks) - 1: debit}
			x.advance(x.head+400, 40)
			reader = restart(t, reader, path)
			if debit > 2 {
				x.mustRead(reader, "")
				return
			}
			x.refused(reader)
		})
	}
}

// A doubt that cannot be written is not forgotten by the next process either.
func TestHistoryUnwrittenDoubtOutlivesARestart(t *testing.T) {
	for name, tc := range map[string]struct {
		debit   int64
		blocked bool // The disk is still full at the first restart.
	}{"higher": {700, false}, "higher, twice": {700, true}, "lower": {1, false}, "lower, twice": {1, true}} {
		t.Run(name, func(t *testing.T) {
			x := newSignerIndex(t, 30000, 40)
			path := filepath.Join(t.TempDir(), "history.jsonl")
			reader := keptReader(t, path)
			x.mustRead(reader, "")
			x.debits = map[int]int64{9: tc.debit}
			if err := os.Mkdir(path+".new", 0700); err != nil {
				t.Fatal(err)
			}
			unanswered := func() {
				t.Helper()
				if h, err := x.read(reader, "job-9"); err == nil {
					t.Fatalf("total %d while the doubt is not on disk", h.Total)
				}
			}
			unanswered()
			unanswered()
			if tc.blocked {
				reader = restart(t, reader, path)
				unanswered()
			}
			if err := os.Remove(path + ".new"); err != nil {
				t.Fatal(err)
			}
			reader = restart(t, reader, path)
			if tc.debit > 2 {
				x.mustRead(reader, "")
			} else {
				x.refused(reader)
			}
			if _, err := os.Lstat(path + doubtSuffix); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the file set aside is still there: %v", err)
			}
			reader = restart(t, reader, path)
			if tc.debit > 2 {
				x.mustRead(reader, "")
			} else {
				x.refused(reader)
			}
			if x.searches > 1 {
				t.Fatalf("%d searches: the doubt was not replaced by the total read after it", x.searches)
			}
		})
	}
}

// A refused total is read again from the first block some time later: repairing the node is enough.
func TestHistoryRefusalEndsWhenTheNodeIsRepaired(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	x.debits = map[int]int64{9: 1}
	if _, err := x.read(reader, "job-9"); err == nil {
		t.Fatal("accepted a changed receipt")
	}
	err := x.refused(reader)
	whole := x.searches
	for _, want := range []string{"1499 udndr", "after 1500", "stop this service, remove " + path} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}

	quick := func() { // Until then a read or a restart costs the node next to nothing.
		t.Helper()
		x.refused(reader)
		if x.searches > 1 {
			t.Fatalf("%d searches before the time to read again", x.searches)
		}
		if wait := time.Until(reader.floor.Retry); wait <= 0 || wait > floorRetry {
			t.Fatalf("the next complete read is in %v", wait)
		}
	}
	quick()
	set := reader.floor.Retry
	reader = restart(t, reader, path)
	quick()
	if !reader.floor.Retry.Equal(set) {
		t.Fatalf("a restart moved the next complete read from %v to %v", set, reader.floor.Retry)
	}

	reader.floor.Retry = time.Now().Add(-time.Second)
	x.refused(reader)
	if x.searches < whole {
		t.Fatalf("%d searches, a complete read takes %d", x.searches, whole)
	}
	quick()

	x.debits = nil
	quick()
	for name, at := range map[string]time.Duration{"in the same process": -time.Second, "after the clock moved back": 24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			copied, raw := filepath.Join(t.TempDir(), "history.jsonl"), []byte(nil)
			if raw, err = os.ReadFile(path); err == nil {
				err = os.WriteFile(copied, raw, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			other := keptReader(t, copied)
			x.refused(other)
			other.floor.Retry = time.Now().Add(at)
			x.mustRead(other, "")
			x.mustRead(restart(t, other, copied), "")
			if x.searches > 1 {
				t.Fatalf("%d searches after the end of a refusal", x.searches)
			}
		})
	}
	reader.floor.Retry = time.Now().Add(-time.Second) // The time passes while the service is stopped.
	if err := reader.save(); err != nil {
		t.Fatal(err)
	}
	x.mustRead(restart(t, reader, path), "")
}

func TestHistoryRefusalsNameTheValuesAndTheFile(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	says := func(err error, wants ...string) {
		t.Helper()
		if err == nil {
			t.Fatal("not refused")
		}
		for _, want := range wants {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal does not say %q: %v", want, err)
			}
		}
	}
	behind := &signerIndex{t: t, head: 29000, blocks: x.blocks[:725]}
	_, err := behind.read(reader, "")
	says(err, "precedes a verified page", "block 29000 of 2026-12-02T16:16:40Z with 725", "750 up to block 30000 of 2026-12-02T17:40:00Z", "wait for the node", path)
	_, err = behind.read(new(Reader), "")
	if err != nil {
		t.Fatal(err)
	}

	x.debits = map[int]int64{9: 7}
	if err := os.Mkdir(path+".new", 0700); err != nil {
		t.Fatal(err)
	}
	_, _ = x.read(reader, "job-9")
	_, err = x.read(reader, "")
	says(err, "cannot record a doubt", path, "free its disk")
}

// One lost request in a hundred does not send the comparison back to the first receipt.
func TestHistoryComparisonRepeatsALostRequest(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	reader := new(Reader)
	reader.pause = time.Microsecond
	x.mustRead(reader, "")
	x.advance(30000+blocksPerDay, 40)
	x.mustRead(reader, "")
	var asked atomic.Int64
	lossy := func(ctx context.Context, path string, height int64, out any) error {
		if asked.Add(1)%100 == 1 { // The first one too, for the head of the chain.
			return errors.New("one lost request")
		}
		return x.get(ctx, path, height, out)
	}
	reader.CheckDaily(t.Context(), lossy)
	waitCheck(t, reader)
	if !reader.prefix.checked.After(blockTime(30000)) || asked.Load() < int64(len(x.blocks)) {
		t.Fatalf("the comparison of %d receipts ended after %d requests", len(x.blocks), asked.Load())
	}
}

// A write that fails leaves no part of a file behind, and is tried again soon.
func TestHistoryFailedWriteIsTriedAgain(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	if err := os.Symlink("/dev/full", path+".new"); err != nil { // No space left on the device.
		t.Fatal(err)
	}
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	for _, name := range []string{path, path + ".new"} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s after a failed write: %v", name, err)
		}
	}
	x.mustRead(reader, "")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("written again at once: %v", err)
	}
	if wait := time.Until(reader.nextSave); wait <= 0 || wait > saveRetry {
		t.Fatalf("the next write is in %v", wait)
	}
	reader.nextSave = time.Now()
	x.mustRead(reader, "")
	x.mustRead(restart(t, reader, path), "")
	if x.searches > 1 {
		t.Fatalf("%d searches after the second write", x.searches)
	}

	// The date of a comparison is tried again too, without a new receipt.
	path = filepath.Join(t.TempDir(), "history.jsonl")
	reader = keptReader(t, path)
	reader.pause = time.Microsecond
	x.mustRead(reader, "")
	x.advance(x.head+blocksPerDay, 40)
	x.mustRead(reader, "")
	if err := os.Symlink("/dev/full", path+".new"); err != nil {
		t.Fatal(err)
	}
	reader.CheckDaily(t.Context(), x.get)
	waitCheck(t, reader)
	reader.nextSave = time.Now()
	x.mustRead(reader, "")
	if p, _, err := readCheckpoint(path); err != nil || !p.checked.Equal(reader.prefix.checked) {
		t.Fatalf("the file dates the comparison %v, the reader %v: %v", p.checked, reader.prefix.checked, err)
	}
}

// The index of the hashes holds a part of each: two that end alike are still two receipts.
func TestHistoryHashesThatEndAlike(t *testing.T) {
	p := historyPrefix{days: map[string]int64{}, seen: map[[8]byte]bool{}}
	one, two := digest{0: 1, 31: 9}, digest{0: 2, 31: 9}
	if err := p.add(entry{Hash: one, Height: 1, Day: "2026-12-01", Debit: 2}); err != nil {
		t.Fatal(err)
	}
	if !p.has(one) || p.has(two) {
		t.Fatal("a hash was taken for another one")
	}
	if err := p.add(entry{Hash: two, Height: 2, Day: "2026-12-01", Debit: 2}); err != nil {
		t.Fatal(err)
	}
	if err := p.add(entry{Hash: one, Height: 3, Day: "2026-12-01", Debit: 2}); err == nil || p.total != 4 {
		t.Fatalf("the same receipt twice: total %d, error %v", p.total, err)
	}
}

// Both services run in small containers, and each answer copies a part of the total.
func TestHistoryMemoryPerReceipt(t *testing.T) {
	const receipts, maxKept, maxAnswer = 8000, 425, 90
	live := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	x := newSignerIndex(t, receipts, 1)
	kept, answer := int64(1<<30), int64(1<<30)
	for range 3 { // The hash tables grow at slightly different times in each reader.
		reader := new(Reader)
		before := live()
		if _, err := x.read(reader, ""); err != nil {
			t.Fatal(err)
		}
		alone := live()
		h, err := x.read(reader, "")
		if err != nil {
			t.Fatal(err)
		}
		both := live()
		kept, answer = min(kept, (alone-before)/receipts), min(answer, (both-alone)/receipts)
		runtime.KeepAlive(reader)
		runtime.KeepAlive(h)
	}
	t.Logf("%d bytes kept for each receipt, %d more in an answer", kept, answer)
	if kept > maxKept || answer > maxAnswer {
		t.Errorf("%d bytes kept for each receipt and %d more in an answer, at most %d and %d", kept, answer, maxKept, maxAnswer)
	}
}
