package main

// The pieces of an answer that is still being written (format: cmd/internal/live). The miner posts
// them, the client that made the request reads them, and the relay forgets them a few minutes later.
//
// They live in memory and nowhere else: not on disk, not in /list, not in the counters of /stats.
// They have their own lock and their own request window, so a talkative miner can neither slow a
// deposit nor use up the window its paid answer needs.

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// stream is the pieces of one request. Only the current run is kept; the earlier ones still count
// in the totals.
type stream struct {
	hash     string // of the token, as the stored request carries it
	client   string // the address that paid for the job, "" for a request stored with the relay token
	opened   float64
	answered float64 // when the sealed answer was stored, 0 before
	runs     [][live.RunSize]byte
	frames   [][]byte
	pieces   int
	bytes    int
	credit   float64 // pieces that may come now
	credited float64
}

type liveBook struct {
	mu      sync.Mutex
	streams map[string]*stream
	rate    map[string][]float64
}

func newLiveBook() *liveBook {
	return &liveBook{streams: map[string]*stream{}, rate: map[string][]float64{}}
}

// liveRefusal is a refusal of the route: a status, a word, and the piece expected next for "seq".
type liveRefusal struct {
	code int
	word string
	next int
}

// requestedStream is the token hash a request carries, "" when it asks for no pieces.
func requestedStream(body []byte) string {
	var doc map[string]json.RawMessage
	var hash string
	if json.Unmarshal(body, &doc) != nil || json.Unmarshal(doc[live.BodyField], &hash) != nil {
		return ""
	}
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != hash {
		return ""
	}
	return hash
}

// open makes room for the pieces of a request, or answers nil: the request is then stored as usual
// and the client gets its answer whole. The requests of the gateway keep most of the room, and one
// paying client takes a few places at most, since a request nobody can answer holds its place until
// the end.
func (b *liveBook) open(key, hash, client string, now float64) *stream {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep(now)
	if b.streams[key] != nil || len(b.streams) >= live.MaxStreams {
		return nil
	}
	signed, same := 0, 0
	for _, st := range b.streams {
		if st.client != "" {
			signed++
		}
		if st.client == client {
			same++
		}
	}
	if client != "" && (signed >= live.MaxStreams-live.ReservedStreams || same >= live.StreamsPerClient) {
		return nil
	}
	st := &stream{hash: hash, client: client, opened: now, credit: live.PieceBurst, credited: now}
	b.streams[key] = st
	return st
}

// openPieces makes room for the pieces of a request that is about to be stored: before, so that the
// miner the deposit wakes finds it. A request the relay already holds opens nothing, or a client
// would keep its place for ever by sending the same bytes again.
func (s *relay) openPieces(key string, body []byte, payer string, token bool) *stream {
	hash := requestedStream(body)
	if hash == "" || s.get("req", key) != nil || s.get("res", key) != nil {
		return nil
	}
	if token {
		payer = ""
	}
	return s.live.open(key, hash, payer, s.now())
}

// drop takes back a place whose request could not be stored.
func (b *liveBook) drop(key string, st *stream) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st != nil && b.streams[key] == st {
		delete(b.streams, key)
	}
}

func (b *liveBook) answered(key string, now float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.streams[key]; st != nil && st.answered == 0 {
		st.answered = now
	}
}

// sweep forgets the streams whose time is over. The caller holds the lock.
func (b *liveBook) sweep(now float64) {
	for key, st := range b.streams {
		if now-st.opened > live.StreamLife.Seconds() || st.answered != 0 && now-st.answered > live.StreamAfterlife.Seconds() {
			delete(b.streams, key)
		}
	}
}

// forget is the sweep of an ordinary deposit: the pieces of an answer go in time even if nobody asks
// for a stream any more.
func (b *liveBook) forget(now float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep(now)
}

