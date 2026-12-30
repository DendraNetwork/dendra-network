package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

// liveJob is one question for a miner whose engine writes with write, on a relay of the bench.
type liveJob struct {
	relay    *heldRelay
	m        *miner
	key      []byte // of the session
	envelope object
	asked    atomic.Int32 // generations
}

func newLiveJob(t *testing.T, write http.HandlerFunc) *liveJob {
	t.Helper()
	t.Setenv(hwsend.SpeedFileEnv, t.TempDir()+"/speed.json")
	j := &liveJob{relay: newHeldRelay(t, false)}
	engineServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			fmt.Fprint(w, `{"models":[{"name":"worker:latest"}]}`)
			return
		}
		j.asked.Add(1)
		write(w, r)
	}))
	t.Cleanup(engineServer.Close)
	fakeCLI(t, "exit 1")
	sk, envelope := sealedDelivery(t)
	pk, _ := hex.DecodeString(text(envelope["client_eph_pk"]))
	key, err := sessionKey(sk, pk, deliveryJob)
	if err != nil {
		t.Fatal(err)
	}
	j.key, j.envelope = key, envelope
	j.envelope["max_out"] = 2000
	hash, _ := live.TokenHash(live.Token(key, deliveryJob, "m1"))
	j.envelope[live.BodyField] = hash
	j.m = &miner{id: "m1", relay: j.relay.URL, dir: t.TempDir(), sk: sk, epochAt: time.Now(), done: map[string]bool{},
		engine: engine{Name: "ollama", Endpoint: engineServer.URL, Model: "worker", EmbedMode: "hash"}}
	return j
}

// shows waits, while the engine is at work, until these words are on the relay.
func (j *liveJob) shows(t *testing.T, words string) {
	j.reaches(t, words, func(s shown) bool { return strings.HasPrefix(s.words, words) })
}

// says waits, while the engine is at work, until the last status on the relay is this one.
func (j *liveJob) says(t *testing.T, status byte) {
	j.reaches(t, fmt.Sprint("status ", status), func(s shown) bool { return bytes.HasSuffix(s.statuses, []byte{status}) })
}

func (j *liveJob) reaches(t *testing.T, what string, there func(shown) bool) {
	ok := false
	for end := time.Now().Add(10 * time.Second); !ok && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		j.relay.read(func() { ok = there(readPieces(t, j.key, j.relay.frames)) })
	}
	if !ok {
		t.Errorf("%q is not on the relay while the engine is at work", what)
	}
}

// serve lets the miner take the question, and answers its journal entry: the deposit itself needs a signature that these
// benches do not have, so the entry stays.
func (j *liveJob) serve(t *testing.T) (entry object, took time.Duration) {
	t.Helper()
	j.relay.store(deliveryKey, j.envelope)
	started := time.Now()
	if err := j.m.pass(); err != nil {
		t.Fatal(err)
	}
	took = time.Since(started)
	journal, err := j.m.journal()
	if err != nil {
		t.Fatal(err)
	}
	return obj(journal[deliveryKey]), took
}

// answer opens the sealed answer of a journal entry.
func (j *liveJob) answer(t *testing.T, entry object) string {
	t.Helper()
	a, _ := gcm(j.key)
	nonce, _ := hex.DecodeString(text(obj(entry["sealed"])["nonce"]))
	ct, _ := hex.DecodeString(text(obj(entry["sealed"])["ct"]))
	if len(nonce) != a.NonceSize() {
		t.Fatalf("no sealed answer in %v", entry)
	}
	plain, err := a.Open(nil, nonce, ct, []byte(deliveryJob))
	if err != nil {
		t.Fatal(err)
	}
	return string(plain)
}

// shown reads the pieces the way the client does.
type shown struct {
	words     string
	statuses  []byte
	restarts  int
	abandoned int
	ended     bool
}

func readPieces(t *testing.T, key []byte, frames [][]byte) shown {
	t.Helper()
	opener, err := live.NewOpener(key, deliveryJob, "m1")
	if err != nil {
		t.Fatal(err)
	}
	var s shown
	for i, frame := range frames {
		p, err := opener.Open(frame)
		if err != nil {
			t.Fatalf("piece %d: %v", i, err)
		}
		if p.Restart {
			s.restarts++
			s.words = ""
		}
		switch p.Kind {
		case live.KindStatus:
			s.statuses = append(s.statuses, p.Payload[0])
		case live.KindText:
			s.words += string(p.Payload)
		case live.KindAbandoned:
			s.abandoned++
		case live.KindEnd:
			s.ended = true
		}
	}
	return s
}

