package cardattest

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const (
	benchAddress = "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2"
	otherAddress = "dendra1zg69v7ys40x77y352eufp27daufrg4ncnjqz7q"
	benchFP      = "5f1d2a9c0b7e4f3a8c6d1e2b9a7f0c3d"
	benchBlock   = int64(1_800_000_000)
)

var benchHash = strings.Repeat("AB", 32)

// benchAttestorServer is a fake attestor: its health marker, then one answer per request from answers (the last one
// repeated), and the heights each request was signed at.
type benchAttestorServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	health  string
	answers []answerOfBench
	heights []uint64
	bodies  []string
}

type answerOfBench struct {
	code int
	body string
}

func newBenchAttestor(t *testing.T, answers ...answerOfBench) *benchAttestorServer {
	t.Helper()
	b := &benchAttestorServer{health: `{"service":"dendra-attestor","status":"ok"}`, answers: answers}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case r.URL.Path == "/health" && r.Method == http.MethodGet:
			if b.health == "mute" {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
				return
			}
			fmt.Fprint(w, b.health)
		case r.URL.Path == Route && r.Method == http.MethodPost:
			h, _ := strconv.ParseUint(r.Header.Get("X-Dendra-Height"), 10, 64)
			b.heights = append(b.heights, h)
			raw := make([]byte, 512)
			n, _ := r.Body.Read(raw)
			b.bodies = append(b.bodies, string(raw[:n]))
			a := b.answers[min(len(b.heights)-1, len(b.answers)-1)]
			w.WriteHeader(a.code)
			fmt.Fprint(w, a.body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *benchAttestorServer) posted() []uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uint64{}, b.heights...)
}

// statementTx is a transaction as `dendrad query tx --output json` prints it: one MsgAttestCards for the addresses,
// each expiring at expires, code and recorded as given.
func statementTx(code, recorded int, expires int64, addresses ...string) wire.Object {
	var atts []string
	for _, a := range addresses {
		atts = append(atts, fmt.Sprintf(`{"address":"%s","class":"CARD_CLASS_UNKNOWN","expires_at":"%d","attestation_epoch":"40"}`, a, expires))
	}
	doc := fmt.Sprintf(`{"height":"41","txhash":"%s","code":%d,"events":[{"type":"message","attributes":[{"key":"action","value":"%s","index":true}]},`+
		`{"type":"cards_attested","attributes":[{"key":"recorded","value":"%d","index":true}]}],`+
		`"tx":{"@type":"/cosmos.tx.v1beta1.Tx","body":{"messages":[{"@type":"%s","attestor":"dendra1attestor","attestations":[%s]}]}}}`,
		benchHash, code, msgAttest, recorded, msgAttest, strings.Join(atts, ","))
	d, err := wire.Parse([]byte(doc))
	if err != nil {
		panic(err)
	}
	return d
}

// twoStatements is a valid statementTx whose MsgAttestCards is there twice: not one statement of cards.
func twoStatements() wire.Object {
	d := statementTx(0, 1, benchBlock+86400, benchAddress)
	body := wire.Obj(wire.Obj(d["tx"])["body"])
	msgs, _ := body["messages"].([]any)
	body["messages"] = append(msgs, msgs[0])
	return d
}

// inNoBlock is a valid statementTx at height 0.
func inNoBlock() wire.Object {
	d := statementTx(0, 1, benchBlock+86400, benchAddress)
	d["height"] = "0"
	return d
}

// benchClient is a client of the fake attestor over a node whose heads are heads (the last one repeated) and whose
// transactions are txs; sleeps counts the waits.
type benchRig struct {
	c      *Client
	heads  []Head
	read   int
	txs    map[string]wire.Object
	sleeps int
	signs  []uint64
}

func newRig(url string, heads ...Head) *benchRig {
	r := &benchRig{heads: heads, txs: map[string]wire.Object{}}
	r.c = &Client{URL: url, Address: benchAddress, Deps: Deps{
		Get:  Get,
		Post: Post,
		Head: func() (Head, bool) {
			if len(r.heads) == 0 {
				return Head{}, false
			}
			h := r.heads[min(r.read, len(r.heads)-1)]
			r.read++
			return h, true
		},
		Sign: func(body []byte, height uint64) (map[string]string, error) {
			r.signs = append(r.signs, height)
			return map[string]string{"X-Dendra-Height": strconv.FormatUint(height, 10), "X-Dendra-Sig": "c2ln"}, nil
		},
		Body: func() []byte { return []byte(`{"schema":1,"cards":[{"fingerprint":"` + benchFP + `"}]}`) },
		Tx: func(hash string) (wire.Object, bool) {
			d, ok := r.txs[hash]
			return d, ok
		},
		Sleep: func(time.Duration) { r.sleeps++ },
	}}
	return r
}

func head(h uint64) Head { return Head{Height: h, Time: benchBlock} }

func sentBody() string     { return `{"status":"sent","txhash":"` + benchHash + `"}` }
func attestedBody() string { return `{"status":"attested","txhash":"` + benchHash + `"}` }

