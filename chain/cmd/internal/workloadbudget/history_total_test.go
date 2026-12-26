package workloadbudget

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// signerIndex answers like a node whose signer pays once every few blocks. A search between two
// heights walks every receipt of the signer; a search of one block walks that block only.
type signerIndex struct {
	t        *testing.T
	mu       sync.Mutex
	head     int64
	blocks   []int64       // The block of each receipt, in signer order.
	debits   map[int]int64 // The debit of a receipt, when it is not 2.
	hidden   map[int]bool
	sequence int // The account sequence, when it is not the number of receipts.
	limit    int // Searches answered before the node stops, when above zero.

	searches, ranges, walked int
	onSearch                 func(query string)
}

var indexGenesis = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

const blocksPerDay = 17280 // Blocks of five seconds.

func blockTime(height int64) time.Time {
	return indexGenesis.Add(time.Duration(height) * 5 * time.Second)
}

func newSignerIndex(t *testing.T, head, every int64) *signerIndex {
	x := &signerIndex{t: t}
	x.advance(head, every)
	return x
}

// advance adds blocks up to head, with one receipt every few blocks.
func (x *signerIndex) advance(head, every int64) {
	for block := x.head + 1; block <= head; block++ {
		if block%every == 0 {
			x.blocks = append(x.blocks, block)
		}
	}
	x.head = head
}

func (x *signerIndex) row(i int) string {
	debit := int64(2)
	if n, ok := x.debits[i]; ok {
		debit = n
	}
	// Two receipts out of three open a job; the third settles the first of them.
	body := fmt.Sprintf(`{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":"owner","job_id":"job-%d","fee":"1"}`, i)
	if i%3 == 2 {
		body = fmt.Sprintf(`{"@type":"/dendra.jobs.v1.MsgSettleSemantic","creator":"owner","job_id":"job-%d"}`, i-2)
	}
	return fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":%q,"code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":"owner"},{"key":"amount","value":"%dudndr"}]}],"tx":{"body":{"messages":[%s]},"auth_info":{"signer_infos":[{"sequence":"%d","public_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture-key"}}]}}}`,
		i+1, x.blocks[i], blockTime(x.blocks[i]).Format(time.RFC3339), debit, body, i)
}

