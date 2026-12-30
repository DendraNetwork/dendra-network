// Package sealbox persists a judge's votes and salts across restarts.
// Treat an unreadable record as an error so a second salt can never replace a sealed one.
package sealbox

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Use the chain's vote numbers. A revealed abstention counts as an answered seat.
const (
	JuryAudit         = int32(jobstypes.JuryKind_JURY_KIND_AUDIT)
	JuryRedo          = int32(jobstypes.JuryKind_JURY_KIND_REDO)
	VoteInvalid       = int32(jobstypes.VerdictVote_VERDICT_VOTE_INVALID)
	VoteValid         = int32(jobstypes.VerdictVote_VERDICT_VOTE_VALID)
	VoteAbstain       = int32(jobstypes.VerdictVote_VERDICT_VOTE_ABSTAIN)
	VoteAbstainAnswer = int32(jobstypes.VerdictVote_VERDICT_VOTE_ABSTAIN_ANSWER)
)

// version is the layout of a record; another one is refused.
const version = 1

// Seat names one seat: the chain the seal is made under, the job, the miner, the jury.
type Seat struct {
	ChainID string `json:"chain_id"`
	JobID   string `json:"job_id"`
	MinerID string `json:"miner_id"`
	Jury    int32  `json:"jury"`
}

// Record tracks attempted rounds before broadcast and confirms one only after successful inclusion.
type Record struct {
	Version   int      `json:"version"`
	Seat      Seat     `json:"seat"`
	Vote      int32    `json:"vote"`
	Salt      string   `json:"salt"`
	Rounds    []uint64 `json:"rounds"`
	Confirmed uint64   `json:"confirmed"`
	Revealed  bool     `json:"revealed"`
}

// Seal is the seal of this record for one round, by the chain's own function.
func (r Record) Seal(round uint64) string {
	return jobstypes.SealOf(r.Seat.ChainID, r.Seat.JobID, r.Seat.MinerID, jobstypes.JuryKind(r.Seat.Jury), round,
		jobstypes.VerdictVote(r.Vote), r.Salt)
}

// RevealRounds tries the confirmed round first, then other possible rounds from newest to oldest.
func (r Record) RevealRounds() []uint64 {
	out := make([]uint64, 0, len(r.Rounds))
	if r.Confirmed != 0 {
		out = append(out, r.Confirmed)
	}
	for i := len(r.Rounds) - 1; i >= 0; i-- {
		if r.Rounds[i] != r.Confirmed {
			out = append(out, r.Rounds[i])
		}
	}
	return out
}

func (r Record) validate(s Seat) error {
	switch {
	case r.Version != version:
		return fmt.Errorf("record version %d", r.Version)
	case r.Seat != s:
		return errors.New("record names another seat")
	case r.Seat.Jury != JuryAudit && r.Seat.Jury != JuryRedo:
		return errors.New("record names an unknown jury")
	case !jobstypes.VoteIsKnown(jobstypes.VerdictVote(r.Vote)):
		return errors.New("record holds a vote the chain does not read")
	case !jobstypes.IsLowerHex(r.Salt, jobstypes.VerdictSaltHexLen):
		return errors.New("record salt is not 64 lowercase hex characters")
	}
	for i, n := range r.Rounds {
		if n == 0 || (i > 0 && n <= r.Rounds[i-1]) {
			return errors.New("record rounds are not strictly increasing from 1")
		}
	}
	if r.Confirmed != 0 && !slices.Contains(r.Rounds, r.Confirmed) {
		return errors.New("record confirms a round it never noted")
	}
	return nil
}

// Box is the directory of one judge's records.
type Box struct {
	dir string
}

// Open creates the directory, private, if needed.
func Open(dir string) (*Box, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Box{dir: dir}, nil
}

func (b *Box) path(s Seat) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", s.ChainID, s.JobID, s.MinerID, s.Jury)))
	return filepath.Join(b.dir, hex.EncodeToString(h[:])+".json")
}

func (b *Box) read(path string) (*Record, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("sealed verdict %s unreadable: %w", filepath.Base(path), err)
	}
	if err := r.validate(r.Seat); err != nil {
		return nil, fmt.Errorf("sealed verdict %s: %w", filepath.Base(path), err)
	}
	if b.path(r.Seat) != path {
		return nil, fmt.Errorf("sealed verdict %s is filed under another seat", filepath.Base(path))
	}
	return &r, nil
}

// Load reads the record of a seat: nil without error when the seat has none.
func (b *Box) Load(s Seat) (*Record, error) {
	r, err := b.read(b.path(s))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return r, err
}

// List reads every record. One unreadable record fails the whole list.
func (b *Box) List() ([]Record, error) {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		r, err := b.read(filepath.Join(b.dir, e.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, nil
}

// Forget removes every record drop names and returns how many. A record that does not read is left where it is: Load
// and List still report it.
func (b *Box) Forget(drop func(Record) bool) (int, error) {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		r, err := b.read(filepath.Join(b.dir, e.Name()))
		if err != nil || !drop(*r) {
			continue
		}
		if err := b.Remove(r.Seat); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func encode(r *Record) ([]byte, error) {
	if err := r.validate(r.Seat); err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

// write replaces the record of a seat.
func (b *Box) write(r *Record) error {
	raw, err := encode(r)
	if err != nil {
		return err
	}
	return b.place(b.path(r.Seat), raw, os.Rename)
}

// Sync the complete record before publishing it under the seat's name.
func (b *Box) place(path string, raw []byte, move func(oldname, newname string) error) error {
	f, err := os.CreateTemp(b.dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := move(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(b.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Create returns the record that won the link race so every judge uses the same salt for this seat.
func (b *Box) Create(s Seat, vote int32) (*Record, error) {
	if r, err := b.Load(s); err != nil || r != nil {
		return r, err
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	r := &Record{Version: version, Seat: s, Vote: vote, Salt: hex.EncodeToString(salt)}
	clear(salt)
	raw, err := encode(r)
	if err != nil {
		return nil, err
	}
	err = b.place(b.path(s), raw, os.Link)
	if errors.Is(err, os.ErrExist) {
		// Another process linked first: its record is the seat's. One removed meanwhile (that process forgot the
		// seat) is an error, never an absence the caller would take for a record.
		winner, lerr := b.Load(s)
		if lerr == nil && winner == nil {
			lerr = errors.New("the seat's record was removed while it was being created")
		}
		return winner, lerr
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// NoteRound records, before a seal for `round` is broadcast, that it may leave the process.
func (b *Box) NoteRound(r *Record, round uint64) error {
	if round == 0 {
		return errors.New("round 0 is not a round")
	}
	if slices.Contains(r.Rounds, round) {
		return nil
	}
	next := *r
	next.Rounds = append(slices.Clone(r.Rounds), round)
	slices.Sort(next.Rounds)
	if err := b.write(&next); err != nil {
		return err
	}
	*r = next
	return nil
}

// Confirm records that the seal of `round` was seen included with code 0.
func (b *Box) Confirm(r *Record, round uint64) error {
	if !slices.Contains(r.Rounds, round) {
		return errors.New("a round is confirmed only once noted")
	}
	next := *r
	next.Confirmed = round
	if err := b.write(&next); err != nil {
		return err
	}
	*r = next
	return nil
}

// MarkRevealed records that the reveal was seen included.
func (b *Box) MarkRevealed(r *Record) error {
	next := *r
	next.Revealed = true
	if err := b.write(&next); err != nil {
		return err
	}
	*r = next
	return nil
}

// Remove forgets a seat; a seat with no record is not an error.
func (b *Box) Remove(s Seat) error {
	err := os.Remove(b.path(s))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