func TestAskThreeAnswers(t *testing.T) {
	closed := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		u := "http://" + l.Addr().String()
		l.Close()
		return u
	}
	valid := benchBlock + 86400
	cases := []struct {
		name    string
		answers []answerOfBench
		health  string
		absent  bool
		tx      wire.Object
		outcome string
		posts   int
	}{
		{"absent", nil, "", true, nil, Unread, 0},
		{"mute", []answerOfBench{{200, sentBody()}}, "mute", false, nil, Unread, 0},
		{"another service's health", []answerOfBench{{200, sentBody()}}, `{"service":"dendra-hwreg","status":"ok"}`, false, nil, Unread, 0},
		{"503 not sent", []answerOfBench{{503, `{"error":"not sent"}`}}, "", false, nil, Unread, 1},
		{"503 unknown", []answerOfBench{{503, `{"error":"unknown"}`}}, "", false, nil, Unread, 1},
		{"429", []answerOfBench{{429, `{"error":"rate limited"}`}}, "", false, nil, Unread, 1},
		{"409 every time", []answerOfBench{{409, `{"error":"older than the last request"}`}}, "", false, nil, Unread, maxConflicts + 1},
		{"409 then not attested", []answerOfBench{{409, `{"error":"older than the last request"}`}, {200, `{"status":"not attested"}`}}, "", false, nil, NotAttested, 2},
		{"not attested", []answerOfBench{{200, `{"status":"not attested"}`}}, "", false, nil, NotAttested, 1},
		{"sent, not on the chain", []answerOfBench{{200, sentBody()}}, "", false, nil, Unread, 1},
		{"sent, refused by the chain", []answerOfBench{{200, sentBody()}}, "", false, statementTx(5, 1, valid, benchAddress), Unread, 1},
		{"sent, not recorded", []answerOfBench{{200, sentBody()}}, "", false, statementTx(0, 0, valid, benchAddress), Unread, 1},
		{"sent, one of two recorded", []answerOfBench{{200, sentBody()}}, "", false, statementTx(0, 1, valid, benchAddress, otherAddress), Unread, 1},
		{"sent, another address", []answerOfBench{{200, sentBody()}}, "", false, statementTx(0, 1, valid, otherAddress), Unread, 1},
		{"sent, two statements in one transaction", []answerOfBench{{200, sentBody()}}, "", false, twoStatements(), Unread, 1},
		{"sent, in no block", []answerOfBench{{200, sentBody()}}, "", false, inNoBlock(), Unread, 1},
		{"sent, ending too soon", []answerOfBench{{200, sentBody()}}, "", false, statementTx(0, 1, benchBlock+ExpiryMargin, benchAddress), Unread, 1},
		{"sent and recorded", []answerOfBench{{200, sentBody()}}, "", false, statementTx(0, 1, valid, benchAddress), Attested, 1},
		{"attested and recorded", []answerOfBench{{200, attestedBody()}}, "", false, statementTx(0, 1, valid, benchAddress), Attested, 1},
		{"409 then attested", []answerOfBench{{409, `{"error":"height out of window"}`}, {200, attestedBody()}}, "", false, statementTx(0, 1, valid, benchAddress), Attested, 2},
		{"attested without a hash", []answerOfBench{{200, `{"status":"attested"}`}}, "", false, statementTx(0, 1, valid, benchAddress), Unread, 1},
		{"sent with a bad hash", []answerOfBench{{200, `{"status":"sent","txhash":"zz"}`}}, "", false, statementTx(0, 1, valid, benchAddress), Unread, 1},
		{"a word more", []answerOfBench{{200, `{"status":"not attested","card":"x"}`}}, "", false, nil, Unread, 1},
		{"a redirect", []answerOfBench{{302, ``}}, "", false, nil, Unread, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			url := closed()
			var srv *benchAttestorServer
			if !c.absent {
				srv = newBenchAttestor(t, c.answers...)
				if c.health != "" {
					srv.health = c.health
				}
				url = srv.srv.URL
			}
			r := newRig(url, head(10), head(11), head(12), head(13), head(14), head(15), head(16))
			if c.tx != nil {
				r.txs[benchHash] = c.tx
			}
			res := r.c.Ask()
			if res.Outcome != c.outcome {
				t.Fatalf("%s (%s), want %s", res.Outcome, res.Why, c.outcome)
			}
			if res.Outcome == Attested && res.ExpiresAt != valid {
				t.Fatalf("expires at %d", res.ExpiresAt)
			}
			posts := 0
			if srv != nil {
				hs := srv.posted()
				posts = len(hs)
				for i := 1; i < len(hs); i++ {
					if hs[i] <= hs[i-1] {
						t.Fatalf("signed heights %v are not strictly increasing", hs)
					}
				}
			}
			if posts != c.posts {
				t.Fatalf("%d requests, want %d", posts, c.posts)
			}
			for _, leak := range []string{url, strings.TrimPrefix(url, "http://"), benchFP, "schema"} {
				if strings.Contains(res.Why, leak) {
					t.Fatalf("the reason %q names %q", res.Why, leak)
				}
			}
		})
	}
}

