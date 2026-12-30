package main

// The pieces of an answer through a real relay over HTTP: who may send and read them, what the
// relay keeps, and what a stranger cannot take from the others.

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
)

var liveKey = bytes.Repeat([]byte{0x11}, 32)

// clock is a time the test moves, read by the handlers of the server.
type clock struct {
	mu  sync.Mutex
	now float64
}

func (c *clock) read() float64 { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(s float64) { c.mu.Lock(); defer c.mu.Unlock(); c.now += s }

func liveServer(t *testing.T, mutate func(*config)) (*relay, *httptest.Server, *clock) {
	t.Helper()
	r, srv := waitServer(t, mutate)
	c := &clock{now: 1_000_000}
	r.now = c.read
	return r, srv, c
}

// livePrompt is the body of a request that asks for the pieces of its answer.
func livePrompt(t *testing.T, job, miner string) string {
	t.Helper()
	hash, ok := live.TokenHash(live.Token(liveKey, job, miner))
	if !ok {
		t.Fatal("no token hash")
	}
	return `{"client_eph_pk":"aa","nonce":"bb","ct":"cc","live":"` + hash + `"}`
}

// liveJob is one request with its miner's sealer and its client's opener.
type liveJob struct {
	t      *testing.T
	base   string
	key    string
	token  string
	sealer *live.Sealer
	opener *live.Opener
}

func newLiveJob(t *testing.T, base, job, miner string) *liveJob {
	t.Helper()
	deposit(t, base, "req/"+job+"__"+miner, livePrompt(t, job, miner))
	return joinLiveJob(t, base, job, miner)
}

func joinLiveJob(t *testing.T, base, job, miner string) *liveJob {
	t.Helper()
	sealer, err := live.NewSealer(liveKey, job, miner)
	if err != nil {
		t.Fatal(err)
	}
	opener, err := live.NewOpener(liveKey, job, miner)
	if err != nil {
		t.Fatal(err)
	}
	return &liveJob{t, base, job + "__" + miner, live.Token(liveKey, job, miner), sealer, opener}
}

func (j *liveJob) words(words string) []byte {
	j.t.Helper()
	frame, _, err := j.sealer.Text(words)
	if err != nil {
		j.t.Fatal(err)
	}
	return frame
}

func (j *liveJob) post(frame []byte) (int, string) {
	j.t.Helper()
	code, body, _ := postBody(j.t, j.base, "live/"+j.key, frame, map[string]string{live.TokenHeader: j.token})
	return code, string(body)
}

func (j *liveJob) stored(frame []byte, next int) {
	j.t.Helper()
	if code, body := j.post(frame); code != http.StatusOK || body != `{"next":`+strconv.Itoa(next)+`,"ok":true}` {
		j.t.Fatalf("the piece before %d: %d %s", next, code, body)
	}
}

func (j *liveJob) get(query, prefer string) (heldAnswer, live.Reading) {
	headers := map[string]string{live.TokenHeader: j.token}
	if prefer != "" {
		headers["Prefer"] = prefer
	}
	got := ask(j.base, "live/"+j.key+query, headers)
	var reading live.Reading
	if got.code == http.StatusOK {
		if err := json.Unmarshal([]byte(got.body), &reading); err != nil {
			j.t.Errorf("%s: %v", got.body, err)
		}
	}
	return got, reading
}

// read asks for what follows the last opened piece and opens it.
func (j *liveJob) read(prefer string) (text string, closed bool) {
	j.t.Helper()
	run, next := j.opener.Position()
	query := "?from=" + strconv.Itoa(int(next))
	if run != "" {
		query += "&run=" + run
	}
	got, reading := j.get(query, prefer)
	if got.code != http.StatusOK {
		j.t.Fatalf("GET %s: %d %s", query, got.code, got.body)
	}
	for _, frame := range reading.Pieces {
		piece, err := j.opener.Open(frame)
		if err != nil {
			j.t.Fatal(err)
		}
		if piece.Kind == live.KindText {
			text += string(piece.Payload)
		}
	}
	return text, reading.Closed
}

func TestPiecesGoFromTheMinerToTheClient(t *testing.T) {
	r, srv, now := liveServer(t, nil)
	j := newLiveJob(t, srv.URL, "job1", "dm1a")
	if got, reading := j.get("", ""); got.code != http.StatusOK || got.body != `{"run":"","next":0,"closed":false,"pieces":[]}` || reading.Closed {
		t.Fatalf("before the first piece: %d %s", got.code, got.body)
	}
	first := j.words("Hello")
	got, delay := during(t, r, func() heldAnswer { a, _ := j.get("?from=0", "wait=10"); return a }, func() { j.stored(first, 1) })
	if got.code != http.StatusOK || delay > 300*time.Millisecond || got.head.Get("Preference-Applied") != "wait=10" {
		t.Fatalf("the first piece: %d after %s, %v", got.code, delay, got.head)
	}
	if text, closed := j.read("wait=10"); text != "Hello" || closed {
		t.Fatalf("read %q %t", text, closed)
	}
	j.stored(first, 1) // the miner did not get its answer and sends the same bytes again
	j.stored(j.words(", "), 2)
	j.stored(j.words("world"), 3)
	if text, _ := j.read(""); text != ", world" {
		t.Fatalf("read %q", text)
	}
	begin := time.Now()
	if text, closed := j.read("wait=1"); text != "" || closed || time.Since(begin) < 900*time.Millisecond {
		t.Fatalf("nothing new: %q %t after %s", text, closed, time.Since(begin))
	}
	// The sealed answer ends the stream, and tells its reader at once.
	run, next := j.opener.Position()
	got, delay = during(t, r, func() heldAnswer {
		a, _ := j.get("?from="+strconv.Itoa(int(next))+"&run="+run, "wait=10")
		return a
	}, func() { deposit(t, srv.URL, "res/job1__dm1a", `{"ct":"answer"}`) })
	if !strings.Contains(got.body, `"closed":true`) || delay > 300*time.Millisecond {
		t.Fatalf("%d %s after %s", got.code, got.body, delay)
	}
	if code, body := j.post(j.words("late")); code != http.StatusGone || body != `{"error":"closed"}` {
		t.Fatalf("a piece after the answer: %d %s", code, body)
	}
	now.add(29)
	if got, _ := j.get("", ""); got.code != http.StatusOK {
		t.Fatalf("29 s after the answer: %d", got.code)
	}
	now.add(2)
	if got, _ := j.get("", ""); got.code != http.StatusNotFound || got.body != `{"error":"stream"}` {
		t.Fatalf("31 s after the answer: %d %s", got.code, got.body)
	}
}

func TestPieceRefusals(t *testing.T) {
	r, srv, now := liveServer(t, nil)
	j := newLiveJob(t, srv.URL, "job1", "dm1a")
	first, second, third := j.words("a"), j.words("b"), j.words("c")
	other := joinLiveJob(t, srv.URL, "job1", "dm1a")
	otherFirst, otherSecond := other.words("x"), other.words("y")
	refused := func(name string, frame []byte, code int, body string) {
		t.Helper()
		if gotCode, gotBody := j.post(frame); gotCode != code || gotBody != body {
			t.Errorf("%s: %d %s, want %d %s", name, gotCode, gotBody, code, body)
		}
	}
	refused("a gap at the start", second, 409, `{"error":"seq","next":0}`)
	j.stored(first, 1)
	refused("a gap", third, 409, `{"error":"seq","next":1}`)
	refused("other bytes", append(bytes.Clone(first[:len(first)-1]), first[len(first)-1]^1), 409, `{"error":"seq","next":1}`)
	refused("a new run from its second piece", otherSecond, 409, `{"error":"seq","next":0}`)
	refused("a cut frame", first[:200], 413, `{"error":"frame"}`)
	refused("a frame of no size", first[:len(first)-1], 413, `{"error":"frame"}`)
	refused("an empty frame", nil, 413, `{"error":"frame"}`)
	refused("a frame too long", make([]byte, live.MaxFrame+1), 413, `{"error":"frame"}`)
	j.stored(second, 2)
	j.stored(otherFirst, 1) // a new run takes the place of the old one
	refused("the old run", third, 409, `{"error":"seq","next":1}`)
	refused("the old run again", second, 409, `{"error":"seq","next":1}`)
	if got, reading := j.get("?from=2&run="+strings.Repeat("0", 32), ""); got.code != http.StatusOK || reading.Next != 1 || len(reading.Pieces) != 1 || !bytes.Equal(reading.Pieces[0], otherFirst) {
		t.Errorf("a reader of another run: %s", got.body)
	}
	if got, reading := j.get("?from=1", ""); got.code != http.StatusOK || reading.Next != 1 || len(reading.Pieces) != 1 {
		t.Errorf("a reader without a run: %s", got.body)
	}

	good := j.token
	for name, token := range map[string]string{"no token": "", "another token": live.Token(liveKey, "job1", "dm1b"), "the public hash": requestedStream([]byte(livePrompt(t, "job1", "dm1a")))} {
		j.token = token
		refused(name, otherSecond, 403, `{"error":"token"}`)
		if got, _ := j.get("", "wait=5"); got.code != http.StatusForbidden || got.took > time.Second || strings.Contains(got.body, "pieces") {
			t.Errorf("%s reads: %d %s after %s", name, got.code, got.body, got.took)
		}
	}
	j.token = good
	for _, query := range []string{"?from=-1", "?from=x", "?from=1&from=2", "?run=zz", "?run=11", "?wait=3", "?from=4294967296", "?%zz"} {
		if got, _ := j.get(query, ""); got.code != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s", query, got.code, got.body)
		}
	}
	if code, _, _ := postBody(t, srv.URL, "live/job1__dm1a?from=1", otherSecond, map[string]string{live.TokenHeader: good}); code != http.StatusBadRequest {
		t.Errorf("a write with a parameter: %d", code)
	}

	// No stream: no request, a request that asks for none, a hash that is none, a time that is over.
	for name, body := range map[string]string{
		"plain": `{"ct":"a"}`, "number": `{"live":5}`, "short": `{"live":"ab"}`, "upper": `{"live":"` + strings.Repeat("AB", 32) + `"}`, "notjson": `ct`,
	} {
		deposit(t, srv.URL, "req/"+name+"__dm1a", body)
		if code, answer := joinLiveJob(t, srv.URL, name, "dm1a").post(first); code != http.StatusNotFound || answer != `{"error":"stream"}` {
			t.Errorf("%s: %d %s", name, code, answer)
		}
	}
	if code, answer := joinLiveJob(t, srv.URL, "nobody", "dm1a").post(first); code != http.StatusNotFound || answer != `{"error":"stream"}` {
		t.Errorf("no request: %d %s", code, answer)
	}
	now.add(299)
	j.stored(otherSecond, 2)
	now.add(2)
	refused("300 s after the request", other.words("z"), 404, `{"error":"stream"}`)
	// The same request sent again opens nothing: its time started once.
	deposit(t, srv.URL, "req/job1__dm1a", livePrompt(t, "job1", "dm1a"))
	refused("the request sent again", other.words("z"), 404, `{"error":"stream"}`)
	if len(r.live.streams) != 0 {
		t.Errorf("%d streams left", len(r.live.streams))
	}
}

