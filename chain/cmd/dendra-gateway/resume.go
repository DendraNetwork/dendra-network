package main

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// An answer that waits for its reader. A phone suspends a page a few seconds after its reader looks at something else, and
// the connection dies while the miner still writes. So the gateway keeps the events of a live reply (live.go), and the page
// that asked takes them up again from the first one it has not seen, with the value that its first event gave.
//
// They are kept in memory alone, until keptFor after the end of the reply. Each is sealed under a key drawn from that value.
// The gateway holds the key while the reply is written and lets go of it at the end, and it finds a reply by the hash of the
// value: the memory of the gateway alone does not open the answer of a reply that is over, whether its miner is paid or not
// (job.go::books), once its connection is closed (live.go::eventStream). No line of the journal, no error and no file holds
// the value.

const (
	resumePath = "/v1/chat/resume"
	resumeBody = 1 << 10 // bytes of a request
	resumeSize = 32      // bytes of the value

	keptFor     = 15 * time.Minute
	keptBytes   = 64 << 20 // of all the replies
	keptReplies = 512
	keptEvent   = 64 // bytes counted for an event beside its text

	labelKept = "dendra/kept-reply/v1"
)

// keptRoom is the most that the events of one reply may take, from the bytes of text that it may show (liveReply.limit). An
// event holds one word at least and some 300 bytes around it, and the last block can hold what a search read.
func keptRoom(limit int) int { return 48*limit + 128<<10 }

// replyKeeper holds the replies that can be taken up again. A nil one keeps nothing.
type replyKeeper struct {
	maxBytes, maxReplies int
	keepFor              time.Duration

	mu   sync.Mutex
	kept map[[sha256.Size]byte]*keptReply
	used int // the bytes of all of them
}

// keptReply is one reply. The lock of its keeper protects it.
type keptReply struct {
	id     [sha256.Size]byte
	room   int         // bytes counted for it: the most it may take while it is written, what it takes once it is over
	size   int         // bytes of its events
	events [][]byte    // sealed, in their order; nil for one that was withdrawn
	key    cipher.AEAD // nil once the reply is over
	ended  time.Time   // zero while it is written
	expiry *time.Timer
	gone   bool               // it is not kept any more
	news   chan struct{}      // closed at the next change
	cut    context.CancelFunc // ends the connection of its reader
}

func newReplyKeeper() *replyKeeper {
	return &replyKeeper{maxBytes: keptBytes, maxReplies: keptReplies, keepFor: keptFor, kept: map[[sha256.Size]byte]*keptReply{}}
}

// keptKey is what a value gives: the name of its reply and the key of its events.
func keptKey(value []byte) (id [sha256.Size]byte, key cipher.AEAD, err error) {
	key, err = seal.AESGCM(seal.HKDFSHA256Key(value, []byte(labelKept)))
	return sha256.Sum256(value), key, err
}

// keptNonce is the number of the event: a key seals one reply, and each number once.
func keptNonce(number int) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[4:], uint64(number))
	return nonce
}

// open begins a reply and gives the value that takes it up again. It answers nil when there is no room, even without the
// replies that are over: one that is being written is never dropped for another.
func (k *replyKeeper) open(room int, cut context.CancelFunc) (*keptReply, string) {
	if k == nil {
		return nil, ""
	}
	value := make([]byte, resumeSize)
	if _, err := rand.Read(value); err != nil {
		return nil, ""
	}
	id, key, err := keptKey(value)
	if err != nil {
		return nil, ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	written, bytes := 0, room
	for _, r := range k.kept {
		if r.ended.IsZero() {
			written, bytes = written+1, bytes+r.room
		}
	}
	if written >= k.maxReplies || bytes > k.maxBytes {
		return nil, ""
	}
	for len(k.kept) >= k.maxReplies || k.used+room > k.maxBytes {
		var oldest *keptReply
		for _, r := range k.kept {
			if !r.ended.IsZero() && (oldest == nil || r.ended.Before(oldest.ended)) {
				oldest = r
			}
		}
		k.forget(oldest)
	}
	r := &keptReply{id: id, room: room, key: key, news: make(chan struct{}), cut: cut}
	k.kept[id] = r
	k.used += room
	return r, hex.EncodeToString(value)
}

// add keeps the next event. false: the reply is not kept any more, because its reader dropped it or because it is too long.
func (k *replyKeeper) add(r *keptReply, event []byte) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if r.gone {
		return false
	}
	sealed := r.key.Seal(nil, keptNonce(len(r.events)+1), event, nil)
	if r.size += len(sealed) + keptEvent; r.size > r.room {
		k.forget(r)
		return false
	}
	r.events = append(r.events, sealed)
	r.tell()
	return true
}

// withdraw lets go of all that the reader was shown, but for the first event: what the gateway took back is not given again.
// The numbers stay taken.
func (k *replyKeeper) withdraw(r *keptReply) {
	if r == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for n := 1; n < len(r.events); n++ {
		r.size -= len(r.events[n])
		r.events[n] = nil
	}
}

// end is told that no event follows.
func (k *replyKeeper) end(r *keptReply) {
	if r == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if r.gone || !r.ended.IsZero() {
		return
	}
	r.key, r.ended = nil, time.Now()
	k.used -= r.room - r.size
	r.room = r.size
	r.expiry = time.AfterFunc(k.keepFor, func() { k.drop(r) })
	r.tell()
}

// drop lets go of a reply.
func (k *replyKeeper) drop(r *keptReply) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.forget(r)
}

