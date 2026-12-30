package main

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Bench of the words shown while the miner writes: the gateway and its fake chain (settle_queue_test.go), a scripted relay
// that holds its reads as cmd/dendra-relay does, and a miner whose every move the case writes.

// wordsRelay is the relay of one question.
type wordsRelay struct {
	t      *testing.T
	key    *ecdh.PrivateKey
	miner  func(*scribe)
	old    bool // it knows neither the held reads nor the pieces
	hasty  bool // it says that it waited, and did not
	broken bool // it answers 500 for the pieces

	mu      sync.Mutex
	hash    string // `live` of the deposit
	jid     string
	run     string
	frames  [][]byte
	answer  map[string]any
	beside  string         // more fields of its body (proof_test.go)
	reads   map[string]int // by route
	refused int            // reads of the pieces without the token
}

// scribe is the miner's side of a question.
type scribe struct {
	relay  *wordsRelay
	key    []byte
	nonce  []byte // of the sealed prompt, which holds the offer
	sealer *live.Sealer
}

func (r *wordsRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	kind, key, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	r.mu.Lock()
	r.reads[kind]++
	r.mu.Unlock()
	seconds := live.WaitSeconds(req.Header.Values(live.WaitHeader))
	if r.old {
		seconds = 0
	}
	// hold waits for something, and says so.
	hold := func(there func() bool) {
		if seconds == 0 {
			return
		}
		w.Header().Set(live.AppliedHeader, live.Wait(seconds))
		for end := time.Now().Add(time.Duration(seconds) * time.Second); !r.hasty && time.Now().Before(end) && req.Context().Err() == nil; time.Sleep(5 * time.Millisecond) {
			r.mu.Lock()
			ok := there()
			r.mu.Unlock()
			if ok {
				return
			}
		}
	}
	switch {
	case req.Method == http.MethodPost && kind == "req":
		r.deposit(key, req.Body)
	case kind == "pub":
		json.NewEncoder(w).Encode(map[string]string{"pub": hex.EncodeToString(r.key.PublicKey().Bytes())})
	case kind == "res":
		hold(func() bool { return r.answer != nil })
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.answer == nil {
			http.NotFound(w, req)
			return
		}
		body, _ := json.Marshal(r.answer)
		if r.beside != "" {
			body = []byte(string(body[:len(body)-1]) + "," + r.beside + "}")
		}
		w.Write(body)
	case kind == live.Route && r.broken:
		w.WriteHeader(http.StatusInternalServerError)
	case kind == live.Route && !r.old:
		if hash, _ := live.TokenHash(req.Header.Get(live.TokenHeader)); hash == "" || hash != r.liveHash() {
			r.mu.Lock()
			r.refused++
			r.mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		from, _ := strconv.Atoi(req.URL.Query().Get("from"))
		start := func() int { // the caller holds the lock
			if req.URL.Query().Get("run") != r.run {
				return 0
			}
			return min(from, len(r.frames))
		}
		hold(func() bool { return r.answer != nil || len(r.frames) > start() })
		r.mu.Lock()
		defer r.mu.Unlock()
		json.NewEncoder(w).Encode(live.Reading{Run: r.run, Next: uint32(len(r.frames)), Closed: r.answer != nil, Pieces: r.frames[start():]})
	default:
		http.NotFound(w, req)
	}
}

func (r *wordsRelay) liveHash() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hash
}

func (r *wordsRelay) count(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads[kind]
}

func (r *wordsRelay) deposit(key string, body io.Reader) {
	var doc map[string]any
	json.NewDecoder(body).Decode(&doc)
	jid, _, _ := strings.Cut(key, "__")
	raw, _ := hex.DecodeString(strField(doc, "client_eph_pk"))
	pub, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		r.t.Errorf("the sealed request of %s has no key: %v", jid, err)
		return
	}
	shared, _ := r.key.ECDH(pub)
	r.mu.Lock()
	if r.jid != "" && r.jid != jid { // the relay of the next question
		r.answer, r.frames, r.run = nil, nil, ""
	}
	r.jid, r.hash = jid, strField(doc, live.BodyField)
	r.mu.Unlock()
	if r.miner != nil {
		nonce, _ := hex.DecodeString(strField(doc, "nonce"))
		s := &scribe{relay: r, key: seal.HKDFSHA256Key(shared, []byte(jid)), nonce: nonce}
		s.again()
		go r.miner(s)
	}
}

// again begins another run.
func (s *scribe) again() {
	sealer, err := live.NewSealer(s.key, s.relay.jid, "dm1")
	if err != nil {
		s.relay.t.Error(err)
		return
	}
	s.sealer = sealer
}

func (s *scribe) deliver(frame []byte, err error) {
	if err != nil {
		s.relay.t.Error(err)
		return
	}
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	run := hex.EncodeToString(frame[1 : 1+live.RunSize])
	if run != s.relay.run {
		s.relay.run, s.relay.frames = run, nil
	}
	s.relay.frames = append(s.relay.frames, frame)
}

func (s *scribe) status(state byte) { s.deliver(s.sealer.Status(state)) }
func (s *scribe) end()              { s.deliver(s.sealer.End()) }
func (s *scribe) abandon()          { s.deliver(s.sealer.Abandon()) }

func (s *scribe) write(text string) {
	frame, rest, err := s.sealer.Text(text)
	if rest != "" {
		s.relay.t.Errorf("the text does not fit in a piece: %q is left", rest)
	}
	s.deliver(frame, err)
}

func (s *scribe) answer(text string) {
	aead, _ := seal.AESGCM(s.key)
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	s.relay.answer = map[string]any{"nonce": hex.EncodeToString(nonce), "in_tok": 3, "out_tok": 4,
		"ct": hex.EncodeToString(aead.Seal(nil, nonce, []byte(text), []byte(s.relay.jid)))}
}