func (x *signerIndex) get(ctx context.Context, path string, height int64, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u, err := url.Parse(path)
	if err != nil {
		x.t.Error(err)
	}
	query := u.Query().Get("query")
	if x.onSearch != nil && query != "" {
		x.onSearch(query)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	switch u.Path {
	case "/cosmos/base/tendermint/v1beta1/blocks/latest":
		return json.Unmarshal(fmt.Appendf(nil, `{"block":{"header":{"time":%q,"height":"%d","chain_id":"fixture"}}}`, blockTime(x.head).Format(time.RFC3339), x.head), out)
	case "/cosmos/auth/v1beta1/account_info/owner":
		sequence := len(x.blocks)
		if x.sequence > 0 {
			sequence = x.sequence
		}
		return json.Unmarshal(fmt.Appendf(nil, `{"info":{"address":"owner","sequence":"%d","pub_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture-key"}}}`, sequence), out)
	}
	if x.limit > 0 && x.searches >= x.limit {
		return errors.New("the node stopped")
	}
	first, last := int64(0), int64(0)
	x.searches++
	if _, err := fmt.Sscanf(query, "coin_spent.spender='owner' AND tx.height = %d", &first); err == nil {
		last = first
	} else if _, err := fmt.Sscanf(query, "coin_spent.spender='owner' AND tx.height >= %d AND tx.height <= %d", &first, &last); err == nil {
		x.ranges++
		x.walked += len(x.blocks)
	} else {
		x.t.Errorf("unbound history query %s", query)
	}
	if last > height || height > x.head {
		x.t.Errorf("query %s at %d with head %d", query, height, x.head)
	}
	var rows []string
	for i, block := range x.blocks {
		if block >= first && block <= last && !x.hidden[i] {
			rows = append(rows, x.row(i))
		}
	}
	return json.Unmarshal(fmt.Appendf(nil, `{"total":"%d","tx_responses":[%s]}`, len(rows), strings.Join(rows[:min(100, len(rows))], ",")), out)
}

func (x *signerIndex) read(reader *Reader, pending string) (History, error) {
	x.t.Helper()
	x.mu.Lock()
	x.searches, x.ranges, x.walked = 0, 0, 0
	day := blockTime(x.head).Format(time.DateOnly)
	x.mu.Unlock()
	return reader.Read(x.t.Context(), x.get, "owner", "fixture", day, pending)
}

// truth is the total of every debit in the index, and of those of its last day.
func (x *signerIndex) truth() (total, today int64) {
	for i, block := range x.blocks {
		debit := int64(2)
		if n, ok := x.debits[i]; ok {
			debit = n
		}
		total += debit
		if blockTime(block).Format(time.DateOnly) == blockTime(x.head).Format(time.DateOnly) {
			today += debit
		}
	}
	return total, today
}

// mustRead reads the running total and compares every value with a complete read from the first block.
func (x *signerIndex) mustRead(reader *Reader, pending string) History {
	x.t.Helper()
	h, err := x.read(reader, pending)
	if err != nil {
		x.t.Fatal(err)
	}
	total, today := x.truth()
	if h.Total != total || h.Today != today || h.Head != x.head {
		x.t.Fatalf("total %d and today %d at %d, want %d and %d", h.Total, h.Today, h.Head, total, today)
	}
	searches, ranges, walked := x.searches, x.ranges, x.walked
	whole, err := x.read(new(Reader), pending)
	x.searches, x.ranges, x.walked = searches, ranges, walked
	if err != nil {
		x.t.Fatal(err)
	}
	if !reflect.DeepEqual(h, whole) {
		x.t.Fatalf("the running total and a complete read differ:\n%+v\n%+v", h.Openings, whole.Openings)
	}
	return h
}

func TestHistoryKeepsTheTotalAcrossMidnight(t *testing.T) {
	x := newSignerIndex(t, 6*blocksPerDay-3, 40) // Fifteen seconds before midnight.
	reader := new(Reader)
	x.mustRead(reader, "")
	t.Logf("a first read of %d blocks took %d searches", x.head, x.searches)
	if x.searches > 80 {
		t.Errorf("a first read took %d searches", x.searches)
	}
	x.advance(6*blocksPerDay-2, 40)
	x.mustRead(reader, "")
	if x.searches > 2 { // The new block and the last receipt.
		t.Fatalf("%d searches before midnight", x.searches)
	}
	x.advance(6*blocksPerDay+4, 40)
	h := x.mustRead(reader, "")
	if x.searches > 6 || x.ranges > 0 || h.Today >= h.Total {
		t.Fatalf("after midnight: %d searches, %d over the whole index, today %d of %d", x.searches, x.ranges, h.Today, h.Total)
	}
	x.advance(6*blocksPerDay+20, 4)
	if h := x.mustRead(reader, ""); h.Today != 2*5 {
		t.Fatalf("today is %d after five debits", h.Today)
	}
}

func keptReader(t *testing.T, path string) *Reader {
	t.Helper()
	reader := new(Reader)
	reader.Keep(path, t.Logf)
	return reader
}

// restart drops the reader like a crash of its process and opens another one on the same file.
func restart(t *testing.T, reader *Reader, path string) *Reader {
	t.Helper()
	if reader.lock != nil {
		reader.lock.Close()
	}
	return keptReader(t, path)
}

func TestHistoryRestartReadsOnlyTheEnd(t *testing.T) {
	x := newSignerIndex(t, 100000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	for _, ahead := range []int64{0, 1, 30, 3000, 2 * blocksPerDay / 3} {
		x.advance(x.head+ahead, 40)
		reader = restart(t, reader, path)
		x.mustRead(reader, "job-9")
		t.Logf("%d blocks later: %d searches, %d over the whole index", ahead, x.searches, x.ranges)
		// The last saved receipt, a window for each 40 receipts or so, up to 32 blocks one by one,
		// and the three receipts of the job.
		if x.ranges > 7 || x.searches > 1+x.ranges+32+3 {
			t.Fatalf("a restart %d blocks later took %d searches, %d over the whole index", ahead, x.searches, x.ranges)
		}
	}
}

func TestHistoryInterruptedFirstReadResumes(t *testing.T) {
	x := newSignerIndex(t, 100000, 10)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(new(Reader), "")
	whole := x.searches
	x.limit = whole * 9 / 10
	if h, err := x.read(reader, ""); err == nil {
		t.Fatalf("a read cut short returned %d", h.Total)
	}
	x.limit = 0
	x.mustRead(restart(t, reader, path), "")
	t.Logf("%d searches after a first read cut at 9/10 of %d", x.searches, whole)
	if x.searches > whole/2 {
		t.Fatalf("a first read cut at its end took %d searches of %d again", x.searches, whole)
	}
}

// Whatever is wrong with the file, the total is the true one or there is none.
func TestHistoryDamagedFileMeansAFullRead(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	first := filepath.Join(t.TempDir(), "history.jsonl")
	x.mustRead(keptReader(t, first), "")
	good, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	x.mustRead(new(Reader), "")
	whole := x.searches
	resign := func(from, to string) []byte { // A file that matches its own fingerprint.
		body := good[:len(good)-65]
		if strings.Count(string(body), from) == 0 {
			t.Fatalf("no %s in the file", from)
		}
		body = []byte(strings.Replace(string(body), from, to, 1))
		return fmt.Appendf(body[:len(body):len(body)], "%x\n", sha256.Sum256(body))
	}
	flipped := append([]byte(nil), good...)
	flipped[len(good)/2] ^= 1
	for name, raw := range map[string][]byte{
		"missing":          nil,
		"empty":            {},
		"zeroes":           make([]byte, len(good)),
		"cut short":        good[:len(good)/2],
		"cut at a line":    good[:strings.LastIndex(string(good[:len(good)-65-1]), "\n")+1],
		"no fingerprint":   good[:len(good)-65],
		"one bit":          flipped,
		"trailing bytes":   append(good[:len(good):len(good)], '\n'),
		"unknown version":  resign(`"version":1`, `"version":2`),
		"other signer":     resign(`"address":"owner"`, `"address":"other"`),
		"other network":    resign(`"network":"fixture"`, `"network":"other"`),
		"lower total":      resign(`"total":1500`, `"total":1498`),
		"lower debit":      resign(`"debit":2`, `"debit":1`),
		"higher height":    resign(`"head":30000`, `"head":10`),
		"missing receipts": resign(`"rows":750`, `"rows":749`),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.jsonl")
			if name != "missing" {
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			reader := keptReader(t, path)
			x.mustRead(reader, "")
			if x.searches < whole {
				t.Fatalf("%d searches with an unusable file, a full read takes %d", x.searches, whole)
			}
			x.mustRead(restart(t, reader, path), "")
			if x.searches > 2 {
				t.Fatalf("the file was not replaced: %d searches", x.searches)
			}
		})
	}
}

func TestHistoryNeverReadsBehindTheFile(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	x.mustRead(keptReader(t, path), "")
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*signerIndex){
		"the node is behind the file":  func(y *signerIndex) { y.head = 29000; y.blocks = y.blocks[:725] },
		"one block behind":             func(y *signerIndex) { y.head-- },
		"the account counts fewer":     func(y *signerIndex) { y.sequence = 749 },
		"the index and account shrink": func(y *signerIndex) { y.blocks = y.blocks[:10] },
	} {
		t.Run(name, func(t *testing.T) {
			y := &signerIndex{t: t, head: x.head, blocks: x.blocks}
			change(y)
			mine := filepath.Join(t.TempDir(), "history.jsonl")
			if err := os.WriteFile(mine, saved, 0600); err != nil {
				t.Fatal(err)
			}
			reader := keptReader(t, mine)
			for range 2 {
				if h, err := y.read(reader, ""); err == nil || h.Total != 0 {
					t.Fatalf("total %d, error %v", h.Total, err)
				}
				reader = restart(t, reader, mine)
			}
			after, err := os.ReadFile(mine)
			if err != nil || string(after) != string(saved) {
				t.Fatalf("a node behind the file changed the file: %v", err)
			}
			y.head, y.blocks, y.sequence = x.head, x.blocks, 0
			y.mustRead(reader, "") // The node caught up.
			if y.searches > 1 {
				t.Fatalf("%d searches once the node caught up", y.searches)
			}
		})
	}
}

