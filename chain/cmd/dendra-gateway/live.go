package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The words of an answer, shown to its reader while the miner writes them (format: cmd/internal/live; the relay's side:
// cmd/dendra-relay/live.go; the miner's: cmd/dendra-miner/live.go). Only a free question that asks for them gets them.
//
// They are a preview. What is billed, paid, checked and remembered is the sealed answer, which waitResults opens as if
// nobody listened. When it comes, the words on the screen are completed to it, or replaced by it.

const (
	liveParam = "dendra_stream" // the field of the request, with the value "live"

	livePace  = 400 * time.Millisecond // between two content checks,
	liveShare = 10                     // each followed by this many times what it took
	liveBeat  = 15 * time.Second       // a line at least this often, or a proxy or a page gives the connection up
	liveTries = 3                      // failed reads of the pieces in a row
	liveStall = 10 * time.Second       // for a reader that does not take one line

	liveComment = ": the answer is on its way\n\n"
)

// livePhases are the names of the states a miner can be in. The page reads them.
var livePhases = map[byte]string{live.StatusAccepted: "accepted", live.StatusReasoning: "reasoning", live.StatusWriting: "writing"}

// liveVerdict says whether all the words shown before the sealed answer were its beginning, those of a withdrawn run
// included: a person read them.
type liveVerdict struct {
	Matches bool `json:"matches"`
}

// liveEvent is a change that is not a word.
type liveEvent struct {
	Event  string `json:"event"`
	Phase  string `json:"phase,omitempty"`
	Reason string `json:"reason,omitempty"`

	// With the event "search": the query while the miner searches, or how many results the model reads.
	Query   string `json:"query,omitempty"`
	Results int    `json:"results,omitempty"`

	// With the event "kept", which is the first one: the value that takes this reply up again (resume.go).
	Resume string `json:"resume,omitempty"`
}

type liveChunk struct {
	sseChunk
	Dendra struct {
		Live liveEvent `json:"live"`
	} `json:"dendra"`
}

// liveReply is the open reply to one live question. The status 200 leaves when the miner is handed the question; until
// then the reply has not begun, and an error keeps its own status.
type liveReply struct {
	w     http.ResponseWriter
	asked context.Context // of the request: ends with its connection
	ctx   context.Context // ends with the reply, or with the reader when it is not kept
	leave context.CancelFunc
	check func(text string) bool // the content check: true refuses the text
	logf  func(string, ...any)
	limit int // bytes of text shown before the sealed answer
	cors  string
	jid   string
	miner string

	search *searchAsk // nil: the reader asked for no search, and the words are shown as they come

	keeper *replyKeeper // resume.go

	mu      sync.Mutex
	kept    *keptReply  // nil: this reply cannot be taken up again
	stay    func() bool // called when the reply is over: its connection is not closed any more by another reader
	sent    int         // the number of the last event
	begun   bool
	over    bool // the reply has ended
	gone    bool // the reader does not take the lines any more
	stopped bool // no word is shown any more before the sealed answer
	worded  bool // words were shown
	id      string
	model   string
	created int64

	text  string // the words of the run
	plain string // the same without their marks (search_marks.go), when a search was offered
	told  [2]int // the events of its searches, of each kind
	shown int    // the bytes of ready() on the reader's screen
	phase string // what the reader was last told of the miner
	whole bool   // the run is over, so its last word is whole

	earlier string // the longest words that a withdrawn run had on the screen
	mixed   bool   // two withdrawn runs did not begin alike, so one of them was not the answer

	next  time.Time
	timer *time.Timer
}

// liveReplyFor opens the live side of a question, or answers nil: not asked for, or not possible. A classifier is asked
// about a whole text and takes seconds, so with one the answer is replayed.
func (g *gateway) liveReplyFor(w http.ResponseWriter, r *http.Request, asked json.RawMessage, limit int64) *liveReply {
	var mode string
	if json.Unmarshal(asked, &mode) != nil || mode != "live" || g.cfg.guardModel != "" {
		return nil
	}
	ctx, leave := context.WithCancel(context.WithoutCancel(r.Context()))
	return &liveReply{w: w, asked: r.Context(), ctx: ctx, leave: leave, logf: g.logf, limit: int(8*limit) + 1<<10, cors: g.cfg.corsOrigin, keeper: g.keeper,
		check: func(text string) bool { return g.filter != nil && g.filter.screenOutput(text).blocked }}
}

// with is the gateway for one live question: its job engine tells the reply what the miner writes.
func (l *liveReply) with(g *gateway) *gateway {
	jobs, ok := g.jobs.(*networkJobs)
	if l == nil || !ok {
		return g
	}
	copyGateway, copyJobs := *g, *jobs
	copyJobs.reply = l
	copyGateway.jobs = &copyJobs
	return &copyGateway
}

// follow begins the reply and shows the words of the miner that was handed the question, until stop.
func (l *liveReply) follow(relay *relayClient, sub *submission) (stop func()) {
	if l == nil || len(sub.committee) == 0 || len(sub.undelivered) > 0 {
		return func() {}
	}
	miner := sub.committee[0]
	key := sub.keys[miner]
	opener, err := live.NewOpener(key, sub.jid, miner)
	if err != nil {
		l.logf("job %s: no live words: %v", sub.jid, err)
		return func() {}
	}
	l.jid, l.miner = sub.jid, miner
	l.begin(sub.servedModel)
	ctx, stop := context.WithCancel(l.ctx)
	go func() {
		l.tell(l.read(ctx, relay, sub.jid+"__"+miner, live.Token(key, sub.jid, miner), opener))
	}()
	return stop
}

// tell writes in the journal why no more words are shown, without one of them.
func (l *liveReply) tell(why string) {
	if why != "" {
		l.logf("job %s: live words stopped: %s. The answer is not affected.", l.jid, why)
	}
}

// read takes the pieces from the relay in their order. It answers why it stopped, "" when there is nothing to say: the
// job is over, or this relay keeps no pieces for it.
func (l *liveReply) read(ctx context.Context, relay *relayClient, name, token string, opener *live.Opener) string {
	for failed := 0; ctx.Err() == nil; {
		started := time.Now()
		run, from := opener.Position()
		got, status, held := relay.pieces(ctx, name, token, run, from)
		switch {
		case ctx.Err() != nil:
			return ""
		case status == http.StatusOK:
			failed = 0
		case status == 0 || status == http.StatusTooManyRequests || status >= 500:
			if failed++; failed == liveTries {
				return "the relay does not answer"
			}
		default:
			return ""
		}
		for _, frame := range got.Pieces {
			piece, err := opener.Open(frame)
			if err != nil {
				l.quiet()
				return err.Error()
			}
			if why := l.take(piece); why != "" {
				return why
			}
		}
		if got.Closed && len(got.Pieces) == 0 {
			return ""
		}
		select {
		case <-ctx.Done():
		case <-time.After(relayPause(started, held)):
		}
	}
	return ""
}

// begin sends the status 200 and the first lines.
func (l *liveReply) begin(model string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if model == "" {
		model = modelID
	}
	l.begun, l.model, l.id, l.created = true, model, "chatcmpl-"+randHex(12), time.Now().Unix()
	eventStream(l.w, l.cors)
	l.first()
	l.status(live.StatusAccepted)
	go l.beat()
}

// eventStream sends the status 200 and the headers of a reply that comes event by event. Its connection ends with it:
// net/http keeps the last bytes read and written on an idle one, here the words and the value that takes them up again.
func eventStream(w http.ResponseWriter, cors string) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "close")
	if cors != "" {
		h.Set("Access-Control-Allow-Origin", cors)
	}
	w.WriteHeader(http.StatusOK)
}