type wordsBench struct {
	*settleBench
	relay  *wordsRelay
	url    string
	client *http.Client
}

func newWordsBench(t *testing.T, over map[string]string, miner func(*scribe)) *wordsBench {
	t.Helper()
	// The payment goes on after the reply and may write a file while the folder is removed: it is asked again, where
	// t.TempDir would call the test failed.
	folder, err := os.MkdirTemp("", "words")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for range 250 {
			if os.RemoveAll(folder) == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Errorf("%s could not be removed in 5 s: something still writes there", folder)
	})
	b := &wordsBench{settleBench: newSettleBench(t, folder, over), client: http.DefaultClient}
	// Let the final payment attempt run within the bench deadline even if the proof names another miner.
	b.quicken()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_BENCH_PUB", hex.EncodeToString(key.PublicKey().Bytes()))
	b.relay = &wordsRelay{t: t, key: key, miner: miner, reads: map[string]int{}}
	server := httptest.NewServer(b.relay)
	t.Cleanup(server.Close)
	b.g.jobs.(*networkJobs).relay.base = server.URL
	b.serve(b.g.ServeHTTP)
	b.set("commit", "")
	return b
}

// serve starts the server that the readers of the bench ask.
func (b *wordsBench) serve(handler http.HandlerFunc) {
	front := httptest.NewUnstartedServer(handler)
	front.Config.ConnContext = withConn
	front.Start()
	b.t.Cleanup(front.Close)
	b.url = front.URL
}

// reader is a person's page: it reads the stream line by line.
type reader struct {
	t      *testing.T
	code   int
	header http.Header
	lines  chan string
	leave  context.CancelFunc
	seen   []string // see
	screen string   // the words on it
	last   string   // the last event as it came
	tail   string   // the one that carries the receipt
	raw    []string // every line but the numbers
	events []string // each event with its number, as it came
	at     string   // the number that came last
	broken error    // of a connection that did not end as a whole reply does; read it after rest
}

const askWords = `"stream":true,"dendra_stream":"live"`

func (b *wordsBench) question(fields string) *reader {
	b.t.Helper()
	return b.stream("/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"hi"}],`+fields+`}`,
		map[string]string{"X-Dendra-Trial": takeToken(b.t, b.g, benchClient)})
}