func TestAStreamHasAnEnd(t *testing.T) {
	_, srv, now := liveServer(t, nil)
	full := func(name string, j *liveJob, frame []byte) {
		t.Helper()
		if code, body := j.post(frame); code != http.StatusInsufficientStorage || body != `{"error":"full"}` {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	runs := newLiveJob(t, srv.URL, "runs", "dm1a")
	for i := 0; i < live.MaxRuns; i++ {
		runs.stored(joinLiveJob(t, srv.URL, "runs", "dm1a").words("x"), 1)
	}
	full("a run too many", runs, runs.words("x"))

	// Three pieces a second, below the pace: neither the pieces nor the time run out first.
	big := newLiveJob(t, srv.URL, "big", "dm1a")
	most := live.MaxStreamBytes / live.MaxFrame
	for i := 1; i <= most; i++ {
		now.add(0.34)
		big.stored(big.words(strings.Repeat("a", live.MaxPayload)), i)
	}
	full("a byte too many", big, big.words(strings.Repeat("a", live.MaxPayload)))
	got, reading := big.get("", "")
	if len(got.body) > live.MaxReadBytes || len(reading.Pieces) != 5 || int(reading.Next) != 5 {
		t.Errorf("one reading: %d bytes, %d pieces, next %d", len(got.body), len(reading.Pieces), reading.Next)
	}
	total := 0
	for {
		text, _ := big.read("")
		if text == "" {
			break
		}
		total += len(text)
	}
	if total != most*live.MaxPayload {
		t.Errorf("read %d bytes of text, want %d", total, most*live.MaxPayload)
	}
}

// The limit on the number of pieces is reached on the book itself: over HTTP the size comes first.
func TestAStreamHoldsSoManyPieces(t *testing.T) {
	b, now := newLiveBook(), 1000.0
	sealer, err := live.NewSealer(liveKey, "job1", "dm1a")
	if err != nil {
		t.Fatal(err)
	}
	token := live.Token(liveKey, "job1", "dm1a")
	hash, _ := live.TokenHash(token)
	st := b.open("job1__dm1a", hash, "", now)
	frame, _, err := sealer.Text("x")
	if err != nil {
		t.Fatal(err)
	}
	st.pieces = live.MaxPieces - 1
	if _, refusal := b.add("job1__dm1a", token, frame, now); refusal != nil {
		t.Fatalf("piece %d: %+v", live.MaxPieces, refusal)
	}
	if frame, _, err = sealer.Text("x"); err != nil {
		t.Fatal(err)
	}
	if _, refusal := b.add("job1__dm1a", token, frame, now); refusal == nil || refusal.word != live.ErrorFull {
		t.Fatalf("piece %d: %+v", live.MaxPieces+1, refusal)
	}
}

func TestThePaceOfAStream(t *testing.T) {
	_, srv, now := liveServer(t, nil)
	j := newLiveJob(t, srv.URL, "job1", "dm1a")
	next := 0
	for ; next < live.PieceBurst; next++ {
		j.stored(j.words("x"), next+1)
	}
	kept := j.words("x")
	if code, body := j.post(kept); code != http.StatusTooManyRequests || body != `{"error":"pace"}` {
		t.Fatalf("piece %d at once: %d %s", next+1, code, body)
	}
	now.add(0.25)
	j.stored(kept, next+1) // the same piece passes a quarter of a second later
	if code, _ := j.post(j.words("x")); code != http.StatusTooManyRequests {
		t.Fatalf("one more: %d", code)
	}
}

// Five miners behind one address write four pieces a second for ten seconds, more than the common
// window holds. Their paid answers must still pass, and so must the reads of the gateway beside them.
func TestWritersLeaveTheWindowOfThePaidAnswer(t *testing.T) {
	r, srv, now := liveServer(t, func(c *config) { c.rateMax, c.rateWindow = 120, 10 })
	var jobs []*liveJob
	for i := 0; i < 5; i++ {
		jobs = append(jobs, newLiveJob(t, srv.URL, "job"+strconv.Itoa(i), "dm1a"))
	}
	for step := 1; step <= 40; step++ {
		for _, j := range jobs {
			j.stored(j.words("x"), step)
			if text, _ := j.read(""); text != "x" {
				t.Fatalf("step %d: read %q", step, text)
			}
		}
		now.add(0.25)
	}
	for i := range jobs {
		deposit(t, srv.URL, "res/job"+strconv.Itoa(i)+"__dm1a", `{"ct":"answer"}`)
	}
	if n := r.counters.get("http_429"); n != 0 {
		t.Fatalf("%d requests refused", n)
	}
	// The route has a bound of its own: 400 requests are in its window, 200 more pass, not one after.
	codes := map[int]int{}
	for i := 0; i < 210; i++ {
		got, _ := jobs[0].get("", "")
		codes[got.code]++
	}
	if codes[http.StatusTooManyRequests] == 0 || codes[http.StatusOK]+codes[http.StatusTooManyRequests] != 210 {
		t.Fatalf("answers %v", codes)
	}
	deposit(t, srv.URL, "req/after__dm1a", `{"ct":"a"}`)
}

// The gateway reads the answers of all its readers from one address, up to one held read a piece. Its
// token takes it out of the window of the route; a wrong one does not.
func TestTheTokenLeavesTheWindowOfThePieces(t *testing.T) {
	_, srv, _ := liveServer(t, nil)
	j := newLiveJob(t, srv.URL, "job1", "dm1a")
	j.stored(j.words("Hello"), 1)
	refused := func(n int, token string) (count int) {
		t.Helper()
		for range n {
			got := ask(srv.URL, "live/"+j.key, map[string]string{live.TokenHeader: j.token, "X-Dendra-Token": token})
			if got.code == http.StatusTooManyRequests {
				count++
			} else if got.code != http.StatusOK {
				t.Fatalf("%d %s", got.code, got.body)
			}
		}
		return count
	}
	if n := refused(live.WindowRequests+50, waitToken); n != 0 {
		t.Errorf("%d reads of the gateway refused", n)
	}
	// Its reads took nothing from the others of its address, who keep their bound: one write is counted.
	if n := refused(live.WindowRequests+50, "guess"); n != 51 {
		t.Errorf("%d reads with a wrong token refused, want 51", n)
	}
	if n := refused(1, waitToken); n != 0 {
		t.Error("the gateway is refused behind a busy address")
	}
}

// Once an answer is there its pieces go a few minutes later, whoever asks for what in the meantime.
func TestPiecesAreForgottenByOrdinaryTraffic(t *testing.T) {
	for _, kind := range []string{"req", "res"} {
		t.Run(kind, func(t *testing.T) {
			r, srv, now := liveServer(t, nil)
			deposit(t, srv.URL, "req/job2__dm1a", `{"ct":"a"}`)
			answered, silent := newLiveJob(t, srv.URL, "job1", "dm1a"), newLiveJob(t, srv.URL, "job3", "dm1a")
			answered.stored(answered.words("Hello"), 1)
			silent.stored(silent.words("Hello"), 1)
			deposit(t, srv.URL, "res/job1__dm1a", `{"ct":"answer"}`)
			held := func() int { r.live.mu.Lock(); defer r.live.mu.Unlock(); return len(r.live.streams) }
			for i, step := range []struct {
				after float64
				want  int
			}{{live.StreamAfterlife.Seconds(), 2}, {1, 1}, {live.StreamLife.Seconds(), 0}} {
				now.add(step.after)
				path := "req/other" + strconv.Itoa(i) + "__dm1a"
				if kind == "res" {
					path = "res/job2__dm1a"
				}
				deposit(t, srv.URL, path, `{"ct":"a"}`)
				if n := held(); n != step.want {
					t.Errorf("step %d: %d streams in memory, want %d", i, n, step.want)
				}
			}
		})
	}
}

// A client whose requests nobody answered finds its places again when their time is over, and so does
// a table that such clients filled.
func TestExpiredStreamsGiveTheirPlacesBack(t *testing.T) {
	b, now := newLiveBook(), 1000.0
	open := func(name, client string) bool { return b.open(name, "hash", client, now) != nil }
	for i := range live.MaxStreams - live.ReservedStreams {
		if !open("job"+strconv.Itoa(i), "client"+strconv.Itoa(i/live.StreamsPerClient)) {
			t.Fatalf("place %d is refused", i)
		}
	}
	if open("late", "client0") || open("late", "somebody else") {
		t.Fatal("a place too many")
	}
	now += live.StreamLife.Seconds() + 1
	if !open("late", "client0") {
		t.Error("the places of dead requests are never given back")
	}
}

// Strangers who paid for their jobs open as many streams as they can. The gateway, on its token,
// still finds every place kept for it.
func TestHostileStreamsLeaveTheGatewayItsPlaces(t *testing.T) {
	c37 := newC37Tables([]string{"dm1a", "dm1b", "dm1c", "dm1d"})
	jobs := newFakeJobs(map[string]string{})
	r, srv, _ := liveServer(t, func(c *config) { c.signMode, c.requestPrice = "enforce", 1000 })
	r.jobs, r.jobDocReader, r.committeeReader = jobs, c37.readJob, c37.readCommittee
	streams := func() int { r.live.mu.Lock(); defer r.live.mu.Unlock(); return len(r.live.streams) }
	height := uint64(0)
	for i := 0; i < 10; i++ {
		client := newTestKey(t)
		job := "jobHostile" + strconv.Itoa(i)
		c37.feeds[job], jobs.table[job] = "1000", client.address
		before := streams()
		for _, miner := range c37.committee {
			height++
			key, body := job+"__"+miner, []byte(livePrompt(t, job, miner))
			if code, answer, _ := postBody(t, srv.URL, "req/"+key, body, swHeaders(t, client, "req", key, body, miner, height)); code != http.StatusOK {
				t.Fatalf("the request itself is always stored: %d %s", code, answer)
			}
		}
		if got := streams() - before; i < 8 && got != live.StreamsPerClient || i >= 8 && got != 0 {
			t.Fatalf("client %d took %d places", i, got)
		}
	}
	for i := 0; i < live.ReservedStreams; i++ {
		j := newLiveJob(t, srv.URL, "gateway"+strconv.Itoa(i), "dm1a")
		j.stored(j.words("x"), 1)
	}
	// The table is full: the next request is stored as usual, without a stream.
	last := newLiveJob(t, srv.URL, "last", "dm1a")
	if code, body := last.post(last.words("x")); code != http.StatusNotFound || streams() != live.MaxStreams {
		t.Fatalf("past the last place: %d %s, %d streams", code, body, streams())
	}
}

// The gateway may sign its requests as well as show its token: the token decides.
func TestASignedRequestWithTheTokenTakesAReservedPlace(t *testing.T) {
	r := newTestRelay(t, func(c *config) { c.token = waitToken })
	body := []byte(livePrompt(t, "job1", "dm1a"))
	if st := r.openPieces("job1__dm1a", body, "dendra1gateway", true); st == nil || st.client != "" {
		t.Fatalf("%+v", st)
	}
	if st := r.openPieces("job2__dm1a", body, "dendra1payer", false); st == nil || st.client != "dendra1payer" {
		t.Fatalf("%+v", st)
	}
}

// Nothing of a stream is written, listed or counted, and a relay that restarts in the middle of one
// loses the pieces and nothing else.
func TestPiecesLiveInMemoryOnly(t *testing.T) {
	r, srv, now := liveServer(t, nil)
	j := newLiveJob(t, srv.URL, "job1", "dm1a")
	list := ask(srv.URL, "list", nil).body
	stats := func() string {
		return ask(srv.URL, "stats", map[string]string{"X-Dendra-Token": waitToken}).body
	}
	before := r.counters.get("http_200")
	frame := j.words("Hello")
	j.stored(frame, 1)
	j.read("")
	if code, _ := j.post(j.words("x")[:100]); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a cut frame: %d", code)
	}
	if r.counters.get("http_200") != before || r.counters.get("http_413") != 0 {
		t.Error("the pieces are counted")
	}
	if got := ask(srv.URL, "list", nil).body; got != list {
		t.Errorf("the list changed: %s", got)
	}
	if got := stats(); strings.Contains(got, "live") || strings.Contains(got, "job1") {
		t.Errorf("/stats: %s", got)
	}
	err := filepath.WalkDir(r.cfg.storeDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil && (bytes.Contains(raw, frame[21:60]) || strings.Contains(path, live.Route+"/")) {
			t.Errorf("%s holds a piece", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// A reader is waiting when the relay stops.
	run, next := j.opener.Position()
	gone, _ := during(t, r, func() heldAnswer {
		a, _ := j.get("?from="+strconv.Itoa(int(next))+"&run="+run, "wait=20")
		return a
	}, func() {
		srv.Listener.Close() // first, or the client opens a new connection and asks again
		srv.CloseClientConnections()
	})
	if gone.code != 0 {
		t.Errorf("the cut reader got %d %s", gone.code, gone.body)
	}
	cfg := r.cfg
	again := newRelay(cfg)
	again.now, again.registry = now.read, r.registry
	if _, err := again.bootStore(); err != nil {
		t.Fatal(err)
	}
	after := testServer(t, again)
	j.base = after.URL
	if code, body := j.post(j.words("more")); code != http.StatusNotFound || body != `{"error":"stream"}` {
		t.Errorf("a piece after the restart: %d %s", code, body)
	}
	if got, _ := j.get("", "wait=5"); got.code != http.StatusNotFound || got.took > time.Second {
		t.Errorf("a read after the restart: %d after %s", got.code, got.took)
	}
	deposit(t, after.URL, "res/job1__dm1a", `{"ct":"answer"}`)
	if got := ask(after.URL, "res/job1__dm1a", nil); got.code != http.StatusOK || got.body != `{"ct":"answer"}` {
		t.Errorf("the paid answer after the restart: %d %s", got.code, got.body)
	}
}

// The deposit wakes the miner, and the miner may answer faster than the relay ends its own answer.
func TestAWokenMinerFindsTheStreamOpen(t *testing.T) {
	r, srv, _ := liveServer(t, nil)
	body := []byte(livePrompt(t, "job1", "dm1a"))
	r.waits.mu.Lock() // the wake-up stops here
	done := make(chan int, 1)
	go func() { done <- depositNow(r, "req/job1__dm1a", body) }()
	var got heldAnswer
	observeBeforeWake(t, r, "job1__dm1a", done, func() {
		j := joinLiveJob(t, srv.URL, "job1", "dm1a")
		got, _ = j.get("", "")
	})
	if code := <-done; code != http.StatusOK || got.code != http.StatusOK {
		t.Fatalf("deposit %d, stream %d", code, got.code)
	}
}

// A request that could not be stored keeps no place.
func TestARefusedRequestKeepsNoPlace(t *testing.T) {
	r, srv, _ := liveServer(t, nil)
	r.store.used["req"] = r.cfg.kindBudget
	code, _, _ := postBody(t, srv.URL, "req/job1__dm1a", []byte(livePrompt(t, "job1", "dm1a")), map[string]string{"X-Dendra-Token": waitToken})
	if code != http.StatusInsufficientStorage || len(r.live.streams) != 0 {
		t.Fatalf("%d, %d streams", code, len(r.live.streams))
	}
}

// How long a comparison takes cannot be read from outside a test, so the source is.
func TestTheTokenIsComparedInConstantTime(t *testing.T) {
	src := string(readFileOf(t, "live.go"))
	_, find, ok := strings.Cut(src, "func (b *liveBook) find(")
	find, _, _ = strings.Cut(find, "\n}\n")
	if !ok || !strings.Contains(find, "subtle.ConstantTimeCompare([]byte(hash), []byte(st.hash)) != 1") {
		t.Error("find does not compare the hash of the token in constant time")
	}
	for _, plain := range []string{"st.hash ==", "st.hash !=", "== st.hash", "!= st.hash", "EqualFold(", "bytes.Equal("} {
		if strings.Contains(src, plain) {
			t.Errorf("live.go compares with %q", plain)
		}
	}
	// Both doors go through find before they touch the stream.
	if n := strings.Count(src, "b.find(key, token, now)"); n != 2 {
		t.Errorf("%d callers of find, 2 expected", n)
	}
}