// first sends the first event. It alone holds the value that takes the reply up again, when the reply is kept.
func (l *liveReply) first() {
	seat, cut := context.WithCancel(context.Background())
	var value string
	if l.kept, value = l.keeper.open(keptRoom(l.limit), cut); l.kept == nil {
		cut()
		l.unkept()
		l.words(chunkDelta{Role: "assistant"}, nil)
		return
	}
	l.stay = context.AfterFunc(seat, func() { // another reader took the reply up
		closeConn(l.asked)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.gone = true
	})
	c := liveChunk{sseChunk: l.chunk(chunkDelta{Role: "assistant"}, nil)}
	c.Dendra.Live = liveEvent{Event: "kept", Resume: value}
	l.data(c)
}

// unkept ties the reply to its reader: nobody else can read the words that the miner still writes.
func (l *liveReply) unkept() {
	l.kept = nil
	if l.asked != nil {
		context.AfterFunc(l.asked, l.leave)
	}
	if l.gone {
		l.leave()
	}
}

// beat keeps the connection open while the miner says nothing.
func (l *liveReply) beat() {
	tick := time.NewTicker(liveBeat)
	defer tick.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-tick.C:
			l.mu.Lock()
			l.write(liveComment)
			l.mu.Unlock()
		}
	}
}