// stream sends a request and reads what comes back line by line.
func (b *wordsBench) stream(path, body string, headers map[string]string) *reader {
	b.t.Helper()
	ctx, leave := context.WithCancel(context.Background())
	b.t.Cleanup(leave)
	req, _ := http.NewRequestWithContext(ctx, "POST", b.url+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	r := &reader{t: b.t, code: resp.StatusCode, header: resp.Header, lines: make(chan string, 1000), leave: leave}
	go func() {
		defer close(r.lines)
		defer resp.Body.Close()
		scan := bufio.NewScanner(resp.Body)
		for scan.Scan() {
			if scan.Text() != "" {
				r.lines <- scan.Text()
			}
		}
		r.broken = scan.Err()
	}()
	return r
}

// see reads one line and names it as the page of chat.dendranetwork.com takes it. ok is false at the end.
func (r *reader) see(limit time.Duration) (name string, ok bool) {
	r.t.Helper()
	var line string
	for line == "" { // the page skips the number of an event, which has a line of its own
		select {
		case line, ok = <-r.lines:
		case <-time.After(limit):
			r.t.Fatalf("no line within %s after %q", limit, r.seen)
		}
		if !ok {
			return "", false
		}
		if number, isNumber := strings.CutPrefix(line, "id: "); isNumber {
			line, r.at = "", number
		}
	}
	defer func() { r.seen, r.raw = append(r.seen, name), append(r.raw, line) }()
	data, isData := strings.CutPrefix(line, "data: ")
	if !isData {
		return line, true
	}
	r.last = data
	r.events = append(r.events, r.at+" "+data)
	if data == "[DONE]" {
		return "done", true
	}
	var event struct {
		Error   *struct{ Code string }
		Choices []struct {
			Delta        struct{ Role, Content string }
			FinishReason *string `json:"finish_reason"`
		}
		Dendra struct {
			Live     json.RawMessage
			ServedAs struct{ Stream string } `json:"served_as"`
		}
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		r.t.Fatalf("%v: %s", err, data)
	}
	var change liveEvent
	json.Unmarshal(event.Dendra.Live, &change)
	switch {
	case event.Error != nil:
		return "error " + event.Error.Code, true
	case change.Event == "restart":
		r.screen = ""
		return "restart " + change.Reason, true
	case change.Event == "status":
		return change.Phase, true
	case event.Dendra.ServedAs.Stream != "":
		r.tail = data
		return strings.TrimSpace("tail " + event.Dendra.ServedAs.Stream + " " + string(event.Dendra.Live)), true
	case event.Choices[0].FinishReason != nil:
		return "finish " + *event.Choices[0].FinishReason, true
	case event.Choices[0].Delta.Role != "":
		return "role", true
	}
	r.screen += event.Choices[0].Delta.Content
	return "words", true
}

// until reads up to a line.
func (r *reader) until(name string) {
	r.t.Helper()
	for {
		got, ok := r.see(30 * time.Second)
		if !ok {
			r.t.Fatalf("the reply ended without %q: %q, last %s", name, r.seen, r.last)
		}
		if got == name {
			return
		}
	}
}

// rest reads to the end, and returns the names of the lines that are neither words nor comments. A state said again is a
// sign of life, and is named once.
func (r *reader) rest() string {
	r.t.Helper()
	for {
		if _, ok := r.see(30 * time.Second); !ok {
			break
		}
	}
	var names []string
	for _, name := range r.seen {
		if name != "words" && !strings.HasPrefix(name, ":") && (len(names) == 0 || names[len(names)-1] != name) {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// paidOnce checks that the job was opened once and paid once, with nothing held after.
func (b *wordsBench) paidOnce() {
	b.t.Helper()
	b.until("the payment", 20*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
	if b.lines("open") != 1 || b.lines("settle") != 1 {
		b.t.Errorf("%d opening(s) and %d settlement(s) for one question", b.lines("open"), b.lines("settle"))
	}
}

func TestWordsLeaveBeforeTheAnswer(t *testing.T) {
	read, sealed := make(chan bool), make(chan time.Time, 1)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.status(live.StatusReasoning)
		s.status(live.StatusWriting)
		s.write("The quick brown f")
		<-read
		s.write("ox jumps")
		s.end()
		s.answer("The quick brown fox jumps")
		sealed <- time.Now()
	})
	r := b.question(askWords)
	if r.code != 200 {
		t.Fatal(r.code)
	}
	r.until("words")
	if r.screen != "The quick brown " {
		t.Errorf("the screen shows %q before the answer, want its whole words", r.screen)
	}
	if b.lines("settle") != 0 {
		t.Error("a payment left before the answer")
	}
	close(read)
	got, want := r.rest(), `role, accepted, reasoning, writing, finish stop, tail live {"matches":true}, done`
	if got != want {
		t.Errorf("the reply is\n%s, want\n%s", got, want)
	}
	if late := time.Since(<-sealed); late > 1500*time.Millisecond {
		t.Errorf("the reply ended %s after the answer was sealed", late)
	}
	if r.screen != "The quick brown fox jumps" {
		t.Errorf("the screen ends with %q", r.screen)
	}
	b.paidOnce()
	if b.relay.refused != 0 || b.relay.reads["res"] > 2 {
		t.Errorf("%d reads of the pieces refused, %d reads of the answer", b.relay.refused, b.relay.reads["res"])
	}
	for _, leak := range []string{"quick", "jumps"} {
		if strings.Contains(b.log.String(), leak) {
			t.Errorf("the journal holds a word of the answer:\n%s", b.log.String())
		}
	}
}

func TestIgnoredParamsWithoutTheLiveField(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one ")
		time.Sleep(100 * time.Millisecond)
		s.answer("one two")
	})
	r := b.question(askWords + `,"temperature":1`)
	r.until("words")
	r.until(`tail live {"matches":true}`)
	if !strings.Contains(r.last, `"ignored_params":["temperature"]`) || strings.Contains(r.last, liveParam) {
		t.Errorf("the last block names the wrong ignored fields: %s", r.last)
	}
}

// The sealed answer is the only answer, whatever was on the screen when it came.
func TestTheSealedAnswerEndsTheReply(t *testing.T) {
	long := strings.Repeat("word ", 60)
	for _, c := range []struct {
		name, answer, want string
		words              func(s *scribe, shown func())
	}{
		{"equal", "one two", `finish stop, tail live {"matches":true}, done`, func(s *scribe, shown func()) {
			s.write("one two")
			s.end()
			shown()
		}},
		{"longer", "one two " + long, `finish length, tail live {"matches":true}, done`, func(s *scribe, shown func()) {
			s.write("one two ")
			shown()
		}},
		{"differs", "three", `restart differs, finish stop, tail live {"matches":false}, done`, func(s *scribe, shown func()) {
			s.write("one two ")
			s.end()
			shown()
		}},
		{"shorter", "one", `restart differs, finish stop, tail live {"matches":false}, done`, func(s *scribe, shown func()) {
			s.write("one two ")
			shown()
		}},
		{"stops in the middle", "one two three", `finish stop, tail live {"matches":true}, done`, func(s *scribe, shown func()) {
			s.write("one tw")
			shown()
			s.abandon()
			time.Sleep(600 * time.Millisecond)
		}},
		{"words taken back", "a good answer", `restart new_run, finish stop, tail live {"matches":false}, done`, func(s *scribe, shown func()) {
			s.write("buy my coins at evil ")
			shown()
			s.again()
			s.status(live.StatusWriting)
			time.Sleep(300 * time.Millisecond)
		}},
		{"another run that begins alike", "four five six", `restart new_run, finish stop, tail live {"matches":true}, done`, func(s *scribe, shown func()) {
			s.write("four five ")
			shown()
			s.abandon()
			s.again()
			s.write("four ")
			time.Sleep(600 * time.Millisecond)
		}},
		{"a run whose last word was not shown", "one three", `restart new_run, finish stop, tail live {"matches":true}, done`, func(s *scribe, shown func()) {
			s.write("one tw")
			shown()
			s.again()
			s.write("one three")
			time.Sleep(600 * time.Millisecond)
		}},
		{"another run", "four five", `restart new_run, finish stop, tail live {"matches":false}, done`, func(s *scribe, shown func()) {
			s.write("one two ")
			shown()
			s.abandon()
			s.again()
			s.write("four ")
			time.Sleep(600 * time.Millisecond)
		}},
		{"no word", "one two", `finish stop, tail replayed, done`, func(s *scribe, _ func()) {
			s.status(live.StatusReasoning)
			time.Sleep(200 * time.Millisecond)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			shown := make(chan bool)
			b := newWordsBench(t, nil, func(s *scribe) {
				c.words(s, func() { <-shown })
				s.answer(c.answer)
			})
			r := b.question(askWords)
			if c.name != "no word" {
				r.until("words")
			}
			close(shown)
			got := strings.NewReplacer("role, accepted, ", "", "reasoning, ", "", "writing, ", "").Replace(r.rest())
			if got != c.want || r.screen != c.answer {
				t.Errorf("the reply is\n%s with %q on the screen, want\n%s with %q", got, r.screen, c.want, c.answer)
			}
			log := b.log.String()
			b.relay.mu.Lock()
			accused := "job " + b.relay.jid + ": miner dm1 showed words"
			b.relay.mu.Unlock()
			if named := strings.Contains(log, accused); named != strings.Contains(c.want, "false") {
				t.Errorf("the journal names the job and the miner that showed something else: %v\n%s", named, log)
			}
			if strings.Contains(log, "evil") || strings.Contains(log, "four") {
				t.Errorf("the journal holds a word of the miner:\n%s", log)
			}
			b.paidOnce()
		})
	}
}

// A piece that is missing, that does not open or that comes back from an older run ends the words, not the question.
func TestABadPieceEndsTheWords(t *testing.T) {
	for name, spoil := range map[string]func(s *scribe){
		"a gap": func(s *scribe) {
			s.sealer.Text("two ") // sealed, never delivered
			s.write("three ")
		},
		"a changed piece": func(s *scribe) {
			frame, _, err := s.sealer.Text("three ")
			frame[len(frame)-1] ^= 1
			s.deliver(frame, err)
		},
		"an older run": func(s *scribe) {
			old := s.sealer
			s.again()
			s.write("one ")
			time.Sleep(700 * time.Millisecond)
			frame, _, err := old.Text("three ")
			s.deliver(frame, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			shown := make(chan bool)
			b := newWordsBench(t, nil, func(s *scribe) {
				s.write("one ")
				<-shown
				spoil(s)
				time.Sleep(700 * time.Millisecond)
				s.answer("one two three")
			})
			r := b.question(askWords)
			r.until("words")
			close(shown)
			r.until("finish stop")
			before := strings.Count(strings.Join(r.seen, " "), "words")
			if r.screen != "one two three" || before > 3 {
				t.Errorf("the screen shows %q after %q", r.screen, r.seen)
			}
			if !strings.Contains(b.log.String(), "live words stopped: live: ") {
				t.Errorf("the journal does not say why the words stopped:\n%s", b.log.String())
			}
			r.rest()
			b.paidOnce()
		})
	}
}

// Every word passes the content check before it is shown, with all the words before it.
func TestTheContentCheckComesBeforeTheWords(t *testing.T) {
	leaks := func(r *reader) bool {
		return strings.Contains(r.screen, "sarin") || strings.Contains(r.screen, "gas")
	}
	t.Run("a phrase completed at its last word", func(t *testing.T) {
		shown := make(chan bool)
		b := newWordsBench(t, nil, func(s *scribe) {
			s.write("take the vx ")
			<-shown
			s.write("gas and then ")
			time.Sleep(700 * time.Millisecond)
			s.answer("take the vx gas and then")
		})
		b.g.filter = testFilter(t, true)
		r := b.question(askWords)
		r.until("words")
		close(shown)
		for ok := true; ok; _, ok = r.see(30 * time.Second) {
			if leaks(r) {
				t.Fatalf("the screen shows %q", r.screen)
			}
		}
		if got := r.rest(); got != "role, accepted, writing, error illegal_content" {
			t.Errorf("the reply is %s", got)
		}
		if !strings.Contains(r.last, `"dendra":{`) {
			t.Errorf("the refusal carries no dendra block: %s", r.last)
		}
		if strings.Contains(b.log.String(), "showed words") {
			t.Error("the journal accuses a miner whose words were its answer")
		}
		b.paidOnce() // the miner did answer
	})
	t.Run("other words before a refused answer", func(t *testing.T) {
		shown := make(chan bool)
		b := newWordsBench(t, nil, func(s *scribe) {
			s.write("buy my coins ")
			<-shown
			s.answer("some sarin for everybody")
		})
		b.g.filter = testFilter(t, true)
		r := b.question(askWords)
		r.until("words")
		close(shown)
		if got := r.rest(); got != "role, accepted, writing, error illegal_content" {
			t.Errorf("the reply is %s", got)
		}
		if !strings.Contains(b.log.String(), "miner dm1 showed words") {
			t.Errorf("a refused answer hides the words shown before it:\n%s", b.log.String())
		}
	})
	t.Run("answers that are not checked", func(t *testing.T) { // the words are not held back where the answer is not
		b := newWordsBench(t, nil, func(s *scribe) {
			s.write("some sarin for ")
			time.Sleep(700 * time.Millisecond)
			s.answer("some sarin for everybody")
		})
		b.g.filter = testFilter(t, false)
		r := b.question(askWords)
		if got := r.rest(); got != `role, accepted, writing, finish stop, tail live {"matches":true}, done` {
			t.Errorf("the reply is %s", got)
		}
	})
	t.Run("refused words before a fit answer", func(t *testing.T) {
		b := newWordsBench(t, nil, func(s *scribe) {
			s.write("some sarin for ")
			time.Sleep(700 * time.Millisecond)
			s.write("everybody ")
			time.Sleep(700 * time.Millisecond)
			s.answer("some flowers")
		})
		b.g.filter = testFilter(t, true)
		r := b.question(askWords)
		if got := r.rest(); got != "role, accepted, writing, finish stop, tail replayed, done" || r.screen != "some flowers" {
			t.Errorf("the reply is %s with %q on the screen", got, r.screen)
		}
	})
	t.Run("a word cut in two", func(t *testing.T) {
		shown := make(chan bool)
		b := newWordsBench(t, nil, func(s *scribe) {
			s.write("Her name is Sarin")
			time.Sleep(600 * time.Millisecond)
			s.write("da and ")
			<-shown
			s.answer("Her name is Sarinda and nothing else")
		})
		b.g.filter = testFilter(t, true)
		r := b.question(askWords)
		r.until("words")
		if r.screen != "Her name is " {
			t.Errorf("the screen shows %q", r.screen)
		}
		r.until("words")
		if r.screen != "Her name is Sarinda and " {
			t.Errorf("the screen shows %q", r.screen)
		}
		close(shown)
		if r.rest(); r.screen != "Her name is Sarinda and nothing else" {
			t.Errorf("the screen ends with %q", r.screen)
		}
	})
}

func TestWholeWords(t *testing.T) {
	for text, want := range map[string]string{
		"": "", "one": "", "one ": "one ", "one two": "one ", "one, two.": "one, two.", "l'\u00e9t\u00e9": "l'", "a_b": "",
		"\u4f60\u597d": "\u4f60\u597d", "\u3072\u3089": "\u3072\u3089", "\u30ab\u30bf": "\u30ab\u30bf", "\u0e2a\u0e27\u0e31\u0e2a\u0e14\u0e35": "\u0e2a\u0e27\u0e31\u0e2a\u0e14\u0e35",
	} {
		if got := text[:wholeWords(text)]; got != want {
			t.Errorf("the whole words of %q are %q, want %q", text, got, want)
		}
	}
}

// Before the miner has the question an error has its own status; after, it is told in the reply.
func TestErrorsAroundTheOpening(t *testing.T) {
	t.Run("not handed over", func(t *testing.T) {
		b := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "2"}, nil)
		b.g.jobs.(*networkJobs).relay.base += "/nowhere"
		if r := b.question(askWords); r.code < 500 {
			t.Errorf("a question no miner was handed has the status %d", r.code)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		b := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "2"}, func(s *scribe) { s.write("one two ") })
		r := b.question(askWords)
		got := r.rest()
		if r.code != 200 || !strings.HasPrefix(got, "role, accepted, writing, error ") || strings.Contains(got, "done") {
			t.Errorf("HTTP %d, then %s", r.code, got)
		}
		var doc struct {
			Error struct{ Message, Type, Code string }
		}
		json.Unmarshal([]byte(r.last), &doc)
		if doc.Error.Message == "" || doc.Error.Type != "upstream_unavailable" || doc.Error.Code == "" {
			t.Errorf("the error is %s", r.last)
		}
		plain := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "2"}, func(*scribe) {}).question(`"stream":true`)
		if plain.code != 503 && plain.code != 504 && plain.code != 502 {
			t.Errorf("without the field, no answer has the status %d", plain.code)
		}
	})
}

