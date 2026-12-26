package main

// The words of an answer, sent to the relay while the model writes them (format: cmd/internal/live; the relay's side:
// cmd/dendra-relay/live.go). Only a request that asks for them gets them.
//
// They are a preview. The sealed answer is made, deposited and committed as if nobody listened: the engine never waits
// for a piece, and a relay that refuses the pieces, or never answers, changes nothing for the paid work.

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

const (
	piecePace   = 400 * time.Millisecond             // between two pieces of words
	pieceFull   = 1 << 10                            // so many bytes go sooner,
	pieceFast   = time.Second / live.PiecesPerSecond // but no faster than the relay takes them
	pieceSlow   = time.Second                        // the pace of a very long answer,
	piecesQuick = 600                                // after so many pieces
	pieceIdle   = 10 * time.Second                   // without words, the status again: the miner is alive
	pieceTries  = 3                                  // in a row without an answer of the relay
	pieceLast   = 5 * time.Second                    // for the last words, once the job is over
	liveRetry   = 10 * time.Minute                   // before a relay without this route is asked again
)

var errLiveOver = errors.New("every piece is sent")

// liveAnswer is the live side of one job. The engine tells it the words, one goroutine seals and sends them.
type liveAnswer struct {
	post func(frame []byte) (status int, word string, err error)
	run  func() (*live.Sealer, error) // a new run
	off  func()                       // the relay does not know the route
	note func(why string)

	mu       sync.Mutex
	status   byte
	words    []byte  // told, not sealed yet
	phases   []phase // of a search, before the words (search_live.go)
	withdraw bool    // the words sealed so far are not the answer
	over     time.Time
	failed   bool          // over without an answer
	stopped  bool          // nothing goes any more, so nothing is kept
	wake     chan struct{} // holds one wake-up
}

// openLive starts the live side of a job, or answers nil when its request does not ask for it. The request carries the
// hash of a token that only the client and this miner can derive.
func (m *miner) openLive(jid string, k []byte, req object) *liveAnswer {
	asked := text(req[live.BodyField])
	if asked == "" || time.Now().Unix() < m.liveOff.Load() {
		return nil
	}
	token := live.Token(k, jid, m.id)
	if hash, _ := live.TokenHash(token); hash != asked {
		return nil
	}
	name, relay, key := jid+"__"+m.id, m.relayClient(), bytes.Clone(k)
	l := &liveAnswer{
		post: func(frame []byte) (int, string, error) { return relay.PostPiece(name, token, frame) },
		run:  func() (*live.Sealer, error) { return live.NewSealer(key, jid, m.id) },
		off:  func() { m.liveOff.Store(time.Now().Add(liveRetry).Unix()) },
		note: func(why string) {
			fmt.Fprintf(os.Stderr, "job %s: live words stopped: %s. The answer is not affected.\n", name, why)
		},
	}
	l.start(func() { clear(key) })
	return l
}

func (l *liveAnswer) start(done func()) {
	l.status, l.wake = live.StatusAccepted, make(chan struct{}, 1)
	go func() {
		defer done()
		if why := l.send(); why != "" {
			l.note(why)
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.stopped, l.words = true, nil
	}()
}

// tell is what the engine calls, nil when nobody asked.
func (l *liveAnswer) tell() enginepkg.Tell {
	if l == nil {
		return nil
	}
	return l.hear
}

func (l *liveAnswer) hear(stage enginepkg.Stage, words string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	switch stage {
	case enginepkg.Reasoning:
		l.status = live.StatusReasoning
	case enginepkg.Writing:
		l.status = live.StatusWriting
		l.words = append(l.words, words...)
	case enginepkg.Withdrawn:
		l.withdraw, l.words = true, nil
	}
	l.signal()
}

// end says that the job is over, with an answer or without one. What is still to be sent goes on without the caller.
func (l *liveAnswer) end(answered bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over, l.failed = time.Now(), !answered
	if l.failed {
		l.withdraw, l.words = true, nil
	}
	l.signal()
}

func (l *liveAnswer) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// late says that the time of the last words is over.
func (l *liveAnswer) late() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.over.IsZero() && time.Since(l.over) >= pieceLast
}