// take applies one piece. It answers why nothing more is shown, "" otherwise.
func (l *liveReply) take(p live.Piece) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if p.Restart {
		if l.shown > 0 {
			l.withdraw(l.ready()[:l.shown])
			l.keeper.withdraw(l.kept)
			l.event(liveEvent{Event: "restart", Reason: "new_run"})
		}
		l.text, l.plain, l.told, l.shown, l.whole, l.phase = "", "", [2]int{}, 0, false, ""
	}
	switch p.Kind {
	case live.KindStatus:
		l.status(p.Payload[0])
	case live.KindText:
		if len(l.text)+len(p.Payload) > l.limit {
			l.stopped = true
			return "longer than the answer may be"
		}
		if l.phase != livePhases[live.StatusWriting] { // the words themselves may wait for the check
			l.status(live.StatusWriting)
		}
		l.text += string(p.Payload)
		l.unmark()
	case live.KindSearch:
		l.searching(p)
	case live.KindEnd:
		l.whole = true
		l.unmark()
	case live.KindAbandoned: // what is on the screen goes with the next run, or with the sealed answer
		if l.search.offered() {
			l.plain = l.plain[:l.shown]
		} else {
			l.text = l.text[:l.shown]
		}
	}
	return l.release()
}

// ready is the text of the run that may be shown.
func (l *liveReply) ready() string {
	if l.search.offered() {
		return l.plain
	}
	return l.text
}

// unmark reads the whole text again, which a miner can ask for a thousand times: not once nothing more is shown.
func (l *liveReply) unmark() {
	if l.search.offered() && !l.stopped {
		l.plain = plainMarks(l.text, l.whole)
	}
}

// searching tells what the miner searches, or how many results its model reads. The miner can write any words there, so the
// query is made again. The caller holds the lock.
func (l *liveReply) searching(p live.Piece) {
	raw, results := p.Search()
	told := &l.told[min(results, 1)]
	if *told++; !l.search.offered() || l.stopped || *told > websearch.MaxRounds {
		return
	}
	e := liveEvent{Event: "search", Phase: "reading", Results: results}
	if results == 0 {
		e.Phase = "searching"
		e.Query, _ = websearch.Query(raw, l.search.refuses)
	}
	l.phase = "" // the words that follow are announced again
	l.event(e)
}

// quiet shows nothing more before the sealed answer.
func (l *liveReply) quiet() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
}

// release shows the whole words that are not on the screen yet, once all the text up to them has passed the content
// check. The caller holds the lock.
func (l *liveReply) release() string {
	text := l.ready()
	end := len(text)
	if !l.whole {
		end = wholeWords(text)
	}
	if l.over || l.stopped || end <= l.shown {
		return ""
	}
	if wait := time.Until(l.next); wait > 0 {
		if l.timer == nil {
			l.timer = time.AfterFunc(wait, func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.timer = nil
				l.tell(l.release())
			})
		}
		return ""
	}
	started := time.Now()
	refused := l.check(text[:end])
	l.next = time.Now().Add(max(livePace, liveShare*time.Since(started)))
	if refused {
		// Not the end of the job: the sealed answer has its own check, and the reader is told then.
		l.stopped = true
		return "the content check refused them"
	}
	l.words(chunkDelta{Content: text[l.shown:end]}, nil)
	l.shown, l.worded = end, true
	return ""
}

// isBegun says that the status has left: what follows can only be told inside the reply.
func (l *liveReply) isBegun() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.begun
}

// withdraw remembers the words of a run that another one replaces. Runs that begin alike leave the longest of them.
func (l *liveReply) withdraw(words string) {
	if len(words) < len(l.earlier) {
		words, l.earlier = l.earlier, words
	}
	l.mixed = l.mixed || !strings.HasPrefix(words, l.earlier)
	l.earlier = words
}