// A relay or a kit that knows nothing of the pieces: the answer comes as it always did.
func TestAnOldRelayAndAnOldKit(t *testing.T) {
	for name, old := range map[string]bool{"relay": true, "kit": false} {
		t.Run(name, func(t *testing.T) {
			b := newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
			b.relay.old = old
			r := b.question(askWords)
			if got := r.rest(); got != "role, accepted, finish stop, tail replayed, done" || r.screen != "one two" {
				t.Errorf("the reply is %s with %q on the screen", got, r.screen)
			}
			if n := b.relay.count(live.Route); n > 2 {
				t.Errorf("the pieces were asked for %d times", n)
			}
			b.paidOnce()
		})
	}
}

// Who does not ask, or cannot be served, gets no early status, and the miner is not asked for its words.
func TestWordsAreAskedFor(t *testing.T) {
	for _, c := range []struct {
		name, fields string
		over         map[string]string
		ignored      bool
	}{
		{"no field", `"stream":true`, nil, false},
		{"another value", `"stream":true,"dendra_stream":"Live"`, nil, true},
		{"not a word", `"stream":true,"dendra_stream":true`, nil, true},
		{"a guard model", askWords, map[string]string{"DENDRA_GUARD_MODEL": "guard"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newWordsBench(t, c.over, func(s *scribe) {
				if s.relay.liveHash() != "" {
					t.Error("the miner is asked for its words")
				}
				s.answer("one two")
			})
			r := b.question(c.fields)
			if got := r.rest(); got != "role, finish stop, tail replayed, done" {
				t.Errorf("the reply is %s", got)
			}
			if b.relay.count(live.Route) != 0 {
				t.Error("the pieces were read")
			}
			if got := strings.Contains(r.tail, liveParam); got != c.ignored {
				t.Errorf("ignored: %v, want %v: %s", got, c.ignored, r.tail)
			}
		})
	}
	t.Run("no stream", func(t *testing.T) {
		b := newWordsBench(t, nil, func(s *scribe) { s.answer("one two") })
		code, doc := serveFree(b.g, "POST", "/v1/chat/completions", `{"model":"auto","dendra_stream":"live","messages":[{"role":"user","content":"hi"}]}`,
			benchClient, map[string]string{"X-Dendra-Trial": takeToken(t, b.g, benchClient)})
		if code != 200 || b.relay.hash != "" || benchMeta(t, doc)["ignored_params"].([]any)[0] != liveParam {
			t.Errorf("HTTP %d, live %q: %v", code, b.relay.hash, doc)
		}
	})
	t.Run("a committee that votes", func(t *testing.T) {
		b := newWordsBench(t, map[string]string{"DENDRA_COMMITTEE_K": "1"}, func(s *scribe) { s.answer("one two") })
		chain := strings.Replace(settleBenchChain, `"verification_mode":1`, `"verification_mode":0`, 1)
		if err := os.WriteFile(filepath.Join(b.dir, "bin", "dendrad"), []byte(chain), 0700); err != nil {
			t.Fatal(err)
		}
		if got := b.question(askWords).rest(); got != "role, finish stop, tail replayed, done" || b.relay.liveHash() != "" {
			t.Errorf("the reply is %s, live %q\n%s", got, b.relay.liveHash(), b.log.String())
		}
	})
}