// The last receipt of the file is compared before its total is used.
func TestHistoryLastReceiptChangedWhileStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		debit   int64
		refused bool
	}{"higher": {5, false}, "lower": {1, true}} {
		t.Run(name, func(t *testing.T) {
			x := newSignerIndex(t, 30000, 40)
			path := filepath.Join(t.TempDir(), "history.jsonl")
			reader := keptReader(t, path)
			x.mustRead(reader, "")
			whole, last := x.searches, len(x.blocks)-1
			x.debits = map[int]int64{last: tc.debit}
			x.advance(x.head+5, 40)
			reader = restart(t, reader, path)
			if !tc.refused {
				x.mustRead(reader, "")
				if x.searches < whole {
					t.Fatalf("%d searches after a changed receipt, a full read takes %d", x.searches, whole)
				}
				return
			}
			for range 3 { // A lower total than the proven one is refused, after a restart too.
				h, err := x.read(reader, "")
				if err == nil || !strings.Contains(err.Error(), "went backwards") || h.Total != 0 {
					t.Fatalf("total %d, error %v", h.Total, err)
				}
				x.advance(x.head+5, 40)
				reader = restart(t, reader, path)
			}
			x.debits = nil
			reader = restart(t, reader, path)
			if h, err := x.read(reader, ""); err != nil {
				t.Logf("the read of a corrected index: total %d, error %v", h.Total, err)
				x.mustRead(reader, "")
			}
		})
	}
}

