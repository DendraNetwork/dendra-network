// Package live is the format of the pieces of an answer that is still being written. The miner
// seals its words piece by piece, the relay keeps them for a few minutes, and the client opens them.
// The three programs read the format, the names of the headers and the limits from here.
//
// A piece is a preview. The sealed answer stays the only answer: a lost, late or refused piece
// changes nothing to it, and a reader shows it in place of the pieces when the two differ.
//
// Everything is derived from the session key of the job (package seal), which the client and the
// miner hold and the relay does not. The job and the miner are part of every derivation, so nothing
// made for one of them opens for another.
package live

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// The shape of a frame: version (1), run (16), sequence (4, big endian), then the ciphertext. Its
// plaintext is kind (1), length (2, big endian), payload, and zeros up to a multiple of pieceBlock,
// so that the size of a frame does not give the length of the words in it.
const (
	version    = 0x01
	RunSize    = 16
	headerSize = 1 + RunSize + 4
	tagSize    = 16
	pieceHead  = 1 + 2
	pieceBlock = 256
	maxPlain   = 16 * pieceBlock

	MaxPayload = maxPlain - pieceHead              // 4093 bytes
	MinFrame   = headerSize + pieceBlock + tagSize // 293 bytes
	MaxFrame   = headerSize + maxPlain + tagSize   // 4133 bytes
	labelToken = "dendra/live-token/v1"            // #nosec G101 -- a public derivation label, not a credential
	labelPiece = "dendra/answer-piece/v1"
)

// The kinds of a piece. A reader counts a kind it does not know and shows nothing for it.
const (
	KindStatus    byte = 1 // one byte, a Status value
	KindText      byte = 2 // UTF-8, never cut inside a character
	KindEnd       byte = 3 // length (4) and sha256 (32) of the whole text of the run
	KindAbandoned byte = 4 // empty: the run stops, another one may follow
	KindSearch    byte = 5 // one byte, a Phase value, and what it says
)

// The values of a status piece.
const (
	StatusAccepted  byte = 1
	StatusReasoning byte = 2
	StatusWriting   byte = 3
)

// The phases of a search. They have a kind of their own because a reader refuses a status it does
// not know, and counts a kind it does not know. The limits are those of package websearch.
const (
	PhaseSearching byte = 1 // the query, one line of UTF-8
	PhaseReading   byte = 2 // one byte, how many results the model reads

	MaxQueryRunes = 200
	MaxResults    = 5
)

// What the client, the relay and the miner call things. The body of a request carries
// BodyField = the hash of the token; a request without it asks for no piece.
const (
	Route       = "live"
	TokenHeader = "X-Dendra-Live" // #nosec G101 -- the name of a header
	BodyField   = "live"

	WaitHeader    = "Prefer"
	AppliedHeader = "Preference-Applied"

	// The error word of each refusal of a piece. A relay without this route answers 401, or 404
	// with the word "route".
	ErrorToken  = "token"  // 403
	ErrorStream = "stream" // 404: no request with this name, no room for its pieces, or its time is over
	ErrorSeq    = "seq"    // 409, with the number expected next
	ErrorClosed = "closed" // 410: the answer is there
	ErrorFrame  = "frame"  // 413
	ErrorPace   = "pace"   // 429
	ErrorFull   = "full"   // 507
)

// The limits of the relay, which the miner and the client keep to.
const (
	MaxWait = 20 // seconds; the relay cuts a connection after 30

	MaxWaiters        = 512
	WaitersPerAddress = 64
	WaitersPerKey     = 4
	ReservedWaiters   = 64 // for the requests that carry the relay token

	MaxStreams       = 64
	ReservedStreams  = 40 // for the requests stored with the relay token
	StreamsPerClient = 3
	MaxStreamBytes   = 256 << 10
	MaxPieces        = 1024
	MaxRuns          = 4
	StreamLife       = 300 * time.Second
	StreamAfterlife  = 30 * time.Second // once the answer is there

	PiecesPerSecond = 4
	PieceBurst      = 8
	WindowRequests  = 600 // of one address, reads and writes together
	WindowSeconds   = 10
	MaxReadBytes    = 32 << 10
)

// The reasons a piece is refused. A reader stops showing pieces at the first one and waits for the
// sealed answer.
var (
	ErrFrame = errors.New("live: not a frame")
	ErrOrder = errors.New("live: a piece out of order")
	ErrSeal  = errors.New("live: the piece was not sealed for this job and this miner")
	ErrPiece = errors.New("live: a malformed piece")
	ErrOver  = errors.New("live: the run is over")
)