// A reader who leaves stops nothing: the miner answered, and it is paid.
func TestAReaderWhoLeaves(t *testing.T) {
	left := make(chan bool)
	b := newWordsBench(t, nil, func(s *scribe) {
		s.write("one two ")
		<-left
		s.write("three ")
		time.Sleep(time.Second)
		s.answer("one two three four")
	})
	r := b.question(askWords)
	r.until("words")
	r.leave()
	time.Sleep(200 * time.Millisecond)
	close(left)
	b.paidOnce()
	b.until("the end of the reads", 5*time.Second, func() bool {
		before := b.relay.count(live.Route)
		time.Sleep(500 * time.Millisecond)
		return b.relay.count(live.Route) == before
	})
	b.money("after the payment", b.fee()+openGasPaid+settleGasPaid, 0)
}

// The held reads: one read waits where a gateway asked every three seconds, and never a storm of them.
func TestHeldReadsOfTheAnswer(t *testing.T) {
	for _, c := range []struct {
		name       string
		set        func(*wordsRelay)
		after      time.Duration
		late       time.Duration
		least, max int
	}{
		{"a relay that holds", func(*wordsRelay) {}, 1500 * time.Millisecond, 500 * time.Millisecond, 2, 2},
		{"an old relay", func(r *wordsRelay) { r.old = true }, 1500 * time.Millisecond, 3 * time.Second, 3, 3},
		{"a relay that lies", func(r *wordsRelay) { r.hasty = true }, 1500 * time.Millisecond, 700 * time.Millisecond, 5, 10},
		{"an answer that does not open", func(r *wordsRelay) { r.answer = map[string]any{"nonce": "00", "ct": "00"} }, 4 * time.Second, 3 * time.Second, 3, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The delay is read on the clock of this machine: a busy one misses it now and then, a gateway that asks too
			// late or too often misses it every time.
			for tries := 3; ; tries-- {
				sealed := make(chan time.Time, 1)
				b := newWordsBench(t, nil, func(s *scribe) {
					time.Sleep(c.after)
					s.answer("one two")
					sealed <- time.Now()
				})
				c.set(b.relay)
				r := b.question(`"stream":true`)
				late := time.Since(<-sealed)
				if r.rest(); r.screen != "one two" {
					t.Fatalf("%q on the screen", r.screen)
				}
				n := b.relay.count("res") // the last one is of the counts the miner reported (jobTokens)
				if late <= c.late && n >= c.least && n <= c.max {
					return
				}
				said := fmt.Sprintf("the answer came %s after it was sealed, in %d reads; want under %s, and %d to %d reads", late, n, c.late, c.least, c.max)
				if tries == 1 {
					t.Fatal(said)
				}
				t.Log(said)
			}
		})
	}
}