// allowed is the window of the route for one address, reads and writes together.
func (b *liveBook) allowed(ip string, now float64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return withinWindow(b.rate, ip, now, live.WindowRequests, live.WindowSeconds)
}

// find is the stream of a key for the holder of its token. Nothing of the stream is read or changed
// before the token is known to be the right one. The caller holds the lock.
func (b *liveBook) find(key, token string, now float64) (*stream, *liveRefusal) {
	b.sweep(now)
	st := b.streams[key]
	if st == nil {
		return nil, &liveRefusal{code: http.StatusNotFound, word: live.ErrorStream}
	}
	hash, _ := live.TokenHash(token)
	if subtle.ConstantTimeCompare([]byte(hash), []byte(st.hash)) != 1 {
		return nil, &liveRefusal{code: http.StatusForbidden, word: live.ErrorToken}
	}
	return st, nil
}

// add stores the next piece and answers the number of the one after it. The same bytes again are
// answered the same way: a miner whose first answer was lost asks again.
func (b *liveBook) add(key, token string, frame []byte, now float64) (int, *liveRefusal) {
	run, seq, err := live.ParseFrame(frame)
	if err != nil {
		return 0, &liveRefusal{code: http.StatusRequestEntityTooLarge, word: live.ErrorFrame}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st, refusal := b.find(key, token, now)
	if refusal != nil {
		return 0, refusal
	}
	if st.answered != 0 {
		return 0, &liveRefusal{code: http.StatusGone, word: live.ErrorClosed}
	}
	known := slices.Index(st.runs, run)
	fresh := known < 0
	next := len(st.frames)
	if fresh {
		next = 0
	}
	if !fresh && known == len(st.runs)-1 && int64(seq) < int64(next) && slices.Equal(st.frames[seq], frame) {
		return next, nil
	}
	if int64(seq) != int64(next) || !fresh && known != len(st.runs)-1 {
		return 0, &liveRefusal{code: http.StatusConflict, word: live.ErrorSeq, next: next}
	}
	if st.pieces >= live.MaxPieces || st.bytes+len(frame) > live.MaxStreamBytes || fresh && len(st.runs) >= live.MaxRuns {
		return 0, &liveRefusal{code: http.StatusInsufficientStorage, word: live.ErrorFull}
	}
	st.credit = min(live.PieceBurst, st.credit+max(0, now-st.credited)*live.PiecesPerSecond)
	st.credited = now
	if st.credit < 1 {
		return 0, &liveRefusal{code: http.StatusTooManyRequests, word: live.ErrorPace}
	}
	st.credit--
	if fresh {
		st.runs = append(st.runs, run)
		st.frames = nil
	}
	st.frames = append(st.frames, frame)
	st.pieces++
	st.bytes += len(frame)
	return next + 1, nil
}

// read answers the pieces from one on, as many as an answer may carry. A reader that names another
// run than the current one gets the current one from its start.
func (b *liveBook) read(key, token, run string, from uint64, now float64) (live.Reading, *liveRefusal) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := live.Reading{Pieces: [][]byte{}}
	st, refusal := b.find(key, token, now)
	if refusal != nil {
		return out, refusal
	}
	out.Closed = st.answered != 0
	if len(st.runs) > 0 {
		out.Run = hex.EncodeToString(st.runs[len(st.runs)-1][:])
	}
	if run == "" || run != out.Run {
		from = 0
	}
	from = min(from, uint64(len(st.frames)))
	size := len(`{"run":"","next":4294967295,"closed":false,"pieces":[]}`) + 2*live.RunSize
	for _, frame := range st.frames[from:] {
		size += base64.StdEncoding.EncodedLen(len(frame)) + len(`"",`)
		if size > live.MaxReadBytes {
			break
		}
		out.Pieces = append(out.Pieces, frame)
	}
	out.Next = uint32(from) + uint32(len(out.Pieces)) // #nosec G115 -- at most MaxPieces pieces are held
	return out, nil
}