// A doubt found while running is not forgotten by a crash.
func TestHistoryDoubtOutlivesARestart(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	whole := x.searches
	x.debits = map[int]int64{9: 7}
	if _, err := x.read(reader, "job-9"); err == nil || err.Error() != "historical workload page changed" {
		t.Fatalf("altered block: %v", err)
	}
	reader = restart(t, reader, path)
	x.mustRead(reader, "job-9")
	if x.searches < whole {
		t.Fatalf("%d searches after a doubt, a full read takes %d", x.searches, whole)
	}

	// Without a file that says so, nothing more is answered.
	x.debits = nil
	x.debits = map[int]int64{9: 8}
	if err := os.Mkdir(path+".new", 0700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if h, err := x.read(reader, "job-9"); err == nil {
			t.Fatalf("total %d while the doubt is not on disk", h.Total)
		}
	}
	if err := os.Remove(path + ".new"); err != nil {
		t.Fatal(err)
	}
	x.mustRead(reader, "job-9")
}

func TestHistorySecondReaderLeavesTheFileAlone(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	first, second := keptReader(t, path), keptReader(t, path)
	x.mustRead(first, "")
	whole := x.searches
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	x.advance(45000, 40)
	x.mustRead(second, "")
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) || x.searches < whole {
		t.Fatalf("the second reader used the file of the first: %d searches, %v", x.searches, err)
	}
	var wait sync.WaitGroup
	for _, reader := range []*Reader{first, second, first, second} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			total, today := x.truth()
			h, err := reader.Read(x.t.Context(), x.get, "owner", "fixture", blockTime(x.head).Format(time.DateOnly), "")
			if err != nil || h.Total != total || h.Today != today {
				t.Errorf("total %d, want %d: %v", h.Total, total, err)
			}
		}()
	}
	wait.Wait()
	x.mustRead(restart(t, first, path), "")
	if x.searches > 1 {
		t.Fatalf("%d searches after a restart of the first reader", x.searches)
	}
}

// A crash leaves the file before the write, or after it, and maybe a part of the next one.
func TestHistoryCrashBetweenTwoWrites(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	x.advance(36000, 40) // One write: a second one would hide what the first left.
	x.mustRead(reader, "")
	next, err := os.ReadFile(path)
	if err != nil || len(next) <= len(old) {
		t.Fatalf("%d then %d bytes: %v", len(old), len(next), err)
	}
	next = append(next, next...) // What is left can be longer than the next file.
	for cut := 0; cut <= len(next); cut += len(next) / 7 {
		if err := os.WriteFile(path, old, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".new", next[:cut], 0600); err != nil {
			t.Fatal(err)
		}
		reader = restart(t, reader, path)
		x.mustRead(reader, "job-9")
		reader = restart(t, reader, path)
		x.mustRead(reader, "")
		if x.searches > 1 {
			t.Fatalf("%d searches: the file after a crash is unusable", x.searches)
		}
	}
}