// matches compares every word that was shown with the sealed answer, and names in the journal the miner whose words were
// something else. One line proves nothing, since an honest miner that starts again may write another text. A miner that
// comes back in these lines may be showing people a text that no judge sees. The caller holds the lock.
func (l *liveReply) matches(answer string) bool {
	if !l.mixed && strings.HasPrefix(answer, l.earlier) && strings.HasPrefix(answer, l.ready()[:l.shown]) {
		return true
	}
	l.logf("job %s: miner %s showed words that were not the beginning of its sealed answer", l.jid, l.miner)
	return false
}

// finish ends the reply with the sealed answer, which has passed the content check whole.
func (l *liveReply) finish(answer, reason string, use usage, meta *dendraMeta) {
	l.mu.Lock()
	defer l.mu.Unlock()
	matches := l.matches(answer)
	rest, follows := strings.CutPrefix(answer, l.ready()[:l.shown])
	if !follows {
		l.keeper.withdraw(l.kept)
		l.event(liveEvent{Event: "restart", Reason: "differs"})
		rest = answer
	}
	for runes := []rune(rest); len(runes) > 0; { // in parts of the size streamAnswer sends
		part := min(64, len(runes))
		l.words(chunkDelta{Content: string(runes[:part])}, nil)
		runes = runes[part:]
	}
	l.words(chunkDelta{}, &reason)
	if l.worded {
		meta.ServedAs["stream"], meta.Live = "live", &liveVerdict{Matches: matches}
	}
	l.data(sseTail{ID: l.id, Object: "chat.completion.chunk", Created: l.created, Model: l.model, Choices: []any{}, Usage: use, Dendra: meta})
	l.send([]byte("[DONE]"))
	l.over = true
}

// fail ends the reply without an answer. The object is the body the error has when it comes with its own status. refused
// says that a content check kept the answer, the gateway's or the miner's: the words are taken back from a reader who
// comes again. withheld is the sealed answer when the check was the gateway's.
func (l *liveReply) fail(object map[string]any, refused bool, withheld string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if withheld != "" {
		l.matches(withheld)
	}
	if refused {
		l.keeper.withdraw(l.kept)
	}
	l.data(object)
	l.over = true
}

// close is called when the handler returns: nothing may be written after it.
func (l *liveReply) close() {
	if l == nil {
		return
	}
	l.leave()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over = true
	if l.stay != nil {
		l.stay()
	}
	l.keeper.end(l.kept)
	if l.timer != nil {
		l.timer.Stop()
	}
	if l.begun && !l.gone {
		_ = http.NewResponseController(l.w).SetWriteDeadline(time.Time{})
	}
}

func (l *liveReply) chunk(delta chunkDelta, finish *string) sseChunk {
	return sseChunk{ID: l.id, Object: "chat.completion.chunk", Created: l.created, Model: l.model,
		Choices: []sseChoice{{Delta: delta, FinishReason: finish}}}
}

func (l *liveReply) words(delta chunkDelta, finish *string) { l.data(l.chunk(delta, finish)) }

func (l *liveReply) status(state byte) {
	l.phase = livePhases[state]
	l.event(liveEvent{Event: "status", Phase: l.phase})
}

func (l *liveReply) event(e liveEvent) {
	c := liveChunk{sseChunk: l.chunk(chunkDelta{}, nil)}
	c.Dendra.Live = e
	l.data(c)
}

func (l *liveReply) data(object any) {
	if raw, err := json.Marshal(object); err == nil {
		l.send(raw)
	}
}

// send numbers one event, keeps it for a reader who comes back, and shows it to the one who is there.
func (l *liveReply) send(event []byte) {
	if l.over {
		return
	}
	l.sent++
	if l.kept != nil && !l.keeper.add(l.kept, event) {
		l.unkept()
	}
	l.write(eventLine(l.sent, event))
}

// write sends one line. A reader that left, or that takes nothing for liveStall, gets no other one here. The job goes on
// without them, and so does what is kept for them. The caller holds the lock.
func (l *liveReply) write(line string) {
	if l.over || l.gone {
		return
	}
	if writeLine(l.w, line) != nil {
		l.gone = true
		if l.kept == nil {
			l.leave()
		}
	}
}

func writeLine(w http.ResponseWriter, line string) error {
	control := http.NewResponseController(w)
	_ = control.SetWriteDeadline(time.Now().Add(liveStall))
	if _, err := w.Write([]byte(line)); err != nil {
		return err
	}
	return control.Flush()
}