// answerLive answers without counting: a counter that moves with the pieces would say when a miner
// writes.
func (s *relay) answerLive(w http.ResponseWriter, refusal *liveRefusal) {
	doc := map[string]any{"error": refusal.word}
	if refusal.word == live.ErrorSeq {
		doc["next"] = refusal.next
	}
	s.reply(w, refusal.code, mustJSON(doc))
}

// liveWindow is the first gate of the route. A refused address is told so before the token of the
// stream is read. The gateway reads up to MaxStreams answers from one address: what bounds it is the
// number of its streams, and the relay token takes it out of the window.
func (s *relay) liveWindow(w http.ResponseWriter, r *http.Request) bool {
	if s.carriesToken(r) || s.live.allowed(s.clientIP(r), s.now()) {
		return true
	}
	s.answerLive(w, &liveRefusal{code: http.StatusTooManyRequests, word: "rate limited"})
	return false
}

// postPiece is POST /live/<job>__<miner>.
func (s *relay) postPiece(w http.ResponseWriter, r *http.Request, key, query string) {
	if !s.liveWindow(w, r) {
		return
	}
	if query != "" {
		s.answerLive(w, &liveRefusal{code: http.StatusBadRequest, word: "a write takes no query parameter"})
		return
	}
	n, err := strconv.Atoi(r.Header.Get("Content-Length"))
	if err != nil || n < live.MinFrame || n > live.MaxFrame {
		s.answerLive(w, &liveRefusal{code: http.StatusRequestEntityTooLarge, word: live.ErrorFrame})
		return
	}
	frame := make([]byte, n)
	if _, err := io.ReadFull(r.Body, frame); err != nil {
		s.answerLive(w, &liveRefusal{code: http.StatusBadRequest, word: "body"})
		return
	}
	next, refusal := s.live.add(key, r.Header.Get(live.TokenHeader), frame, s.now())
	if refusal != nil {
		s.answerLive(w, refusal)
		return
	}
	s.waits.wake(piecesTopic(key))
	s.reply(w, http.StatusOK, mustJSON(map[string]any{"ok": true, "next": next}))
}

// readPieces is GET /live/<job>__<miner>?from=S&run=<hex>, held until there is a piece to give or
// the sealed answer is stored.
func (s *relay) readPieces(w http.ResponseWriter, r *http.Request, key, query string) {
	if !s.liveWindow(w, r) {
		return
	}
	run, from, ok := piecesAsked(query)
	if !ok {
		s.answerLive(w, &liveRefusal{code: http.StatusBadRequest, word: "/live reads `from`, a number, and `run`, 32 hex digits"})
		return
	}
	token := r.Header.Get(live.TokenHeader)
	reading, refusal := s.live.read(key, token, run, from, s.now())
	something := func() bool { return refusal != nil || reading.Closed || len(reading.Pieces) > 0 }
	held := false
	if n := s.wantedWait(r); n > 0 {
		held = something() || s.hold(r, piecesTopic(key), n, func() bool {
			reading, refusal = s.live.read(key, token, run, from, s.now())
			return something()
		})
	}
	if refusal != nil {
		s.answerLive(w, refusal)
		return
	}
	s.reply(w, http.StatusOK, mustJSON(reading), append(appliedWait(r, held), "Cache-Control", "no-store")...)
}

// piecesAsked reads the two parameters of the route, each at most once.
func piecesAsked(query string) (run string, from uint64, ok bool) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", 0, false
	}
	for name, given := range values {
		if len(given) != 1 {
			return "", 0, false
		}
		switch name {
		case "from":
			if from, err = strconv.ParseUint(given[0], 10, 32); err != nil {
				return "", 0, false
			}
		case "run":
			raw, err := hex.DecodeString(given[0])
			if err != nil || len(raw) != live.RunSize {
				return "", 0, false
			}
			run = hex.EncodeToString(raw)
		default:
			return "", 0, false
		}
	}
	return run, from, true
}