// Reading is what the relay answers to a reader: the frames that follow the ones it asked from.
type Reading struct {
	Run    string   `json:"run"`
	Next   uint32   `json:"next"`
	Closed bool     `json:"closed"` // the sealed answer is stored
	Pieces [][]byte `json:"pieces"`
}

// bind names the use, the job and the miner. The zero bytes keep "a"+"bc" apart from "ab"+"c".
func bind(label, job, miner string) []byte {
	return []byte(label + "\x00" + job + "\x00" + miner + "\x00")
}

// Token proves to the relay that its holder has the session key of the job, without a signature.
// It tells the relay nothing about the key.
func Token(key []byte, job, miner string) string {
	return hex.EncodeToString(seal.HKDFSHA256Key(key, bind(labelToken, job, miner)))
}

// TokenHash is the value a request carries for its token. It is false for what is not a token.
func TokenHash(token string) (string, bool) {
	raw, err := hex.DecodeString(token)
	if err != nil || len(raw) != sha256.Size || hex.EncodeToString(raw) != token {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), true
}

// Wait is the value that asks for a held answer, and the one that says it was held.
func Wait(seconds int) string { return "wait=" + strconv.Itoa(seconds) }

// WaitSeconds reads the wait of a Prefer or a Preference-Applied header (RFC 7240), 0 when it names
// none from 1 to MaxWait. The first wait counts.
func WaitSeconds(lines []string) int {
	for _, preference := range strings.Split(strings.Join(lines, ","), ",") {
		preference, _, _ = strings.Cut(preference, ";")
		name, value, _ := strings.Cut(preference, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "wait") {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 8)
		if err != nil || n > MaxWait {
			return 0
		}
		return int(n)
	}
	return 0
}

// ParseFrame reads the part of a frame that is not encrypted, which is all the relay can check.
func ParseFrame(frame []byte) (run [RunSize]byte, seq uint32, err error) {
	if len(frame) < MinFrame || len(frame) > MaxFrame || (len(frame)-MinFrame)%pieceBlock != 0 || frame[0] != version {
		return run, 0, ErrFrame
	}
	copy(run[:], frame[1:])
	return run, binary.BigEndian.Uint32(frame[1+RunSize:]), nil
}

// runSeal seals and opens the pieces of one run. Each run has its own key, so the sequence alone
// makes the nonce unique.
type runSeal struct {
	run    [RunSize]byte
	prefix []byte // bind(labelPiece) and the run
	aead   cipher.AEAD
}

func newRunSeal(key, binding []byte, run [RunSize]byte) (*runSeal, error) {
	prefix := append(bytes.Clone(binding), run[:]...)
	aead, err := seal.AESGCM(seal.HKDFSHA256Key(key, prefix))
	if err != nil {
		return nil, err
	}
	return &runSeal{run: run, prefix: prefix, aead: aead}, nil
}

func (r *runSeal) names(seq uint32) (nonce, aad []byte) {
	nonce = binary.BigEndian.AppendUint32(make([]byte, 8), seq)
	return nonce, binary.BigEndian.AppendUint32(bytes.Clone(r.prefix), seq)
}

func (r *runSeal) seal(seq uint32, plain []byte) []byte {
	nonce, aad := r.names(seq)
	frame := append([]byte{version}, r.run[:]...)
	frame = binary.BigEndian.AppendUint32(frame, seq)
	return r.aead.Seal(frame, nonce, plain, aad)
}

func (r *runSeal) open(seq uint32, ciphertext []byte) ([]byte, error) {
	nonce, aad := r.names(seq)
	plain, err := r.aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrSeal
	}
	return plain, nil
}

// padPiece writes the plaintext of a piece. The payload is at most MaxPayload bytes.
func padPiece(kind byte, payload []byte) []byte {
	size := (pieceHead + len(payload) + pieceBlock - 1) / pieceBlock * pieceBlock
	plain := make([]byte, size)
	plain[0] = kind
	binary.BigEndian.PutUint16(plain[1:], uint16(len(payload))) // #nosec G115 -- at most MaxPayload, checked by the callers
	copy(plain[pieceHead:], payload)
	return plain
}

