// Package sealbox keeps the sealed verdicts of a judge on disk (consensus epoch 16).
//
// On a sealed jury a seat first sends a seal, sha256 of its vote and a 32-byte salt
// (x/jobs/types/verdict_seal.go::SealOf), then opens it in the reveal phase with the same vote and salt. A
// judge that loses the salt between the two cannot open its seal and is billed a missed draw; a judge that
// opened with another vote would be refused by the chain. So the vote and the salt of a seat are drawn once,
// written to disk atomically before any seal leaves the process, and never written again with another vote. The one
// exception is a record the judge gives up on purpose (Forget): its vote is never opened.
//
// One file per seat, `<dir>/<sha256 of the seat>.json`, mode 0600 (the salt is a secret until the reveal),
// written through a temporary file of its own (fsync, then a rename, or a link that fails when the record exists
// for a creation, then fsync of the directory). A file that cannot be read is an error, never an absence: an
// absence would let the judge draw a second salt for a seat that may already be sealed.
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

// The jury kinds and the votes a judge seals, as the chain numbers them (x/jobs/types/verdict.pb.go). The two
// abstentions are sealed too (R226): revealed, an abstention is the seat's answer and the seat is not billed.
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

// Record is what a judge keeps for one seat.
//
// Rounds lists every round for which a seal may have left the process, noted before the broadcast;
// Confirmed is the round whose seal the judge saw included with code 0 (0: none seen). Revealed says the
// reveal was seen included.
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

// RevealRounds are the rounds a reveal tries, in order: the confirmed one first, then the other noted
// rounds, the latest first. A reveal under a round whose seal is not on the chain is refused before any
// state changes, so trying a wrong round costs nothing; the vote and the salt are the same for all.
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

// place writes raw, complete, to a temporary file of its own in the box (mode 0600, synced), puts it at path with
// move (os.Rename replaces the file there, os.Link fails when one exists), then syncs the directory. The temporary
// name is drawn per write, so two processes on the same box never write into each other's file.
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

// Create returns the record of a seat, writing it first with a fresh salt when there is none. An existing
// record is returned as it is, whatever vote is asked: the first vote written is the seat's vote.
//
// The creation is exclusive: the new record, complete and synced under a name of its own, is linked to the seat's
// name, which fails when that name exists. When another process on the same directory (a second judge) linked
// first, its record is the seat's and is the one returned: every caller seals with the salt on disk. Create never
// returns a nil record without an error.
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