// forget is drop for a caller that holds the lock.
func (k *replyKeeper) forget(r *keptReply) {
	if r.gone {
		return
	}
	r.gone, r.key, r.events = true, nil, nil
	delete(k.kept, r.id)
	k.used -= r.room
	if r.expiry != nil {
		r.expiry.Stop()
	}
	r.tell()
}

func (r *keptReply) tell() {
	close(r.news)
	r.news = make(chan struct{})
}

// find gives the reply of a value and the key of its events, or nil. A value that is not one costs the same work as another.
func (k *replyKeeper) find(text string) (*keptReply, cipher.AEAD) {
	value, err := hex.DecodeString(text)
	if err != nil || len(value) != resumeSize {
		value = make([]byte, resumeSize)
	}
	id, key, err := keptKey(value)
	if k == nil || err != nil {
		return nil, nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.kept[id], key
}

// seat gives the reply to a new reader, and ends the connection of the one before. It answers the number of the next event.
func (k *replyKeeper) seat(r *keptReply, cut context.CancelFunc) int {
	k.mu.Lock()
	before, following := r.cut, len(r.events)+1
	r.cut = cut
	k.mu.Unlock()
	before()
	return following
}

// next is the first event from a number on that was not withdrawn, with its number. nil: there is none yet, and news closes
// when there may be. over says that none will come, and gone that the reply is not kept any more.
func (k *replyKeeper) next(r *keptReply, from int) (event []byte, number int, news <-chan struct{}, over, gone bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for n := from; n <= len(r.events); n++ {
		if r.events[n-1] != nil {
			return r.events[n-1], n, nil, false, false
		}
	}
	return nil, 0, r.news, !r.ended.IsZero(), r.gone
}

// handleResume serves resumePath. Unlike a question it takes no token: the value is worth one, for this reply alone.
func (g *gateway) handleResume(w http.ResponseWriter, r *http.Request) {
	if !isJSONBody(r.Header.Get("Content-Type")) {
		g.freeError(w, 415, "unsupported_media_type", "unsupported media type: send Content-Type: application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, resumeBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		g.freeError(w, 413, "payload_too_large", "payload too large")
		return
	}
	var ask struct {
		Resume json.RawMessage `json:"resume"`
		From   int64           `json:"from"` // the first event wanted
		Drop   bool            `json:"drop"` // the reader does not want the answer any more
	}
	if err != nil || json.Unmarshal(body, &ask) != nil {
		g.freeError(w, 400, "invalid_json", "send a JSON object with resume, a text, and from, a whole number")
		return
	}
	bodyRead(w)
	var value string
	_ = json.Unmarshal(ask.Resume, &value) // what is not a text is not a value
	// The slots are not those of the questions: who has no token cannot hold these back. They are taken once the request is
	// whole: one that never ends would keep every reader from his answer.
	keys, caps := g.bodyKeys(r)
	if !g.resumes.take(keys, caps, 4*g.cfg.freeMaxInflight) {
		g.freeError(w, 503, "free_busy", "[Free tier] too many answers are being asked for again from here now (please retry).")
		return
	}
	reply, key := g.keeper.find(value)
	g.resumes.give(keys)
	if reply == nil {
		g.freeError(w, 404, "answer_not_kept", "[Dendra] this answer cannot be taken up again: it is not kept any more, or never was.")
		return
	}
	if ask.Drop {
		g.keeper.drop(reply)
		g.writeJSON(w, 200, map[string]any{"dropped": true})
		return
	}
	g.giveAgain(w, r, reply, key, int(min(max(ask.From, 1), 1<<30)))
}

// giveAgain sends the events of a reply from a number on, then those that are still to come. A number past the next event is
// the next one.
func (g *gateway) giveAgain(w http.ResponseWriter, r *http.Request, reply *keptReply, key cipher.AEAD, from int) {
	reading, leave := context.WithCancel(r.Context())
	defer leave()
	seat, cut := context.WithCancel(context.Background())
	stay := context.AfterFunc(seat, func() { // another reader took the reply up, and this one may be stuck in a line
		leave()
		closeConn(r.Context())
	})
	defer stay()
	from = min(from, g.keeper.seat(reply, cut))
	eventStream(w, g.cfg.corsOrigin)
	if http.NewResponseController(w).Flush() != nil {
		return
	}
	defer func() { _ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) }()
	beat := time.NewTicker(liveBeat)
	defer beat.Stop()
	for reading.Err() == nil {
		sealed, number, news, over, gone := g.keeper.next(reply, from)
		if sealed != nil {
			event, err := key.Open(nil, keptNonce(number), sealed, nil)
			if err != nil || writeLine(w, eventLine(number, event)) != nil {
				break
			}
			from = number + 1
			continue
		}
		if gone {
			break
		}
		if over {
			return
		}
		select {
		case <-reading.Done():
		case <-news:
		case <-beat.C:
			if writeLine(w, liveComment) != nil {
				panic(http.ErrAbortHandler)
			}
		}
	}
	panic(http.ErrAbortHandler) // closes the connection: the reply did not end here
}

// eventLine is one event as it leaves. A connection can die inside it, so a page keeps a number once it has the whole data
// line below, never before.
func eventLine(number int, event []byte) string {
	return "id: " + strconv.Itoa(number) + "\ndata: " + string(event) + "\n\n"
}

// connKey is the key of the connection in the context of its requests.
type connKey struct{}

// withConn lets a reply that is taken up elsewhere close the connection it was on: its handler is still at the job then, and
// cannot return (http.Server.ConnContext).
func withConn(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, c)
}

// closeConn closes the connection of a request, which also ends a write under way.
func closeConn(ctx context.Context) {
	if c, ok := ctx.Value(connKey{}).(net.Conn); ok {
		c.Close()
	}
}