// readPiece is the inverse of padPiece. It refuses any other way to write the same piece: spare
// bytes would be a place to hide something the reader never sees.
func readPiece(plain []byte) (kind byte, payload []byte, err error) {
	if len(plain) < pieceBlock {
		return 0, nil, ErrPiece
	}
	end := pieceHead + int(binary.BigEndian.Uint16(plain[1:]))
	if end > len(plain) || len(plain)-end >= pieceBlock {
		return 0, nil, ErrPiece
	}
	for _, b := range plain[end:] {
		if b != 0 {
			return 0, nil, ErrPiece
		}
	}
	return plain[0], plain[pieceHead:end], nil
}

// written is the text of a run so far, as its end piece states it.
type written struct {
	size uint32
	sum  hash.Hash
}

func newWritten() written { return written{sum: sha256.New()} }

func (w *written) add(text []byte) {
	w.size += uint32(len(text)) // #nosec G115 -- MaxPieces pieces of MaxPayload bytes stay far below 4 GiB
	w.sum.Write(text)
}

func (w *written) statement() []byte {
	return w.sum.Sum(binary.BigEndian.AppendUint32(nil, w.size))
}

func checkNames(key []byte, job, miner string) error {
	if len(key) != sha256.Size {
		return fmt.Errorf("live: a session key of %d bytes, %d expected", len(key), sha256.Size)
	}
	for _, name := range []string{job, miner} {
		if name == "" || strings.Contains(name, "\x00") {
			return errors.New("live: a job or a miner without a usable name")
		}
	}
	return nil
}

// Sealer seals the pieces of one run, in order. It draws the run itself, so a miner that starts
// again never reuses a nonce. Keep the frame to send it a second time: sealing the same words again
// makes the next piece. A sealer serves one goroutine.
type Sealer struct {
	run  *runSeal
	next uint32
	over bool
	text written
}

// NewSealer starts a run.
func NewSealer(key []byte, job, miner string) (*Sealer, error) {
	var run [RunSize]byte
	if _, err := rand.Read(run[:]); err != nil {
		return nil, err
	}
	return newSealer(key, job, miner, run)
}

func newSealer(key []byte, job, miner string, run [RunSize]byte) (*Sealer, error) {
	if err := checkNames(key, job, miner); err != nil {
		return nil, err
	}
	r, err := newRunSeal(key, bind(labelPiece, job, miner), run)
	if err != nil {
		return nil, err
	}
	return &Sealer{run: r, text: newWritten()}, nil
}

func (s *Sealer) piece(kind byte, payload []byte) ([]byte, error) {
	if s.over || s.next >= MaxPieces {
		return nil, ErrOver
	}
	frame := s.run.seal(s.next, padPiece(kind, payload))
	s.next++
	return frame, nil
}

// Status seals what the miner is doing. It is also the sign of life of a miner without words.
func (s *Sealer) Status(status byte) ([]byte, error) {
	if status < StatusAccepted || status > StatusWriting {
		return nil, ErrPiece
	}
	return s.piece(KindStatus, []byte{status})
}

// Searching seals the query the miner sends out.
func (s *Sealer) Searching(query string) ([]byte, error) {
	return s.search(append([]byte{PhaseSearching}, query...))
}

// Reading seals how many results the model reads.
func (s *Sealer) Reading(count int) ([]byte, error) {
	if count < 1 || count > MaxResults {
		return nil, ErrPiece
	}
	return s.search([]byte{PhaseReading, byte(count)})
}

func (s *Sealer) search(payload []byte) ([]byte, error) {
	if !validSearch(payload) {
		return nil, ErrPiece
	}
	return s.piece(KindSearch, payload)
}

func validSearch(payload []byte) bool {
	if len(payload) < 2 {
		return false
	}
	switch rest := payload[1:]; payload[0] {
	case PhaseSearching:
		return utf8.Valid(rest) && utf8.RuneCount(rest) <= MaxQueryRunes && !bytes.ContainsFunc(rest, func(r rune) bool {
			return unicode.IsControl(r) || r == 0x2028 || r == 0x2029
		})
	case PhaseReading:
		return len(rest) == 1 && rest[0] >= 1 && rest[0] <= MaxResults
	}
	return false
}