// pieces waits for the last piece of the answer.
func (j *liveJob) pieces(t *testing.T) shown {
	t.Helper()
	var frames [][]byte
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		j.relay.read(func() { frames = append([][]byte(nil), j.relay.frames...) })
		if readPieces(t, j.key, frames).ended {
			break
		}
	}
	return readPieces(t, j.key, frames)
}

func writeWords(w http.ResponseWriter, kind string, words ...string) {
	for _, word := range words {
		fmt.Fprintf(w, "{\"model\":\"worker\",%q:%q,\"done\":false}\n", kind, word)
	}
	w.(http.Flusher).Flush()
}

func endWords(w http.ResponseWriter) {
	fmt.Fprintln(w, `{"model":"worker","response":"","done":true,"done_reason":"stop","prompt_eval_count":17,"eval_count":6,"eval_duration":3000000000}`)
}

// The first words are on the relay while the model still writes, and all of them are the sealed answer.
func TestTheWordsReachTheRelayWhileTheModelWrites(t *testing.T) {
	var j *liveJob
	j = newLiveJob(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), `"think":true`) {
			t.Error("asked again without reasoning")
		}
		j.says(t, live.StatusAccepted)
		writeWords(w, "thinking", "private ", "thoughts ")
		j.says(t, live.StatusReasoning)
		writeWords(w, "response", "One ", "two")
		j.shows(t, "One ")
		writeWords(w, "response", " three, ß 日本.")
		endWords(w)
	})
	entry, _ := j.serve(t)
	answer := j.answer(t, entry)
	got := j.pieces(t)
	if answer != "One two three, ß 日本." || got.words != answer || !got.ended || got.restarts != 0 {
		t.Fatalf("shown %+v, answer %q", got, answer)
	}
	j.relay.read(func() {
		if len(j.relay.tokens) != 1 || !j.relay.tokens[live.Token(j.key, deliveryJob, "m1")] {
			t.Errorf("tokens %v", j.relay.tokens)
		}
	})
}

// A reasoning that fails after its first words takes them back: the pieces start again, and end as the sealed answer.
func TestWordsTakenBackStartANewRun(t *testing.T) {
	var j *liveJob
	j = newLiveJob(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"think":true`) {
			writeWords(w, "response", "It seems that ")
			j.shows(t, "It seems that ")
			writeWords(w, "response", "</think>42")
			endWords(w)
			return
		}
		writeWords(w, "response", "Forty", "-two")
		endWords(w)
	})
	entry, _ := j.serve(t)
	got := j.pieces(t)
	if answer := j.answer(t, entry); answer != "Forty-two" || got.words != answer || got.restarts != 1 || got.abandoned != 1 || !got.ended {
		t.Fatalf("shown %+v, answer %q", got, answer)
	}
}

// A job that fails after its first words takes them back too: nobody will seal them.
func TestWordsOfAFailedJobAreTakenBack(t *testing.T) {
	var j *liveJob
	j = newLiveJob(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"think":true`) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeWords(w, "response", "Half an ")
		j.shows(t, "Half an ")
	})
	if entry, _ := j.serve(t); entry != nil {
		t.Fatalf("a cut answer was kept: %v", entry)
	}
	var got shown
	waitFor(t, 15*time.Second, func() bool {
		j.relay.read(func() { got = readPieces(t, j.key, j.relay.frames) })
		return got.abandoned == 1
	})
	if got.words != "Half an " || got.ended {
		t.Fatalf("shown %+v", got)
	}
}

// The answer was written and its embedding failed: nothing will be sealed, so its words do not end as an answer.
func TestWordsOfAnAnswerThatIsNotSealedAreTakenBack(t *testing.T) {
	var j *liveJob
	j = newLiveJob(t, func(w http.ResponseWriter, r *http.Request) {
		writeWords(w, "response", "A whole answer")
		j.shows(t, "A whole ") // the last word can still grow: it waits for the end
		endWords(w)
	})
	j.m.engine.EmbedMode = "backend"
	j.m.engine.EmbedModel = ""
	if entry, _ := j.serve(t); entry != nil {
		t.Fatalf("a job without its embedding was kept: %v", entry)
	}
	var got shown
	waitFor(t, 15*time.Second, func() bool {
		j.relay.read(func() { got = readPieces(t, j.key, j.relay.frames) })
		return got.abandoned == 1 || got.ended
	})
	if got.abandoned != 1 || got.ended {
		t.Fatalf("shown %+v, want words taken back and no end", got)
	}
}

