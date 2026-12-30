package main

// Held requests, seen from outside: every case here is plain HTTP against a relay.

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const waitToken = "tttttttttttttttttttttttttttttttt"

// waitServer is a relay with a token, its default window, and a registry that knows dm1a and dm1b.
func waitServer(t *testing.T, mutate func(*config)) (*relay, *httptest.Server) {
	t.Helper()
	r := newTestRelay(t, func(c *config) {
		c.token = waitToken
		if mutate != nil {
			mutate(c)
		}
	})
	r.registry = newFakeRegistry(map[string]string{"dm1a": "dendra1op", "dm1b": "dendra1op"})
	return r, testServer(t, r)
}

type heldAnswer struct {
	code int
	body string
	head http.Header
	took time.Duration
}

// ask sends one GET and measures it. It never fails the test itself, since it runs beside it.
func ask(base, path string, headers map[string]string) heldAnswer {
	req, err := http.NewRequest(http.MethodGet, base+"/"+path, nil)
	if err != nil {
		return heldAnswer{body: err.Error()}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	begin := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return heldAnswer{body: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return heldAnswer{resp.StatusCode, string(body), resp.Header, time.Since(begin)}
}

func deposit(t *testing.T, base, path, body string) {
	t.Helper()
	if code, answer, _ := postBody(t, base, path, []byte(body), map[string]string{"X-Dendra-Token": waitToken}); code != http.StatusOK {
		t.Fatalf("POST %s: %d %s", path, code, answer)
	}
}

// during starts the read, makes the deposit once the read is under way, and answers how long after
// the deposit the read came back.
func during(t *testing.T, r *relay, read func() heldAnswer, act func()) (heldAnswer, time.Duration) {
	t.Helper()
	got := make(chan heldAnswer, 1)
	go func() { got <- read() }()
	deadline := time.After(30 * time.Second)
	for r.waits.size() != 1 {
		select {
		case early := <-got:
			t.Fatalf("the request was not held: %d in %s", early.code, early.took)
		case <-deadline:
			t.Fatal("the read did not register a waiter")
		case <-time.After(time.Millisecond):
		}
	}
	act()
	begin := time.Now()
	return <-got, time.Since(begin)
}

func TestAHeldListIsToldOfItsRequestAtOnce(t *testing.T) {
	r, srv := waitServer(t, nil)
	tag := ask(srv.URL, "list?suffix=__dm1a", nil).head.Get("ETag")
	read := func() heldAnswer {
		return ask(srv.URL, "list?suffix=__dm1a", map[string]string{"If-None-Match": tag, "Prefer": "wait=10"})
	}
	got, delay := during(t, r, read, func() {
		deposit(t, srv.URL, "req/j0__dm1b", `{"ct":"b"}`) // for another miner: it wakes nobody here
		deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	})
	if got.code != http.StatusOK || !strings.Contains(got.body, "j1__dm1a") || delay > 300*time.Millisecond {
		t.Fatalf("%d after %s: %s", got.code, delay, got.body)
	}
	if got.head.Get("Preference-Applied") != "wait=10" || got.head.Get(listSuffixHeader) != "__dm1a" || got.head.Get("ETag") == tag {
		t.Fatalf("headers %v", got.head)
	}
}

func TestAHeldListEndsWithTheAnswerOfToday(t *testing.T) {
	_, srv := waitServer(t, nil)
	first := ask(srv.URL, "list?suffix=__dm1a", nil)
	got := ask(srv.URL, "list?suffix=__dm1a", map[string]string{"If-None-Match": first.head.Get("ETag"), "Prefer": "wait=1"})
	if got.code != http.StatusNotModified || got.took < 900*time.Millisecond || got.took > 3*time.Second {
		t.Fatalf("%d after %s", got.code, got.took)
	}
	if got.head.Get("Preference-Applied") != "wait=1" || got.head.Get("ETag") != first.head.Get("ETag") || got.body != "" {
		t.Fatalf("%v %q", got.head, got.body)
	}
}

func TestAChangedListIsAnsweredAtOnceAndSaysSo(t *testing.T) {
	_, srv := waitServer(t, nil)
	tag := ask(srv.URL, "list?suffix=__dm1a", nil).head.Get("ETag")
	deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	got := ask(srv.URL, "list?suffix=__dm1a", map[string]string{"If-None-Match": tag, "Prefer": "wait=10"})
	if got.code != http.StatusOK || got.took > time.Second || got.head.Get("Preference-Applied") != "wait=10" {
		t.Fatalf("%d after %s, %v", got.code, got.took, got.head)
	}
}

func TestAHeldAnswer(t *testing.T) {
	r, srv := waitServer(t, nil)
	deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	read := func() heldAnswer { return ask(srv.URL, "res/j1__dm1a", map[string]string{"Prefer": "wait=10"}) }
	got, delay := during(t, r, read, func() { deposit(t, srv.URL, "res/j1__dm1a", `{"ct":"answer"}`) })
	if got.code != http.StatusOK || got.body != `{"ct":"answer"}` || delay > 300*time.Millisecond || got.head.Get("Preference-Applied") != "wait=10" {
		t.Fatalf("%d after %s: %s %v", got.code, delay, got.body, got.head)
	}
	if again := read(); again.code != http.StatusOK || again.took > time.Second || again.head.Get("Preference-Applied") != "wait=10" {
		t.Fatalf("an answer already there: %d after %s, %v", again.code, again.took, again.head)
	}
	deposit(t, srv.URL, "req/j2__dm1a", `{"ct":"a"}`)
	if none := ask(srv.URL, "res/j2__dm1a", map[string]string{"Prefer": "wait=1"}); none.code != http.StatusNotFound || none.took < 900*time.Millisecond ||
		none.body != `{"error":"not found"}` || none.head.Get("Preference-Applied") != "wait=1" {
		t.Fatalf("no answer: %d after %s, %s %v", none.code, none.took, none.body, none.head)
	}
}

// What is not held is answered as it is today, at once, and without the header.
func TestWhatIsNotHeld(t *testing.T) {
	r, srv := waitServer(t, nil)
	deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	noRegistry, bare := waitServer(t, nil)
	noRegistry.registry = nil
	_, hurried := waitServer(t, func(c *config) { c.timeout = 10 })
	deposit(t, hurried.URL, "req/j1__dm1a", `{"ct":"a"}`)
	tagOf := func(base, path string) string { return ask(base, path, nil).head.Get("ETag") }
	for name, c := range map[string]struct {
		base, path, match, prefer string
		code                      int
	}{
		"no preference":              {srv.URL, "list?suffix=__dm1a", "same", "", 304},
		"no validator":               {srv.URL, "list?suffix=__dm1a", "", "wait=8", 200},
		"the whole list":             {srv.URL, "list", "same", "wait=8", 304},
		"a suffix that is no miner":  {srv.URL, "list?suffix=1a", "same", "wait=8", 304},
		"a miner nobody registered":  {srv.URL, "list?suffix=__dm1ghost", "same", "wait=8", 304},
		"no registry":                {bare.URL, "list?suffix=__dm1a", "same", "wait=8", 304},
		"a wait out of range":        {srv.URL, "res/j1__dm1a", "", "wait=21", 404},
		"a wait of nothing":          {srv.URL, "res/j1__dm1a", "", "wait=0", 404},
		"an answer nobody asked for": {srv.URL, "res/j9__dm1a", "", "wait=8", 404},
		"another kind":               {srv.URL, "reveal/j1__dm1a", "", "wait=8", 404},
		"longer than the timeout":    {hurried.URL, "res/j1__dm1a", "", "wait=8", 404},
	} {
		headers := map[string]string{}
		if c.match != "" {
			headers["If-None-Match"] = tagOf(c.base, c.path)
		}
		if c.prefer != "" {
			headers["Prefer"] = c.prefer
		}
		got := ask(c.base, c.path, headers)
		if got.code != c.code || got.took > time.Second || len(got.head.Values("Preference-Applied")) != 0 {
			t.Errorf("%s: %d after %s, %v", name, got.code, got.took, got.head)
		}
	}
	if n := r.waits.size(); n != 0 {
		t.Errorf("%d places are still taken", n)
	}
	if got := ask(srv.URL, "list?suffix=__dm1a&wait=8", nil); got.code != http.StatusBadRequest {
		t.Errorf("a wait in the query: %d", got.code)
	}
}

// Eight questions wait for their answers from one address while twenty new ones are asked from it, three
// tries each and no pause between them, under the default window. Read every half second, seven of
// the twenty were lost.
func TestWaitingQuestionsLoseNoDeposit(t *testing.T) {
	r, srv := waitServer(t, func(c *config) { c.rateMax, c.rateWindow = 120, 10 })
	for i := 0; i < 8; i++ {
		deposit(t, srv.URL, "req/w"+strconv.Itoa(i)+"__dm1a", `{"ct":"a"}`)
	}
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				got := ask(srv.URL, "res/w"+strconv.Itoa(i)+"__dm1a", map[string]string{"X-Dendra-Token": waitToken, "Prefer": "wait=8"})
				if got.head.Get("Preference-Applied") == "" || got.code == http.StatusOK {
					if got.code != http.StatusOK {
						t.Errorf("question %d: %d without a wait", i, got.code)
					}
					return
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	for end := time.Now().Add(30 * time.Second); r.waits.size() != 8; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			close(stop)
			t.Fatalf("only %d of 8 readers were held", r.waits.size())
		}
	}
	lost := 0
	for k := 0; k < 20; k++ {
		stored := false
		for try := 0; try < 3 && !stored; try++ {
			code, _, _ := postBody(t, srv.URL, "req/q"+strconv.Itoa(k)+"__dm1a", []byte(`{"ct":"aa"}`), map[string]string{"X-Dendra-Token": waitToken})
			stored = code == http.StatusOK
		}
		if !stored {
			lost++
		}
		time.Sleep(450 * time.Millisecond)
	}
	close(stop)
	for i := 0; i < 8; i++ {
		deposit(t, srv.URL, "res/w"+strconv.Itoa(i)+"__dm1a", `{"ct":"answer"}`)
	}
	readers.Wait()
	if lost != 0 || r.counters.get("http_429") != 0 {
		t.Fatalf("%d of 20 questions lost, %d requests refused", lost, r.counters.get("http_429"))
	}
}

// The queue of a miner has four places for readers without the token. One address takes one of them,
// whatever it opens, so the miner still finds its own.
func TestOneAddressTakesOnePlaceOfAQueue(t *testing.T) {
	r, srv := waitServer(t, func(c *config) { c.trustedProxy = net.ParseIP("127.0.0.1") })
	tag := ask(srv.URL, "list?suffix=__dm1a", nil).head.Get("ETag")
	var readers sync.WaitGroup
	defer readers.Wait()
	hold := func(ip, miner, wait string, headers map[string]string) heldAnswer {
		all := map[string]string{"If-None-Match": tag, "Prefer": "wait=" + wait, "X-Forwarded-For": ip}
		for k, v := range headers {
			all[k] = v
		}
		return ask(srv.URL, "list?suffix=__"+miner, all)
	}
	open := func(n int, ip, miner string, headers map[string]string, want int) {
		t.Helper()
		early := make(chan struct{}, n)
		refused := n - (want - r.waits.size())
		for range n {
			readers.Add(1)
			go func() { defer readers.Done(); hold(ip, miner, "6", headers); early <- struct{}{} }()
		}
		for end := time.Now().Add(30 * time.Second); r.waits.size() != want || len(early) != refused; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d returned early, want %d, %d places taken, want %d", len(early), refused, r.waits.size(), want)
			}
		}
		if got := r.waits.size(); got != want {
			t.Fatalf("%d places taken, want %d", got, want)
		}
	}
	open(5, "203.0.113.9", "dm1a", nil, 1)
	open(5, "203.0.113.9", "dm1b", nil, 2) // another queue is another place
	if got := hold("198.51.100.7", "dm1a", "1", nil); got.head.Get("Preference-Applied") != "wait=1" || got.took < 900*time.Millisecond {
		t.Errorf("the miner beside them: %d after %s, not held", got.code, got.took)
	}
	open(1, "203.0.113.10", "dm1a", nil, 3)
	open(1, "203.0.113.11", "dm1a", nil, 4)
	open(1, "203.0.113.12", "dm1a", nil, 5)
	open(1, "203.0.113.13", "dm1a", nil, 5) // the four places are taken
	// The gateway reads from one address, on its token, and keeps its four places.
	open(5, "203.0.113.9", "dm1a", map[string]string{"X-Dendra-Token": waitToken}, 9)
}