func TestWaitUntil(t *testing.T) {
	now := time.Now()
	for left, want := range map[time.Duration]int{-time.Second: 0, 300 * time.Millisecond: 1, 2500 * time.Millisecond: 3, time.Hour: relayWait} {
		if got := waitUntil(now.Add(left)); got != want {
			t.Errorf("%s before the deadline, the wait is %d s, want %d", left, got, want)
		}
	}
	if client := newRelayClient("", "", nil).http.Timeout; client <= relayWait*time.Second {
		t.Errorf("the client gives a read up after %s, the relay holds it %d s", client, relayWait)
	}
}

// silentReply is an open reply on a recorder, with the clock of the bubble.
func silentReply(limit int) (*liveReply, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	ctx, leave := context.WithCancel(context.Background())
	return &liveReply{w: w, ctx: ctx, leave: leave, limit: limit, check: func(string) bool { return false }, logf: func(string, ...any) {}}, w
}

func textPiece(text string) live.Piece { return live.Piece{Kind: live.KindText, Payload: []byte(text)} }

func TestALineAtLeastEveryFifteenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentReply(1000)
		l.begin("")
		time.Sleep(61 * time.Second)
		l.mu.Lock()
		if n := strings.Count(w.Body.String(), "\n: ") + strings.Count(w.Body.String(), "\n\n: "); n < 4 {
			t.Errorf("%d comment lines in a silent minute, want 4:\n%s", n, w.Body.String())
		}
		l.mu.Unlock()
		l.close()
		size := w.Body.Len()
		l.take(textPiece("late ")) // read just before the end
		time.Sleep(time.Minute)
		if w.Body.Len() != size {
			t.Error("a line was written after the reply was over")
		}
	})
}

// The checks leave time between them, more when they are slow, and the last words do not wait for another piece.
func TestThePaceOfTheChecks(t *testing.T) {
	pace := func(t *testing.T, took time.Duration, words, least, most int) {
		l, w := silentReply(1 << 20)
		checks := 0
		l.check = func(string) bool {
			checks++
			if took > 0 {
				time.Sleep(took)
			}
			return false
		}
		l.begin("")
		for range words {
			l.take(textPiece("word "))
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(3 * time.Second)
		l.close()
		if checks < least || checks > most {
			t.Errorf("checks of %s: %d of them for %d words, one every 100 ms; want %d to %d", took, checks, words, least, most)
		}
		if n := strings.Count(w.Body.String(), "word "); n != words {
			t.Errorf("%d words shown out of %d", n, words)
		}
	}
	synctest.Test(t, func(t *testing.T) { pace(t, 0, 100, 24, 27) })
	pace(t, 100*time.Millisecond, 25, 3, 5) // in real time: a check that sleeps holds the lock, and the bubble's clock
}

// What is shown before the answer is bounded by what the answer may be: 8 bytes a token and 1 KiB.
func TestTheWordsAreBounded(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	w := httptest.NewRecorder()
	l := b.g.liveReplyFor(w, httptest.NewRequest("POST", "/", nil), json.RawMessage(`"live"`), 2048)
	if l.limit != 17<<10 {
		t.Fatalf("2048 tokens may show %d bytes", l.limit)
	}
	l.begin("")
	defer l.close()
	piece := strings.Repeat("words ", 512) // 3072 bytes: five of them fit
	var why string
	for n := 0; n < 5; n++ {
		if why = l.take(textPiece(piece)); why != "" {
			t.Fatalf("piece %d: %s", n, why)
		}
	}
	if why = l.take(textPiece(piece)); why == "" {
		t.Fatal("18 KiB of words were taken for an answer of 2048 tokens")
	}
	time.Sleep(2 * livePace)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.text) > l.limit || !l.stopped || l.shown > l.limit {
		t.Errorf("%d bytes kept and %d shown", len(l.text), l.shown)
	}
}