// A relay that never answers for the pieces changes neither the answer, nor its commitments, nor its time.
func TestADeafRelayChangesNothing(t *testing.T) {
	write := func(w http.ResponseWriter, r *http.Request) {
		for _, word := range []string{"One ", "two ", "three ", "four"} {
			writeWords(w, "response", word)
			time.Sleep(50 * time.Millisecond)
		}
		endWords(w)
	}
	quiet := newLiveJob(t, write)
	delete(quiet.envelope, live.BodyField)
	want, plainTime := quiet.serve(t)
	deaf := newLiveJob(t, write)
	deaf.m.sk, deaf.key, deaf.envelope = quiet.m.sk, quiet.key, quiet.envelope
	hash, _ := live.TokenHash(live.Token(deaf.key, deliveryJob, "m1"))
	deaf.envelope[live.BodyField] = hash
	over := make(chan struct{})
	deaf.relay.piece = func(int, []byte) (int, string) { <-over; return http.StatusOK, "" }
	defer close(over)
	entry, liveTime := deaf.serve(t)
	if a, b := deaf.answer(t, entry), quiet.answer(t, want); a != b || a != "One two three four" {
		t.Errorf("answers %q and %q", a, b)
	}
	for _, field := range []string{"commit", "answer_hash", "weights_hash", "deposit_started"} {
		if fmt.Sprint(entry[field]) != fmt.Sprint(want[field]) {
			t.Errorf("%s changed: %v, %v without the pieces", field, entry[field], want[field])
		}
	}
	if liveTime > plainTime+4*time.Second {
		t.Errorf("the job took %s, %s without the pieces", liveTime, plainTime)
	}
	posts := 0
	deaf.relay.read(func() { posts = deaf.relay.posts })
	quiet.relay.read(func() { posts += 10 * quiet.relay.posts })
	if posts != 1 {
		t.Errorf("%d pieces sent; one was expected, by the job that asked for them", posts)
	}
}

// Without the field, or with the token of someone else, the miner sends nothing. An older relay is asked once, then not
// for ten minutes.
func TestWhenNoPieceIsSent(t *testing.T) {
	j := newLiveJob(t, func(w http.ResponseWriter, r *http.Request) {
		writeWords(w, "response", "Three.")
		endWords(w)
	})
	k := j.key
	for name, asked := range map[string]any{"absent": nil, "empty": "", "number": 7, "other": strings.Repeat("ab", 32)} {
		if l := j.m.openLive(deliveryJob, k, object{live.BodyField: asked}); l != nil {
			t.Errorf("%s: the miner sends its words", name)
		}
	}
	j.relay.piece = func(int, []byte) (int, string) { return http.StatusNotFound, "route" }
	posts := func() (n int) { j.relay.read(func() { n = j.relay.posts }); return n }
	j.serve(t)
	waitFor(t, 15*time.Second, func() bool { return j.m.liveOff.Load() > 0 })
	if left := time.Until(time.Unix(j.m.liveOff.Load(), 0)); left < 9*time.Minute || left > 10*time.Minute {
		t.Errorf("the relay is asked again in %s", left)
	}
	if l := j.m.openLive(deliveryJob, k, j.envelope); l != nil || posts() != 1 {
		t.Errorf("an older relay was asked %d times, and is asked again", posts())
	}
	j.m.liveOff.Store(time.Now().Add(-time.Second).Unix())
	l := j.m.openLive(deliveryJob, k, j.envelope)
	if l == nil {
		t.Fatal("the relay is never asked again")
	}
	l.end(false)
}

// pacedRelay takes pieces like cmd/dendra-relay/live.go: in order, four a second after a burst of eight.
type pacedRelay struct {
	frames   [][]byte
	at       []time.Time
	sent     [][]byte
	refused  int
	credit   float64
	credited time.Time
	fault    func(n int) (status int, word string, err error, stored bool) // of the nth request
}

func (r *pacedRelay) post(frame []byte) (int, string, error) {
	r.sent = append(r.sent, frame)
	store := func() (int, string, error) {
		if n := len(r.frames); n > 0 && string(r.frames[n-1]) == string(frame) {
			return http.StatusOK, "", nil
		}
		r.frames = append(r.frames, frame)
		r.at = append(r.at, time.Now())
		return http.StatusOK, "", nil
	}
	if r.fault != nil {
		if status, word, err, stored := r.fault(len(r.sent)); status != 0 || err != nil {
			if stored {
				_, _, _ = store()
			}
			return status, word, err
		}
	}
	if r.credited.IsZero() {
		r.credit = live.PieceBurst
	} else {
		r.credit = min(live.PieceBurst, r.credit+time.Since(r.credited).Seconds()*live.PiecesPerSecond)
	}
	r.credited = time.Now()
	if r.credit < 1 {
		r.refused++
		return http.StatusTooManyRequests, live.ErrorPace, nil
	}
	r.credit--
	return store()
}

