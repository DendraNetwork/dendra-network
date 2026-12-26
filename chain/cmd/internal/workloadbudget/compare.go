package workloadbudget

import (
	"context"
	"errors"
	"maps"
	"time"
)

const (
	checkEvery = 24 * time.Hour
	checkRetry = 10 * time.Minute
	checkPause = 10 * time.Millisecond // Between two blocks, to leave the node to the rest.
	checkHead  = 200                   // Blocks compared under one pinned height.
	checkRead  = 30 * time.Second
	checkTries = 3 // Of one request: a lost one does not cost the whole comparison.
)

// CheckDaily starts a comparison of the running total with the complete history when the last
// one is a day old. It returns at once, and reads go on during the comparison.
func (reader *Reader) CheckDaily(ctx context.Context, get ReadJSON) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	p := &reader.prefix
	if reader.checking || len(p.entries) == 0 || p.history.Time.Sub(p.checked) < checkEvery || time.Now().Before(reader.nextCheck) {
		return
	}
	reader.checking = true
	go func() {
		err := reader.Check(ctx, get)
		reader.mu.Lock()
		defer reader.mu.Unlock()
		reader.checking = false
		if err != nil && ctx.Err() == nil {
			reader.nextCheck = time.Now().Add(checkRetry)
			reader.logf("the signer total was not compared with the complete history: %v", err)
		}
	}()
}

// Check reads every receipt of the running total from the node again, compares it with its entry
// and adds the debits up. A difference drops the total; a failed read changes nothing.
//
// It asks for the blocks that hold a receipt, one by one, so its cost follows the number of
// receipts. No other block can hold one: each signed transaction takes one number of the account
// sequence, and the receipts read here hold every number from zero to the last.
func (reader *Reader) Check(ctx context.Context, get ReadJSON) error {
	reader.mu.Lock()
	p := &reader.prefix
	view := historyPrefix{address: p.address, network: p.network, key: p.key, entries: p.entries[:len(p.entries):len(p.entries)]}
	total, days, lineage, pause := p.total, maps.Clone(p.days), reader.lineage, reader.pause
	reader.mu.Unlock()
	if pause == 0 {
		pause = checkPause
	}

	var sum, height int64
	// ask repeats a failed request after a hundred pauses, then after four times that.
	ask := func(request func(context.Context) error) error {
		for try, wait := 1, 100*pause; ; try, wait = try+1, 4*wait {
			read, cancel := context.WithTimeout(ctx, checkRead)
			err := request(read)
			cancel()
			if err == nil || err == errChanged || try == checkTries {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	var began time.Time
	sums := map[string]int64{}
	for i, blocks := 0, 0; i < len(view.entries); blocks++ {
		if blocks%checkHead == 0 {
			var head blockHeader
			err := ask(func(ctx context.Context) (err error) {
				head, err = latestBlock(ctx, get)
				return err
			})
			if err != nil {
				return err
			}
			if height, err = head.Height.Int64(); err != nil || height < view.lastBlock() || head.ChainID != view.network {
				return errors.New("the node is behind the signer total")
			}
			if blocks == 0 {
				began = head.Time
			}
		}
		var rows []Receipt
		err := ask(func(ctx context.Context) (err error) {
			rows, err = view.reread(ctx, get, height, view.entries[i].Height)
			return err
		})
		if err != nil {
			if err == errChanged {
				reader.contradict(lineage, err)
			}
			return err
		}
		for range rows {
			sum += view.entries[i].Debit
			sums[view.entries[i].Day] += view.entries[i].Debit
			i++
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
	if sum != total || !maps.Equal(sums, days) {
		err := errors.New("the signer total differs from its receipts")
		reader.contradict(lineage, err)
		return err
	}
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if last := reader.prefix.history.Time; began.After(last) {
		began = last // A comparison dated after the last read would make the file inconsistent.
	}
	if reader.lineage == lineage && began.After(reader.prefix.checked) {
		reader.prefix.checked = began
		_ = reader.save() // Without it a restart compares again.
		reader.logf("the signer total %d udndr matches the complete history of %d receipts", total, len(view.entries))
	}
	return nil
}

// contradict drops the total that was compared, unless another read dropped it already.
func (reader *Reader) contradict(lineage int, cause error) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if reader.lineage == lineage {
		reader.doubt(cause)
	}
}