// sending is what the sender knows of its own pieces.
type sending struct {
	run    *live.Sealer
	worded bool // words were sealed in this run
	phased bool // a step of a search was sealed: the first status would hide it
	told   byte // the status the reader knows
	count  int  // the pieces of all the runs
	last   time.Time
	ended  bool
}

// next seals the piece that is due, or answers how long to wait for one.
func (l *liveAnswer) next(s *sending, now time.Time) (frame []byte, wait time.Duration, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	over := !l.over.IsZero()
	if l.withdraw {
		l.withdraw = false
		if s.worded {
			frame, err = s.run.Abandon()
			s.run, s.worded = nil, false
			return frame, 0, err
		}
	}
	if s.ended || over && l.failed {
		return nil, 0, errLiveOver
	}
	if s.run == nil {
		if s.run, err = l.run(); err != nil {
			return nil, 0, err
		}
		s.told = 0
	}
	if len(l.phases) > 0 {
		frame, err = l.nextPhase(s)
		return frame, 0, err
	}
	since := now.Sub(s.last)
	if len(l.words) > 0 {
		pace := piecePace
		switch {
		case over || !s.worded:
			pace = 0
		case s.count >= piecesQuick:
			pace = pieceSlow
		case len(l.words) >= pieceFull:
			pace = pieceFast
		}
		if since < pace {
			return nil, pace - since, nil
		}
		frame, rest, err := s.run.Text(string(l.words))
		l.words, s.worded, s.told = []byte(rest), true, live.StatusWriting
		return frame, 0, err
	}
	if over {
		s.ended = true
		frame, err = s.run.End()
		return frame, 0, err
	}
	if s.phased && l.status == live.StatusAccepted {
		return nil, pieceIdle, nil
	}
	if l.status != s.told || since >= pieceIdle {
		s.told = l.status
		frame, err = s.run.Status(l.status)
		return frame, 0, err
	}
	return nil, pieceIdle - since, nil
}

// send seals and sends the pieces until the job is over or the relay refuses them. It answers why it stopped early, ""
// when there is nothing to say. A piece the relay did not take goes again as it is, and the words told meanwhile wait for
// the next one.
func (l *liveAnswer) send() string {
	var s sending
	var frame []byte
	for tries := 0; ; {
		for frame == nil {
			var wait time.Duration
			var err error
			if frame, wait, err = l.next(&s, time.Now()); errors.Is(err, errLiveOver) {
				return ""
			} else if err != nil {
				return err.Error()
			}
			if frame != nil {
				s.count++
				break
			}
			select {
			case <-l.wake:
			case <-time.After(wait):
			}
		}
		s.last = time.Now()
		status, word, err := l.post(frame)
		pause := pieceSlow
		switch {
		case err == nil && status >= 200 && status < 300:
			frame, tries, pause = nil, 0, 0
		case err != nil || status >= 500 && status != http.StatusInsufficientStorage:
			if tries++; tries == pieceTries {
				return fmt.Sprintf("the relay did not take %d pieces in a row", tries)
			}
		case status == http.StatusTooManyRequests:
			tries, pause = 0, piecePace
			if word != live.ErrorPace { // the window of the address is full: its paid answers go first
				pause = live.WindowSeconds * time.Second
			}
		case status == http.StatusGone:
			return "" // the answer is there
		case status == http.StatusUnauthorized, status == http.StatusMethodNotAllowed, status == http.StatusNotFound && word != live.ErrorStream:
			l.off()
			return fmt.Sprintf("the relay does not take them, HTTP %d. It is asked again in %s", status, liveRetry)
		default:
			return fmt.Sprintf("the relay refused one, HTTP %d %.40q", status, word)
		}
		time.Sleep(pause)
		if l.late() {
			return ""
		}
	}
}