// kinds says when each piece of words, or each status, was taken.
func (r *pacedRelay) kinds(t *testing.T, key []byte, kind byte) (at []time.Time) {
	t.Helper()
	opener, _ := live.NewOpener(key, deliveryJob, "m1")
	for i, frame := range r.frames {
		p, err := opener.Open(frame)
		if err != nil {
			t.Fatalf("piece %d: %v", i, err)
		}
		if p.Kind == kind {
			at = append(at, r.at[i])
		}
	}
	return at
}

type livePace struct {
	*liveAnswer
	relay *pacedRelay
	key   []byte
	off   int
	notes []string
}

func newLivePace(fault func(n int) (int, string, error, bool)) *livePace {
	p := &livePace{relay: &pacedRelay{fault: fault}, key: []byte(strings.Repeat("k", 32))}
	p.liveAnswer = &liveAnswer{post: p.relay.post, run: func() (*live.Sealer, error) { return live.NewSealer(p.key, deliveryJob, "m1") },
		off: func() { p.off++ }, note: func(why string) { p.notes = append(p.notes, why) }}
	p.start(func() {})
	return p
}

// write tells n times the same words, one time every pause.
func (p *livePace) write(words string, n int, pause time.Duration) (all string) {
	for range n {
		p.hear(enginepkg.Writing, words)
		all += words
		time.Sleep(pause)
	}
	synctest.Wait()
	return all
}

func (p *livePace) finish(t *testing.T, answer string) {
	t.Helper()
	p.end(true)
	time.Sleep(pieceLast)
	synctest.Wait()
	if got := readPieces(t, p.key, p.relay.frames); got.words != answer || !got.ended || got.restarts != 0 {
		t.Errorf("%d bytes shown, %d written, ended %v", len(got.words), len(answer), got.ended)
	}
	if !p.stopped {
		t.Error("the sender is still there")
	}
}

func shortest(at []time.Time) time.Duration {
	least := time.Hour
	for i := 1; i < len(at); i++ {
		least = min(least, at[i].Sub(at[i-1]))
	}
	return least
}

func TestThePaceOfThePieces(t *testing.T) {
	t.Run("words", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newLivePace(nil)
			time.Sleep(2 * time.Second)
			p.hear(enginepkg.Reasoning, "")
			time.Sleep(10 * time.Millisecond)
			started := time.Now()
			all := p.write("a few words, ", 200, 50*time.Millisecond)
			at := p.relay.kinds(t, p.key, live.KindText)
			if at[0] != started || shortest(at) != piecePace || len(at) != 26 || p.relay.refused != 0 {
				t.Errorf("first after %s, then every %s, %d pieces, %d refused", at[0].Sub(started), shortest(at), len(at), p.relay.refused)
			}
			p.finish(t, all)
		})
	})
	t.Run("fast", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newLivePace(nil)
			all := p.write(strings.Repeat("ß", 300), 100, 100*time.Millisecond)
			if at := p.relay.kinds(t, p.key, live.KindText); shortest(at) != pieceFast || p.relay.refused != 0 {
				t.Errorf("a piece every %s, %d refused", shortest(at), p.relay.refused)
			}
			p.finish(t, all)
		})
	})
	t.Run("long", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newLivePace(nil)
			all := p.write("word ", 3000, 100*time.Millisecond)
			at := p.relay.kinds(t, p.key, live.KindText)
			if quick, slow := shortest(at[:piecesQuick-10]), shortest(at[piecesQuick:]); quick != piecePace || slow != pieceSlow || len(at) > live.MaxPieces {
				t.Errorf("a piece every %s, then every %s; %d pieces", quick, slow, len(at))
			}
			p.finish(t, all)
		})
	})
	t.Run("whole", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newLivePace(nil)
			all := strings.Repeat("日本 ", 6000)
			p.hear(enginepkg.Writing, all)
			p.finish(t, all)
		})
	})
	t.Run("idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newLivePace(nil)
			time.Sleep(time.Second)
			for range 100 {
				p.hear(enginepkg.Reasoning, "")
				time.Sleep(350 * time.Millisecond)
			}
			synctest.Wait()
			got := readPieces(t, p.key, p.relay.frames)
			if want := []byte{1, 2, 2, 2, 2}; string(got.statuses) != string(want) {
				t.Errorf("statuses %v in 36 s, want %v", got.statuses, want)
			}
			p.finish(t, "")
		})
	})
}