// A miner that answers its last question changes its own list, and nobody is woken for it. The end
// of the wait still tells it the new list.
func TestAListTheMinerChangedItselfIsToldAtTheEndOfTheWait(t *testing.T) {
	r, srv := waitServer(t, nil)
	deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	first := ask(srv.URL, "list?suffix=__dm1a", nil)
	if !strings.Contains(first.body, "j1__dm1a") {
		t.Fatal(first.body)
	}
	tag := first.head.Get("ETag")
	got, _ := during(t, r, func() heldAnswer {
		return ask(srv.URL, "list?suffix=__dm1a", map[string]string{"If-None-Match": tag, "Prefer": "wait=2"})
	}, func() { deposit(t, srv.URL, "res/j1__dm1a", `{"ct":"answer"}`) })
	if got.code != http.StatusOK || got.took < 1900*time.Millisecond || got.head.Get("ETag") == tag || got.body == first.body ||
		got.head.Get("Preference-Applied") != "wait=2" {
		t.Errorf("%d after %s, %v: %s", got.code, got.took, got.head, got.body)
	}
}

func TestAReaderThatLeavesFreesItsPlace(t *testing.T) {
	r, srv := waitServer(t, nil)
	deposit(t, srv.URL, "req/j1__dm1a", `{"ct":"a"}`)
	client := &http.Client{Timeout: 400 * time.Millisecond}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/res/j1__dm1a", bytes.NewReader(nil))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Prefer", "wait=20")
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("the request was not held: %d", resp.StatusCode)
	}
	for end := time.Now().Add(3 * time.Second); r.waits.size() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d places are still taken", r.waits.size())
		}
	}
}