// deafWriter is the connection of a reader that takes nothing.
type deafWriter struct{ *httptest.ResponseRecorder }

func (deafWriter) Write([]byte) (int, error) { return 0, errors.New("the reader is gone") }

func TestAReaderThatTakesNothing(t *testing.T) {
	l, w := silentReply(1000)
	l.w = deafWriter{w}
	l.begin("")
	if !l.gone || l.ctx.Err() == nil {
		t.Error("the words are still read for a reader that takes nothing")
	}
	if !l.isBegun() {
		t.Error("the reply forgot that its status has left")
	}
	l.take(textPiece("one "))
	l.finish("one", "stop", usage{}, &dendraMeta{ServedAs: map[string]any{}})
	l.close()
}

// A relay that stops giving pieces is left alone after three reads, and the answer still comes from its own.
func TestASilentRelayIsLeftAlone(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) {
		time.Sleep(11 * time.Second)
		s.answer("one two")
	})
	b.relay.broken = true
	r := b.question(askWords)
	if got := r.rest(); got != "role, accepted, finish stop, tail replayed, done" || r.screen != "one two" {
		t.Errorf("the reply is %s with %q on the screen", got, r.screen)
	}
	if n := b.relay.count(live.Route); n != liveTries {
		t.Errorf("the pieces were asked for %d times, want %d", n, liveTries)
	}
}

// What the miner withdrew counts in the receipt, whatever the order and the length of its runs.
func TestEveryWordShownCounts(t *testing.T) {
	for _, c := range []struct {
		runs    []string
		matches bool
	}{
		{[]string{"one ", "one two ", "one two three "}, true},
		{[]string{"one two ", "one ", ""}, true},
		{[]string{"two ", "one two ", "one "}, false},
		{[]string{"one two ", "two ", "one "}, false},
		{[]string{"one two three four five ", "one "}, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			l, _ := silentReply(1000)
			var log strings.Builder
			l.logf = func(format string, args ...any) { fmt.Fprintf(&log, format, args...) }
			l.begin("")
			for n, words := range c.runs {
				l.take(live.Piece{Kind: live.KindText, Payload: []byte(words), Restart: n > 0})
				time.Sleep(time.Second)
			}
			meta := &dendraMeta{ServedAs: map[string]any{}}
			l.finish("one two three four", "stop", usage{}, meta)
			l.close()
			if meta.Live == nil || meta.Live.Matches != c.matches || (log.Len() == 0) != c.matches {
				t.Errorf("runs %q: the receipt says %+v and the journal %q, want %v", c.runs, meta.Live, log.String(), c.matches)
			}
		})
	}
}

// Words that wait for the pace of the checks are refused by the timer, and the journal says it as well.
func TestARefusalFoundByTheTimerIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentReply(1000)
		var log strings.Builder
		l.logf = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
		l.check = func(text string) bool { return strings.Contains(text, "two") }
		l.begin("")
		l.take(textPiece("one "))
		if why := l.take(textPiece("two ")); why != "" {
			t.Fatalf("the second check did not wait for its time: %s", why)
		}
		time.Sleep(time.Second)
		l.close()
		if strings.Contains(w.Body.String(), "two ") {
			t.Error("refused words were shown")
		}
		if got := log.String(); strings.Count(got, "the content check refused them") != 1 || strings.Contains(got, "two") {
			t.Errorf("the journal says %q, want the refusal once and none of the words", got)
		}
	})
}

// Words that the miner took back while they waited for the check are never shown.
func TestAbandonedWordsStayHidden(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentReply(1000)
		l.begin("")
		l.take(textPiece("one "))
		l.take(textPiece("two "))
		l.take(live.Piece{Kind: live.KindAbandoned})
		time.Sleep(time.Second)
		l.close()
		if got := w.Body.String(); !strings.Contains(got, "one ") || strings.Contains(got, "two ") {
			t.Errorf("want the first word and not the one taken back:\n%s", got)
		}
	})
}

// The end of a run says nothing of the next one, whose last word may still be cut.
func TestTheLastWordOfANewRunWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentReply(1000)
		l.begin("")
		l.take(textPiece("one "))
		l.take(live.Piece{Kind: live.KindEnd})
		l.take(live.Piece{Kind: live.KindText, Payload: []byte("name Sarin"), Restart: true})
		time.Sleep(time.Second)
		l.close()
		if got := w.Body.String(); !strings.Contains(got, "name ") || strings.Contains(got, "Sarin") {
			t.Errorf("want the whole word and not the cut one:\n%s", got)
		}
	})
}