// A piece the relay did not take goes again as it is, and the words told meanwhile follow it.
func TestAPieceIsSentAgain(t *testing.T) {
	for name, fault := range map[string]func(n int) (int, string, error, bool){
		"pace":        func(n int) (int, string, error, bool) { return http.StatusTooManyRequests, live.ErrorPace, nil, false },
		"window":      func(n int) (int, string, error, bool) { return http.StatusTooManyRequests, "rate limited", nil, false },
		"lost answer": func(n int) (int, string, error, bool) { return 0, "", errors.New("reset"), true },
		"bad gateway": func(n int) (int, string, error, bool) { return http.StatusBadGateway, "", nil, false },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newLivePace(func(n int) (int, string, error, bool) {
					if n == 3 || n == 4 {
						return fault(n)
					}
					return 0, "", nil, false
				})
				all := p.write("some words, ", 400, 100*time.Millisecond)
				if string(p.relay.sent[2]) != string(p.relay.sent[3]) || string(p.relay.sent[3]) != string(p.relay.sent[4]) {
					t.Error("the refused piece was sealed again")
				}
				p.finish(t, all)
				if len(p.notes) != 0 || p.off != 0 {
					t.Errorf("the pieces stopped: %v", p.notes)
				}
			})
		})
	}
}

// The last words of an answer do not wait for their turn.
func TestTheLastWordsGoAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newLivePace(nil)
		time.Sleep(time.Second)
		p.hear(enginepkg.Writing, "one ")
		synctest.Wait()
		p.hear(enginepkg.Writing, "two")
		p.end(true)
		synctest.Wait() // no time passes
		if got := readPieces(t, p.key, p.relay.frames); got.words != "one two" || !got.ended {
			t.Errorf("shown %+v as the answer ends", got)
		}
		p.finish(t, "one two")
	})
}

// A relay whose window is full for this address is left alone until the next window.
func TestTheWindowOfTheRelayIsRespected(t *testing.T) {
	for word, want := range map[string]time.Duration{"rate limited": live.WindowSeconds * time.Second, live.ErrorPace: piecePace} {
		synctest.Test(t, func(t *testing.T) {
			var at []time.Time
			p := newLivePace(func(n int) (int, string, error, bool) {
				at = append(at, time.Now())
				if n == 3 {
					return http.StatusTooManyRequests, word, nil, false
				}
				return 0, "", nil, false
			})
			all := p.write("some words, ", 200, 100*time.Millisecond)
			if len(at) < 4 || at[3].Sub(at[2]) != want {
				t.Errorf("%q: pieces sent at %v, want the fourth %s after the third", word, at, want)
			}
			p.finish(t, all)
		})
	}
}

// The other refusals end the pieces of this job. Only a relay that does not know the route is left alone afterwards.
func TestARefusalEndsThePieces(t *testing.T) {
	for _, tc := range []struct {
		status     int
		word       string
		err        error
		posts, off int
		silent     bool
	}{
		{status: 401, posts: 1, off: 1}, {status: 404, word: "route", posts: 1, off: 1}, {status: 404, posts: 1, off: 1}, {status: 405, posts: 1, off: 1},
		{status: 403, word: live.ErrorToken, posts: 1}, {status: 404, word: live.ErrorStream, posts: 1}, {status: 409, word: live.ErrorSeq, posts: 1},
		{status: 413, word: live.ErrorFrame, posts: 1}, {status: 507, word: live.ErrorFull, posts: 1}, {status: 410, word: live.ErrorClosed, posts: 1, silent: true},
		{err: errors.New("refused"), posts: 3}, {status: 502, posts: 3},
	} {
		t.Run(fmt.Sprint(tc.status, tc.word), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newLivePace(func(int) (int, string, error, bool) { return tc.status, tc.word, tc.err, false })
				p.write("some words, ", 200, 100*time.Millisecond)
				synctest.Wait()
				if len(p.relay.sent) != tc.posts || p.off != tc.off || (len(p.notes) == 0) != tc.silent || !p.stopped || len(p.words) != 0 {
					t.Errorf("%d requests, %d times off, said %q, stopped %v", len(p.relay.sent), p.off, p.notes, p.stopped)
				}
				p.end(true)
			})
		})
	}
}