// Text seals the beginning of the text, as much as one piece holds, and gives back the rest.
func (s *Sealer) Text(text string) (frame []byte, rest string, err error) {
	if text == "" || !utf8.ValidString(text) {
		return nil, text, ErrPiece
	}
	cut := len(text)
	if cut > MaxPayload {
		for cut = MaxPayload; !utf8.RuneStart(text[cut]); cut-- {
		}
	}
	part := []byte(text[:cut])
	if frame, err = s.piece(KindText, part); err != nil {
		return nil, text, err
	}
	s.text.add(part)
	return frame, text[cut:], nil
}

// End seals the length and the hash of all the text of the run, which is then over.
func (s *Sealer) End() ([]byte, error) { return s.last(KindEnd, s.text.statement()) }

// Abandon says that the words of the run are withdrawn. The run is then over.
func (s *Sealer) Abandon() ([]byte, error) { return s.last(KindAbandoned, nil) }

func (s *Sealer) last(kind byte, payload []byte) ([]byte, error) {
	frame, err := s.piece(kind, payload)
	s.over = s.over || err == nil
	return frame, err
}

// Piece is an opened piece.
type Piece struct {
	Kind    byte
	Payload []byte
	Restart bool // the first piece of a run that replaces an earlier one: forget the words before it
}

// Search reads a KindSearch piece: the query while the miner searches, then the number of results it
// reads. The query is one short line and nothing more is known of it: a miner can write any words, so
// it goes through websearch.Query before anyone is shown it.
func (p Piece) Search() (query string, results int) {
	if p.Kind != KindSearch {
		return "", 0
	}
	if p.Payload[0] == PhaseSearching {
		return string(p.Payload[1:]), 0
	}
	return "", int(p.Payload[1])
}

// Opener opens the pieces in the strict order of their sealing. A run may be replaced by a new one,
// never taken up again. A refused frame leaves the opener as it was. An opener serves one goroutine.
type Opener struct {
	key     []byte
	binding []byte
	seen    [][RunSize]byte
	run     *runSeal
	next    uint32
	over    bool
	text    written
}

// NewOpener waits for the first run of a job.
func NewOpener(key []byte, job, miner string) (*Opener, error) {
	if err := checkNames(key, job, miner); err != nil {
		return nil, err
	}
	return &Opener{key: bytes.Clone(key), binding: bind(labelPiece, job, miner)}, nil
}

// Position is what to ask the relay for next: the run, empty before the first piece, and the
// number of its next piece.
func (o *Opener) Position() (run string, next uint32) {
	if o.run == nil {
		return "", 0
	}
	return hex.EncodeToString(o.run.run[:]), o.next
}

// Open opens the next piece.
func (o *Opener) Open(frame []byte) (Piece, error) {
	id, seq, err := ParseFrame(frame)
	if err != nil {
		return Piece{}, err
	}
	run, next, text := o.run, o.next, o.text
	fresh := run == nil || run.run != id
	if fresh {
		if slices.Contains(o.seen, id) || len(o.seen) >= MaxRuns {
			return Piece{}, ErrOrder
		}
		if run, err = newRunSeal(o.key, o.binding, id); err != nil {
			return Piece{}, err
		}
		next, text = 0, newWritten()
	}
	if seq != next || seq >= MaxPieces || (o.over && !fresh) {
		return Piece{}, ErrOrder
	}
	plain, err := run.open(seq, frame[headerSize:])
	if err != nil {
		return Piece{}, err
	}
	kind, payload, err := readPiece(plain)
	if err != nil {
		return Piece{}, err
	}
	switch kind {
	case KindStatus:
		if len(payload) != 1 || payload[0] < StatusAccepted || payload[0] > StatusWriting {
			return Piece{}, ErrPiece
		}
	case KindText:
		if len(payload) == 0 || !utf8.Valid(payload) {
			return Piece{}, ErrPiece
		}
		text.add(payload)
	case KindEnd:
		if !bytes.Equal(payload, text.statement()) {
			return Piece{}, ErrPiece
		}
	case KindAbandoned:
		if len(payload) != 0 {
			return Piece{}, ErrPiece
		}
	case KindSearch:
		if !validSearch(payload) {
			return Piece{}, ErrPiece
		}
	}
	piece := Piece{Kind: kind, Payload: payload, Restart: fresh && o.run != nil}
	if fresh {
		o.seen = append(o.seen, id)
	}
	o.run, o.next, o.text = run, next+1, text
	o.over = kind == KindEnd || kind == KindAbandoned
	return piece, nil
}