// Two requests are never signed at the same height: a second request waits for a block, and asks nothing when none
// comes. A node catching up, or not read, is asked nothing.
func TestAskSignsStrictlyIncreasingHeights(t *testing.T) {
	srv := newBenchAttestor(t, answerOfBench{200, `{"status":"not attested"}`})
	r := newRig(srv.srv.URL, head(20), head(20), head(20), head(21))
	if res := r.c.Ask(); res.Outcome != NotAttested {
		t.Fatal(res)
	}
	if res := r.c.Ask(); res.Outcome != NotAttested {
		t.Fatal(res)
	}
	if hs := srv.posted(); len(hs) != 2 || hs[0] != 20 || hs[1] != 21 || r.sleeps != 2 {
		t.Fatalf("signed at %v after %d waits", hs, r.sleeps)
	}
	r.heads = []Head{head(21)}
	if res := r.c.Ask(); res.Outcome != Unread || len(srv.posted()) != 2 {
		t.Fatalf("no new block: %v, %d requests", res, len(srv.posted()))
	}
	for _, heads := range [][]Head{{{Height: 30, Time: benchBlock, CatchingUp: true}}, nil, {{Height: 0, Time: benchBlock}}} {
		r := newRig(srv.srv.URL, heads...)
		before := len(srv.posted())
		if res := r.c.Ask(); res.Outcome != Unread || len(srv.posted()) != before || len(r.signs) != 0 {
			t.Fatalf("heads %v: %v, signed %v", heads, res, r.signs)
		}
	}
}

// A client with no attestor asks nothing and is not Configured; the address passes the check of the hardware
// registry's.
func TestURLOfAndUnconfigured(t *testing.T) {
	for v, want := range map[string]string{
		"":                            "",
		"  ":                          "",
		"https://attest.example/":     "https://attest.example",
		"http://127.0.0.1:8095":       "http://127.0.0.1:8095",
		"ftp://attest.example":        "",
		"https://user:pw@example.com": "",
		"attest.example":              "",
		"https://":                    "",
	} {
		if got := URLOf(map[string]string{URLEnv: v}); got != want {
			t.Errorf("%q: %q, want %q", v, got, want)
		}
	}
	var none *Client
	if none.Configured() || (&Client{}).Configured() {
		t.Fatal("a client without an address is configured")
	}
	if res := (&Client{}).Ask(); res.Outcome != Unconfigured {
		t.Fatal(res)
	}
	if (&Client{}).Attest() {
		t.Fatal("no attestor attests")
	}
	if c := Open(map[string]string{URLEnv: "https://attest.example"}, nil, benchAddress, t.TempDir()); c.Configured() {
		t.Fatal("a client without a chain is configured")
	}
}

func TestHeadOfReadsTheSyncInfo(t *testing.T) {
	at := time.Unix(benchBlock, 0).UTC().Format(time.RFC3339Nano)
	ok := wire.Object{"latest_block_height": "42", "latest_block_time": at, "catching_up": false}
	if h, read := HeadOf(ok); !read || h.Height != 42 || h.Time != benchBlock || h.CatchingUp {
		t.Fatal(h, read)
	}
	for name, bad := range map[string]wire.Object{
		"nothing":             nil,
		"no height":           {"latest_block_time": at},
		"height 0":            {"latest_block_height": "0", "latest_block_time": at},
		"no time":             {"latest_block_height": "42"},
		"a time not RFC 3339": {"latest_block_height": "42", "latest_block_time": "yesterday"},
		"catching_up a word":  {"latest_block_height": "42", "latest_block_time": at, "catching_up": "false"},
	} {
		if h, read := HeadOf(bad); read {
			t.Errorf("%s read as %+v", name, h)
		}
	}
	if h, read := HeadOf(wire.Object{"latest_block_height": "42", "latest_block_time": at, "catching_up": true}); !read || !h.CatchingUp {
		t.Fatal(h, read)
	}
}

// The hardware guard of G67, as hwsend's: what holds the key reads no card, only the reader's file; and no line of
// this package is a log.
func TestCardAttestHardwareGuard(t *testing.T) {
	const base = "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/"
	files, _ := filepath.Glob("*.go")
	read := 0
	defer func() {
		if read < 2 {
			t.Errorf("the guard read %d files of the package, not its cardattest.go and open.go", read)
		}
	}()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		read++
		pf, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range pf.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == base+"hw" || p == "log" || p == "log/slog" {
				t.Errorf("%s imports %s", f, p)
			}
		}
		b, _ := os.ReadFile(f)
		for _, word := range []string{"nvidia-smi", "fmt.Print", "os.Stdout", "os.Stderr"} {
			if strings.Contains(string(b), word) {
				t.Errorf("%s names %s", f, word)
			}
		}
	}
}

// The bench's own statement parses as the chain prints it.
func TestStatementTxIsJSON(t *testing.T) {
	b, err := json.Marshal(statementTx(0, 1, 5, benchAddress))
	if err != nil || !strings.Contains(string(b), msgAttest) {
		t.Fatal(err)
	}
}