// The engine is told of nothing: a relay that hangs keeps no word waiting, and the sender does not outlive the job.
func TestTheEngineNeverWaitsForAPiece(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newLivePace(func(int) (int, string, error, bool) {
			time.Sleep(5 * time.Second)
			return 0, "", errors.New("no answer"), false
		})
		started := time.Now()
		for range 1000 {
			p.hear(enginepkg.Writing, "word ")
		}
		p.end(true)
		if waited := time.Since(started); waited != 0 {
			t.Errorf("the engine waited %s", waited)
		}
		time.Sleep(12 * time.Second)
		synctest.Wait()
		if !p.stopped {
			t.Error("the sender outlives the job")
		}
	})
}

// The miner, the relay of this repository and the reader of the client agree: a held list brings the question, and the
// words of the answer follow it.
func TestTheWordsGoThroughTheRelay(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the relay")
	}
	binary := filepath.Join(t.TempDir(), "dendra-relay")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-p", "2", "-buildvcs=false", "-o", binary, "../dendra-relay").CombinedOutput(); err != nil {
		t.Fatalf("build dendra-relay: %v\n%s", err, out)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	_, port, _ := net.SplitHostPort(address)
	// The relay holds the list of a miner that the chain knows.
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dendra/jobs/v1/miner" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"miner":[{"miner_id":"m1","operator":"dendra1op"}],"pagination":{"total":"1"}}`)
	}))
	defer registry.Close()
	relay := exec.CommandContext(t.Context(), binary, port)
	relay.Env = append(os.Environ(), "DENDRA_RELAY_HOST=127.0.0.1", "DENDRA_RELAY_STORE="+t.TempDir(), "DENDRA_RELAY_SIGN=off", "DENDRA_RELAY_REGISTRY="+registry.URL)
	var said bytes.Buffer
	relay.Stdout, relay.Stderr = &said, &said
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = relay.Process.Kill()
		_ = relay.Wait()
		if t.Failed() {
			t.Log(said.String())
		}
	})
	waitFor(t, 10*time.Second, func() bool {
		c, err := net.Dial("tcp", address)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	ask := func(method, path, token string, body []byte) (int, []byte) {
		r, _ := http.NewRequestWithContext(t.Context(), method, "http://"+address+path, bytes.NewReader(body))
		r.Header.Set(live.TokenHeader, token)
		r.Header.Set(live.WaitHeader, live.Wait(1))
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	const answer = "One two three, ß 日本."
	j := newLiveJob(t, func(w http.ResponseWriter, r *http.Request) {
		writeWords(w, "thinking", "private")
		time.Sleep(300 * time.Millisecond)
		for _, word := range strings.SplitAfter(answer, " ") {
			writeWords(w, "response", word)
			time.Sleep(300 * time.Millisecond)
		}
		endWords(w)
	})
	j.m.relay = "http://" + address
	if err := j.m.passHeld(t.Context(), pollWait); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(700*time.Millisecond, func() {
		body, _ := json.Marshal(j.envelope)
		if status, b := ask("POST", "/req/"+deliveryKey, "", body); status != http.StatusOK {
			t.Errorf("the question was refused: %d %s", status, b)
		}
	})
	started, over := time.Now(), make(chan error, 1)
	go func() { over <- j.m.passHeld(t.Context(), pollWait) }()

	token := live.Token(j.key, deliveryJob, "m1")
	var frames [][]byte
	run, early := "", false
	for time.Since(started) < 15*time.Second && !readPieces(t, j.key, frames).ended {
		path := "/live/" + deliveryKey
		if run != "" {
			path += fmt.Sprintf("?run=%s&from=%d", run, len(frames))
		}
		status, b := ask("GET", path, token, nil)
		if status == http.StatusNotFound { // the question is not there yet
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var got live.Reading
		if err := json.Unmarshal(b, &got); err != nil || status != http.StatusOK {
			t.Fatalf("%d %s", status, b)
		}
		run, frames = got.Run, append(frames, got.Pieces...)
		early = early || len(over) == 0 && strings.HasPrefix(readPieces(t, j.key, frames).words, "One ")
	}
	if err := <-over; err != nil || !j.m.listHeld {
		t.Errorf("the pass: %v, list held %v", err, j.m.listHeld)
	}
	if got := readPieces(t, j.key, frames); got.words != answer || !got.ended || !early {
		t.Errorf("shown %+v, words before the end: %v", got, early)
	}
}