func waitCheck(t *testing.T, reader *Reader) {
	t.Helper()
	for range 2000 {
		reader.mu.Lock()
		checking := reader.checking
		reader.mu.Unlock()
		if !checking {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the comparison did not end")
}

func (x *signerIndex) count() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.searches
}

func TestHistoryDailyComparison(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	reader.pause = time.Microsecond
	check := func() int {
		x.searches, x.ranges = 0, 0
		reader.CheckDaily(t.Context(), x.get)
		waitCheck(t, reader)
		return x.count()
	}
	x.mustRead(reader, "")
	if n := check(); n != 0 {
		t.Fatalf("%d searches: compared right after a complete read", n)
	}
	x.advance(30000+blocksPerDay, 40)
	x.mustRead(reader, "")
	if n := check(); n != len(x.blocks) || x.ranges != 0 {
		t.Fatalf("%d searches, %d over the whole index, to compare %d receipts", n, x.ranges, len(x.blocks))
	}
	x.advance(x.head+100, 40)
	x.mustRead(reader, "")
	if n := check(); n != 0 {
		t.Fatalf("%d searches: compared twice in a day", n)
	}
	reader = restart(t, reader, path)
	reader.pause = time.Microsecond
	x.mustRead(reader, "")
	if n := check(); n != 0 {
		t.Fatalf("%d searches: a restart forgot the comparison", n)
	}

	// A receipt changes far behind the head: no read sees it, the comparison does.
	x.debits = map[int]int64{17: 4}
	x.advance(x.head+blocksPerDay, 40)
	if h, err := x.read(reader, ""); err != nil || h.Total != int64(2*len(x.blocks)) {
		t.Fatalf("total %d: %v", h.Total, err)
	}
	check()
	x.mustRead(reader, "")
	if x.ranges < 5 {
		t.Fatalf("no complete read after a difference: %d searches", x.searches)
	}

	// And one that lowers the total is refused.
	x.debits = map[int]int64{17: 1}
	x.advance(x.head+blocksPerDay, 40)
	reader.nextCheck = time.Time{} // A day later on the clock of this machine too.
	if _, err := x.read(reader, ""); err != nil {
		t.Fatal(err)
	}
	check()
	for range 2 {
		if h, err := x.read(reader, ""); err == nil || !strings.Contains(err.Error(), "went backwards") {
			t.Fatalf("total %d, error %v", h.Total, err)
		}
	}
}

func TestHistoryComparisonDoesNotBlockReads(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	reader := new(Reader)
	reader.pause = time.Microsecond
	x.mustRead(reader, "")
	x.advance(30000+blocksPerDay+10, 40)
	x.mustRead(reader, "")
	hold, reached := make(chan struct{}), make(chan struct{})
	var once sync.Once
	slow := func(ctx context.Context, path string, height int64, out any) error {
		if strings.Contains(path, "/txs?") {
			once.Do(func() { close(reached) })
			select {
			case <-hold:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return x.get(ctx, path, height, out)
	}
	reader.CheckDaily(t.Context(), slow)
	<-reached
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5 {
			x.mu.Lock()
			x.advance(x.head+7, 5)
			x.mu.Unlock()
			if h, err := x.read(reader, "job-9"); err != nil || h.Total != int64(2*len(x.blocks)) {
				t.Errorf("total %d during the comparison: %v", h.Total, err)
			}
			reader.CheckDaily(t.Context(), slow) // One is running already.
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a comparison blocks the reads")
	}
	close(hold)
	waitCheck(t, reader)
	if !reader.prefix.checked.After(blockTime(30000)) {
		t.Fatal("the comparison did not count")
	}
	x.mustRead(reader, "")
}

// A node that never lets a comparison end does not leave the total unchecked for ever.
func TestHistoryWithoutComparisonIsReadAgain(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	reader := keptReader(t, path)
	x.mustRead(reader, "")
	x.advance(30000+2*blocksPerDay-10, 4000)
	x.mustRead(reader, "")
	fail := func(context.Context, string, int64, any) error { return errors.New("no answer") }
	reader.CheckDaily(t.Context(), fail)
	waitCheck(t, reader)
	if n := time.Until(reader.nextCheck); n < 5*time.Minute || n > 10*time.Minute {
		t.Fatalf("the next try is in %v", n)
	}
	x.debits = map[int]int64{3: 6}
	x.advance(x.head+20, 4000)
	for range 2 {
		x.mustRead(reader, "")
		reader = restart(t, reader, path)
	}
}