// The page is on another origin than the gateway, and no cache may keep a reply.
func TestHeadersOfALiveReply(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) { s.answer("one") })
	b.g.cfg.corsOrigin = "https://chat.example"
	r := b.question(askWords)
	r.rest()
	for name, want := range map[string]string{
		"Access-Control-Allow-Origin": "https://chat.example", "Cache-Control": "no-cache", "Content-Type": "text/event-stream",
	} {
		if got := r.header.Get(name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
}

// A reader that asks and never takes a byte of an answer larger than the buffers. The miner is paid, and the connection
// does not stay open.
func TestAStalledReaderIsLetGo(t *testing.T) {
	b := newWordsBench(t, nil, func(s *scribe) { s.answer(strings.Repeat("words and words ", 400000)) })
	closed := make(chan bool, 1)
	front := httptest.NewUnstartedServer(b.g)
	front.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- true
		}
	}
	front.Start()
	t.Cleanup(front.Close)
	c, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() }) // before the front, which waits for it
	c.(*net.TCPConn).SetReadBuffer(4096)
	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],` + askWords + `}`
	fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nX-Dendra-Trial: %s\r\nContent-Length: %d\r\n\r\n%s",
		takeToken(t, b.g, benchClient), len(body), body)
	b.paidOnce()
	select {
	case <-closed:
	case <-time.After(liveStall + 10*time.Second):
		t.Error("the connection of a reader that takes nothing is still open")
	}
}

// roundTrip is a relay without a network, for the clock of a bubble.
type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req), nil }

// Reads that fail now and then, a refused pace among them, do not end the words: only three in a row do.
func TestTheWordsOutliveAFewFailedReads(t *testing.T) {
	for _, c := range []struct {
		statuses []int
		shown    bool
	}{
		{[]int{429, 500, 200, 429, 500, 200, 429}, true},
		{[]int{200, 429, 429, 429}, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			key := make([]byte, 32)
			sealer, err := live.NewSealer(key, "job", "dm1")
			if err != nil {
				t.Fatal(err)
			}
			frame, _, err := sealer.Text("one ")
			if err != nil {
				t.Fatal(err)
			}
			opener, err := live.NewOpener(key, "job", "dm1")
			if err != nil {
				t.Fatal(err)
			}
			reads := 0
			relay := newRelayClient("http://relay", "", nil)
			relay.http.Transport = roundTrip(func(*http.Request) *http.Response {
				status, got := http.StatusOK, live.Reading{}
				if reads < len(c.statuses) {
					status = c.statuses[reads]
				} else if reads == len(c.statuses) {
					got = live.Reading{Run: hex.EncodeToString(frame[1 : 1+live.RunSize]), Next: 1, Pieces: [][]byte{frame}}
				} else {
					got.Closed = true
				}
				reads++
				raw, _ := json.Marshal(got)
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(raw)))}
			})
			l, w := silentReply(1000)
			l.begin("")
			why := l.read(l.ctx, relay, "job__dm1", "token", opener)
			l.close()
			if got := strings.Contains(w.Body.String(), "one "); got != c.shown || (why == "") != c.shown {
				t.Errorf("reads %v then a word: shown %v, and the reads stopped for %q; want shown %v", c.statuses, got, why, c.shown)
			}
		})
	}
}

// liveTrace is what a recorded live reply told its reader, in order: each event, and each run of words in quotes.
func liveTrace(t *testing.T, body string) (trace string) {
	t.Helper()
	var told []string
	for line := range strings.SplitSeq(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var chunk liveChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("%v: %s", err, data)
		}
		if e := chunk.Dendra.Live; e.Event != "" {
			told = append(told, strings.TrimSpace(e.Event+" "+e.Phase+" "+e.Query))
		} else if len(chunk.Choices) == 1 && chunk.Choices[0].Delta.Content != "" {
			told = append(told, fmt.Sprintf("%q", chunk.Choices[0].Delta.Content))
		}
	}
	return strings.Join(told, ", ")
}

// silentSearchReply is silentReply for a question whose miner was offered a search, already begun.
func silentSearchReply() (*liveReply, *httptest.ResponseRecorder) {
	l, w := silentReply(1000)
	l.search = &searchAsk{offer: seal.OfferSearch}
	l.begin("")
	return l, w
}

func searchingPiece(query string) live.Piece {
	return live.Piece{Kind: live.KindSearch, Payload: append([]byte{live.PhaseSearching}, query...)}
}

// Once the content check has stopped the words, the screen gets no news of a search either.
func TestNoLiveSearchAfterTheWordsStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentSearchReply()
		l.check = func(text string) bool { return strings.Contains(text, "two") }
		l.take(searchingPiece("tea"))
		l.take(textPiece("one "))
		l.take(textPiece("two ")) // refused when its time comes
		time.Sleep(time.Second)
		l.take(live.Piece{Kind: live.KindSearch, Payload: []byte{live.PhaseReading, 3}})
		l.close()
		if got, want := liveTrace(t, w.Body.String()), `status accepted, search searching tea, status writing, "one "`; got != want {
			t.Errorf("the reader was told\n     %s\nwant %s", got, want)
		}
	})
}

// A miner that writes, searches and writes again is shown as writing again, and not as still searching.
func TestLiveWritingIsToldAgainAfterASearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentSearchReply()
		l.take(textPiece("one "))
		time.Sleep(time.Second)
		l.take(searchingPiece("tea"))
		l.take(textPiece("two "))
		time.Sleep(time.Second)
		l.close()
		if got, want := liveTrace(t, w.Body.String()), `status accepted, status writing, "one ", search searching tea, status writing, "two "`; got != want {
			t.Errorf("the reader was told\n     %s\nwant %s", got, want)
		}
	})
}

// The last word of a search answer waits, since it could begin an address. The end of the run shows it, before the sealed answer.
func TestLiveLastWordsOfASearchAreShownAtTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentSearchReply()
		l.take(textPiece("Tea is good"))
		time.Sleep(time.Second)
		if got, want := liveTrace(t, w.Body.String()), `status accepted, status writing, "Tea is "`; got != want {
			t.Fatalf("while the miner writes, the reader was told\n     %s\nwant %s", got, want)
		}
		l.take(live.Piece{Kind: live.KindEnd})
		time.Sleep(time.Second)
		l.close()
		if got, want := liveTrace(t, w.Body.String()), `status accepted, status writing, "Tea is ", "good"`; got != want {
			t.Errorf("after the end of the run, the reader was told\n     %s\nwant %s", got, want)
		}
	})
}

// With a search too, words that the miner took back while they waited for the check are never shown.
func TestAbandonedWordsOfASearchStayHidden(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, w := silentSearchReply()
		l.take(textPiece("one "))
		l.take(textPiece("two "))
		l.take(live.Piece{Kind: live.KindAbandoned})
		time.Sleep(time.Second)
		l.close()
		if got, want := liveTrace(t, w.Body.String()), `status accepted, status writing, "one "`; got != want {
			t.Errorf("the reader was told\n     %s\nwant %s", got, want)
		}
	})
}
