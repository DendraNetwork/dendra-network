package workloadbudget

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// The file of a running total holds one JSON line about the total, one line per receipt, and the
// SHA-256 of all of them. It is replaced as a whole. It only ever describes blocks already closed:
// a file older than the last read costs a longer read, never a lower total.
const (
	checkpointVersion = 1
	saveRetry         = time.Minute
	doubtSuffix       = ".doubt" // The name of a file set aside: its total is only a floor.
)

type checkpoint struct {
	Version int          `json:"version"`
	Address string       `json:"address"`
	Network string       `json:"network"`
	Key     signingKey   `json:"key"`
	Checked time.Time    `json:"checked"`
	Head    int64        `json:"head"` // The last block read, and its time.
	Time    time.Time    `json:"time"`
	Height  int64        `json:"height"`
	Total   int64        `json:"total"`
	Rows    int          `json:"rows"`
	Floor   *provenTotal `json:"floor,omitempty"`
}

func (d digest) MarshalText() ([]byte, error) {
	return []byte(hex.EncodeToString(d[:])), nil
}

func (d *digest) UnmarshalText(raw []byte) error {
	if len(raw) != hex.EncodedLen(len(d)) {
		return errors.New("invalid digest")
	}
	_, err := hex.Decode(d[:], raw)
	return err
}

// Keep saves the running total at path and resumes from it. Call it before the first read. The
// reader holds path.lock until its process ends: a second reader of the same file reads the whole
// history and leaves the file alone.
func (reader *Reader) Keep(path string, logf func(string, ...any)) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	reader.path, reader.log = path, logf
}

func (reader *Reader) logf(format string, args ...any) {
	if reader.log != nil {
		reader.log(format, args...)
	}
}

// load resumes from the file once. Anything wrong with it leaves an empty total.
func (reader *Reader) load() {
	if reader.path == "" || reader.lock != nil {
		return
	}
	lock, err := lockFile(reader.path + ".lock")
	if err != nil {
		reader.logf("the saved signer total is not used, the whole history is read: %v", err)
		reader.path = ""
		return
	}
	reader.lock = lock
	p, floor, err := readCheckpoint(reader.path + doubtSuffix)
	if err == nil {
		reader.prefix, reader.floor = p, floor
		reader.doubt(errors.New("it was in doubt before this start"))
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		reader.logf("the signer total set aside is unusable: %v", err)
	}
	p, floor, err = readCheckpoint(reader.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		reader.logf("no saved signer total yet: the whole history is read once")
	case err != nil:
		reader.logf("the saved signer total is unusable, the whole history is read: %v", err)
	default:
		reader.prefix, reader.floor = p, floor
		reader.saved, reader.stored, reader.unproven = len(p.entries), true, true
	}
}

// keep saves the total once it holds step new receipts, or when the file does not hold it at all.
func (reader *Reader) keep(step int) {
	if reader.path != "" && !time.Now().Before(reader.nextSave) && (!reader.stored || len(reader.prefix.entries)-reader.saved >= step) {
		_ = reader.save() // The total in memory stays right: a read after saveRetry tries again.
	}
}

func (reader *Reader) save() error {
	if reader.path == "" {
		return nil
	}
	if err := writeCheckpoint(reader.path, &reader.prefix, reader.floor); err != nil {
		reader.logf("cannot save the signer total: %v", err)
		reader.stored, reader.nextSave = false, time.Now().Add(saveRetry)
		if reader.unsaid {
			reader.setAside()
		}
		return err
	}
	reader.saved, reader.stored, reader.unsaid, reader.nextSave = len(reader.prefix.entries), true, false, time.Time{}
	if err := os.Remove(reader.path + doubtSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		reader.logf("the next start reads the whole history again: %v", err)
	}
	return nil
}

// setAside renames a file whose total is in doubt when the doubt cannot be written: a full disk
// still allows it. The next process then takes that total as a floor, and answers nothing from it.
func (reader *Reader) setAside() {
	err := os.Rename(reader.path, reader.path+doubtSuffix)
	if err == nil {
		err = syncDir(reader.path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		reader.logf("the old signer total is still in place, remove it before a restart: %v", err)
	}
}

func writeCheckpoint(path string, p *historyPrefix, floor *provenTotal) error {
	// The lock leaves one writer: what a crash left under this name is written over.
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	buffered, sum := bufio.NewWriter(f), sha256.New()
	out := json.NewEncoder(io.MultiWriter(buffered, sum))
	err = out.Encode(checkpoint{Version: checkpointVersion, Address: p.address, Network: p.network, Key: p.key, Checked: p.checked,
		Head: p.history.Head, Time: p.history.Time, Height: p.height, Total: p.total, Rows: len(p.entries), Floor: floor})
	for i := 0; err == nil && i < len(p.entries); i++ {
		err = out.Encode(&p.entries[i])
	}
	if err == nil {
		_, err = fmt.Fprintf(buffered, "%x\n", sum.Sum(nil))
	}
	if err == nil {
		err = buffered.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name()) // A part of a file only fills the disk more.
		return err
	}
	return syncDir(path)
}

// syncDir makes the names in the folder of path outlive a power cut.
func syncDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// readCheckpoint adds up the receipts of the file again and accepts them only as a whole.
func readCheckpoint(path string) (p historyPrefix, floor *provenTotal, err error) {
	f, err := os.Open(path)
	if err != nil {
		return p, nil, err
	}
	defer f.Close()
	in, sum := bufio.NewReader(f), sha256.New()
	line := func(out any) error {
		raw, err := in.ReadBytes('\n')
		if err != nil {
			return errors.New("the file is cut short")
		}
		sum.Write(raw)
		return json.Unmarshal(raw, out)
	}
	var c checkpoint
	if err := line(&c); err != nil {
		return p, nil, err
	}
	if c.Version != checkpointVersion {
		return p, nil, fmt.Errorf("unknown version %d", c.Version)
	}
	if c.Address == "" || c.Network == "" || c.Height < 0 || c.Head < c.Height || c.Checked.IsZero() || c.Rows > 0 && c.Time.Before(c.Checked) ||
		c.Floor != nil && (c.Floor.Height < 1 || c.Floor.Total < 1) {
		return p, nil, errors.New("inconsistent total")
	}
	p = historyPrefix{address: c.Address, network: c.Network, key: c.Key, days: map[string]int64{}, seen: map[[8]byte]bool{}, height: c.Height, checked: c.Checked}
	p.history.Head, p.history.Time = c.Head, c.Time
	for range c.Rows {
		var e entry
		if err := line(&e); err != nil {
			return p, nil, err
		}
		if _, err := time.Parse(time.DateOnly, e.Day); err != nil || e.Height < max(1, p.lastBlock()) || e.Height > c.Height ||
			e.Fee < 0 || e.Fee > e.Debit || e.Fee > 0 && len(e.Jobs) != 1 {
			return p, nil, errors.New("invalid receipt")
		}
		if err := p.add(e); err != nil {
			return p, nil, err
		}
	}
	want := fmt.Sprintf("%x\n", sum.Sum(nil))
	if end, err := io.ReadAll(io.LimitReader(in, int64(len(want))+1)); err != nil || string(end) != want {
		return p, nil, errors.New("the fingerprint does not match")
	}
	if p.total != c.Total {
		return p, nil, errors.New("the receipts do not add up to the total")
	}
	return p, c.Floor, nil
}
