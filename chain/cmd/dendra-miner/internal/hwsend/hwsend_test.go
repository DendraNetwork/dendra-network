package hwsend

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

const mark = `{"service": "dendra-hwreg", "status": "ok"}`

type fake struct {
	health     string
	healthCode int
	status     Answer
	signErr    error
	postCode   int
	signed     []string
	posted     [][]byte
	gets       []string
}

func (f *fake) deps(now time.Time) Deps {
	return Deps{
		Get: func(u string, _ time.Duration) (int, string, int) {
			f.gets = append(f.gets, u)
			if u == HealthOf(testReport) {
				return f.healthCode, f.health, 7
			}
			return 0, "", 0
		},
		Post: func(u string, body []byte, h map[string]string) (int, string) {
			f.posted = append(f.posted, body)
			return f.postCode, "refused by the test"
		},
		Status: func(string) Answer { return f.status },
		Sign: func(body []byte, ident, kind string, height uint64, node string) (map[string]string, error) {
			f.signed = append(f.signed, fmt.Sprintf("%s %s %d %s", ident, kind, height, node))
			if f.signErr != nil {
				return nil, f.signErr
			}
			return map[string]string{"X-Dendra-Height": strconv.FormatUint(height, 10)}, nil
		},
		Kit:    func() *uint64 { k := uint64(17); return &k },
		Speeds: func() Speeds { return Speeds{Why: NoWriter} },
		Now:    func() time.Time { return now },
	}
}

func status(height string, catching string) Answer {
	return Answer{Ran: true, Out: `{"node_info":{"network":"dendra-test"},"sync_info":{"latest_block_height":` + height + `,"catching_up":` + catching + `}}`}
}

func keydir(t *testing.T, id string) string {
	dir := t.TempDir()
	if id != "" {
		if err := os.WriteFile(filepath.Join(dir, "resolved-identity"), []byte(" "+id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestNothingSignedBeforeItsTime: hw_sender.py::one_round signs only after the registry's marker, a resolved
// identity, and a node that gives a network and a height and is not catching up; it signs at that height.
func TestNothingSignedBeforeItsTime(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	env := map[string]string{ReportURLEnv: testReport, DetailDirEnv: t.TempDir(), "DENDRA_NODE": " tcp://node:26657 "}
	cases := []struct {
		name, id, outcome string
		f                 fake
	}{
		{"no registry", "dm1abc", NoRegistry, fake{healthCode: 404, status: status(`"42"`, "false")}},
		{"another marker", "dm1abc", NoRegistry, fake{healthCode: 200, health: `{"service": "dendra-hwreg", "status": "ok", "x": 1}`, status: status(`"42"`, "false")}},
		{"no identity", "", NoKey, fake{healthCode: 200, health: mark, status: status(`"42"`, "false")}},
		{"node silent", "dm1abc", NoChain, fake{healthCode: 200, health: mark, status: Answer{Ran: true, Code: 1}}},
		{"node not run", "dm1abc", NoChain, fake{healthCode: 200, health: mark, status: Answer{}}},
		{"height zero", "dm1abc", NoChain, fake{healthCode: 200, health: mark, status: status(`"000"`, "false")}},
		{"height not digits", "dm1abc", NoChain, fake{healthCode: 200, health: mark, status: status(`"4a"`, "false")}},
		{"height a boolean", "dm1abc", NoChain, fake{healthCode: 200, health: mark, status: status(`true`, "false")}},
		{"catching up", "dm1abc", CatchingUp, fake{healthCode: 200, health: mark, status: status(`"42"`, "true")}},
		{"catching up as text", "dm1abc", Sent, fake{healthCode: 200, health: mark, status: status(`"42"`, `"true"`), postCode: 200}},
		{"beyond 64 bits", "dm1abc", Unsigned, fake{healthCode: 200, health: mark, status: status(`"99999999999999999999"`, "false"), postCode: 200}},
		{"signing fails", "dm1abc", Unsigned, fake{healthCode: 200, health: mark, status: status(`42`, "false"), signErr: errors.New("no key"), postCode: 200}},
		{"refused", "dm1abc", Refused, fake{healthCode: 200, health: mark, status: status(`"42"`, "false"), postCode: 403}},
		{"unreachable", "dm1abc", Unreachable, fake{healthCode: 200, health: mark, status: status(`"42"`, "false")}},
		{"sent", "dm1abc", Sent, fake{healthCode: 200, health: mark, status: status(`"0042"`, "false"), postCode: 200}},
	}
	for _, c := range cases {
		f := c.f
		res := OneRound("asked", keydir(t, c.id), env, f.deps(now))
		if res.Outcome() != c.outcome {
			t.Errorf("%s: outcome %s (%s), want %s", c.name, res.Outcome(), res["why"], c.outcome)
			continue
		}
		signs := c.outcome == Sent || c.outcome == Refused || c.outcome == Unreachable || c.name == "signing fails"
		if signs != (len(f.signed) == 1) {
			t.Errorf("%s: signed %v", c.name, f.signed)
		}
		if signs && f.signed[0] != "dm1abc hw-detail/dendra-test 42 tcp://node:26657" {
			t.Errorf("%s: signed %q, want the kind of the network at the node's height, for the node named", c.name, f.signed[0])
		}
		if (c.outcome == Sent || c.outcome == Refused || c.outcome == Unreachable) != (len(f.posted) == 1) {
			t.Errorf("%s: posted %d", c.name, len(f.posted))
		}
	}
}

func TestRoundTexts(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	env := map[string]string{ReportURLEnv: testReport, DetailDirEnv: t.TempDir()}
	f := fake{status: status(`"42"`, "true")}
	res := OneRound("dm1abc", keydir(t, ""), env, f.deps(now))
	if res["why"] != "https://hw.example.invalid/hw-report/health does not answer as the hardware registry (HTTP None): nothing is sent" {
		t.Errorf("why: %v", res["why"])
	}
	if got := LineOf(res, NextDelay(res.Outcome(), 1)); got != "private hardware report no-registry: "+res["why"].(string)+"; next round in 60 min" {
		t.Errorf("line: %s", got)
	}
	f = fake{healthCode: 200, health: mark, status: status(`"42"`, "true")}
	if res = OneRound("dm1abc", keydir(t, ""), env, f.deps(now)); res["why"] != "the node is catching up (height 42): a report signed now would be refused" {
		t.Errorf("why: %v", res["why"])
	}
	f = fake{healthCode: 200, health: mark, status: status(`"42"`, "false"), postCode: 200}
	res = OneRound("dm1abc", keydir(t, ""), env, f.deps(now))
	if res["why"] != "accepted (not_read cards: 0)" || res["cards"] != 0 || res["engine_speed"] != NoWriter {
		t.Errorf("sent: %v", res)
	}
	body := string(f.posted[0])
	// An absent detail is read as hw_sender.py::read_detail's `unread`: an empty host.
	want := `{"schema":1,"kit_version":17,"machine":"","host":{},"cards_state":"not_read","cards_reason":"no_reader",` +
		`"cards":[],"engine":{"models":[]},"network":{"latency_ms":7},"memtest":[]}`
	if body != want {
		t.Errorf("body:\n%s\nwant\n%s", body, want)
	}
	p := filepath.Join(t.TempDir(), "status.json")
	WriteStatus(p, res)
	b, _ := os.ReadFile(p)
	if string(b) != `{"identity": "dm1abc", "at": 2000000000, "outcome": "sent", "why": "accepted (not_read cards: 0)", "cards": 0, "http_code": null}` {
		t.Errorf("status: %s", b)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Errorf("status mode %v", st.Mode())
	}
}

func TestNextDelay(t *testing.T) {
	cases := []struct {
		outcome  string
		failures int
		want     time.Duration
	}{{Sent, 0, time.Hour}, {NoRegistry, 5, time.Hour}, {NoChain, 0, 600 * time.Second}, {NoChain, 1, 600 * time.Second},
		{Refused, 2, 1200 * time.Second}, {Refused, 3, 2400 * time.Second}, {Refused, 4, time.Hour}, {Error, 99, time.Hour}}
	for _, c := range cases {
		if got := NextDelay(c.outcome, c.failures); got != c.want {
			t.Errorf("NextDelay(%s, %d) = %v, want %v", c.outcome, c.failures, got, c.want)
		}
	}
}

// TestSenderBacksOff is hw_sender.py::run_forever: the failures in a row grow the wait, a sent report resets
// it, a round that panics is an error round with the asked name, and every round writes its status and line.
func TestSenderBacksOff(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	f := fake{healthCode: 200, health: mark, status: Answer{Ran: true, Code: 1}, postCode: 200}
	var lines []string
	statusFile := filepath.Join(t.TempDir(), "status.json")
	s := &Sender{Asked: "dm1abc", Keydir: keydir(t, ""), Status: statusFile, Env: map[string]string{ReportURLEnv: testReport, DetailDirEnv: t.TempDir()},
		Deps: f.deps(now), Log: func(l string) { lines = append(lines, l) }}
	if s.First() != 180*time.Second {
		t.Errorf("first wait %v", s.First())
	}
	var waits []time.Duration
	for i, st := range []Answer{{Ran: true, Code: 1}, {Ran: true, Code: 1}, status(`"42"`, "false"), {Ran: true, Code: 1}} {
		f.status = st
		res, wait := s.Round()
		waits = append(waits, wait)
		if b, _ := os.ReadFile(statusFile); !strings.Contains(string(b), `"outcome": "`+res.Outcome()+`"`) {
			t.Errorf("round %d: status %s", i, b)
		}
	}
	if fmt.Sprint(waits) != "[10m0s 20m0s 1h0m0s 10m0s]" || len(lines) != 4 {
		t.Errorf("waits %v, %d lines", waits, len(lines))
	}
	s.Deps.Status = func(string) Answer { panic("boom") }
	if res, wait := s.Round(); res.Outcome() != Error || res["identity"] != "dm1abc" || wait != 1200*time.Second {
		t.Errorf("panic round: %v %v", res, wait)
	}
}

func writeDetail(t *testing.T, text string) string {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, DetailName), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadDetail(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	at := func(v string) string {
		return `{"at": ` + v + `, "machine": "m", "cards_state": "read", "cards": [{"name": "x"}]}`
	}
	cases := []struct{ text, reason, state string }{
		{"", "no_reader", "not_read"},
		{"{broken", "no_reader", "not_read"},
		{"[1]", "no_reader", "not_read"},
		{"{\"at\": 2000000000, \"machine\": \"\xff\"}", "no_reader", "not_read"},
		{at("2000000000.0"), "stale", "not_read"},
		{at("true"), "stale", "not_read"},
		{at("1999989199"), "stale", "not_read"},
		{at("2000000001"), "stale", "not_read"},
		{at("1999989200"), "", "read"},
		{`{"at": 2000000000, "cards_state": "maybe", "cards_reason": "x"}`, "x", "not_read"},
		{`{"at": 2000000000, "cards_state": "not_read", "cards_reason": 0}`, "", "not_read"},
		{`{"at": 2000000000, "cards_state": "not_read", "cards_reason": [1, "a"]}`, "[1, 'a']", "not_read"},
		{`{"at": 2000000000, "cards_state": "read", "cards_reason": "ignored"}`, "", "read"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		if c.text != "" {
			dir = writeDetail(t, c.text)
		}
		d := ReadDetail(dir, now)
		if d.CardsReason != c.reason || d.CardsState != c.state {
			t.Errorf("%q: %s %q, want %s %q", c.text, d.CardsState, d.CardsReason, c.state, c.reason)
		}
	}
	d := ReadDetail(writeDetail(t, `{"at": 2000000000, "machine": 5, "host": {"kind": "virtual", "cpu_used_pct": 12.50, "extra": 1}, "cards_state": "read", "cards": [{"name": "a", "uuid": "GPU-x", "power_limit_w": 450.0}, "not a card", {"fingerprint": "f"}]}`), now)
	got, _ := BuildBody(d, []any{}, 3, nil)
	want := `{"schema":1,"kit_version":null,"machine":"","host":{"cpu_model":null,"cores_total":null,"cores_allocated":null,` +
		`"ram_total_mb":null,"ram_allocated_mb":null,"ram_used_mb":null,"cpu_used_pct":12.5,"disk_free_mb":null,"kind":"virtual",` +
		`"host_kind":null},"cards_state":"read","cards_reason":"","cards":[{"fingerprint":null,"name":"a"`
	if !strings.HasPrefix(string(got), want) || strings.Contains(string(got), "GPU-x") || strings.Count(string(got), `"fingerprint"`) != 2 {
		t.Errorf("body: %s", got)
	}
}

func TestBodyDropsTheLastCardsToFit(t *testing.T) {
	var cards []string
	for i := 0; i < 60; i++ {
		cards = append(cards, fmt.Sprintf(`{"fingerprint": "%064d", "name": "card %d", "vbios": "%0200d"}`, i, i, i))
	}
	d := ReadDetail(writeDetail(t, `{"at": 2000000000, "cards_state": "read", "cards": [`+strings.Join(cards, ",")+`]}`), time.Unix(2_000_000_000, 0))
	body, n := BuildBody(d, []any{}, 1, nil)
	if len(body) > MaxBody || n == 0 || n == 60 || !strings.Contains(string(body), `"name":"card 0"`) || strings.Contains(string(body), fmt.Sprintf(`"name":"card %d"`, n)) {
		t.Errorf("%d bytes, %d cards", len(body), n)
	}
	if _, again := BuildBody(Detail{Host: d.Host, CardsState: "read", Cards: d.Cards[:n+1]}, []any{}, 1, nil); again != n {
		t.Errorf("one more card fits: %d", again)
	}
}

func TestChainStatus(t *testing.T) {
	cases := []struct {
		a      Answer
		ok     bool
		height string
	}{
		{Answer{Ran: true, Out: `{"NodeInfo": {"network": "n-1"}, "SyncInfo": {"latest_block_height": 7}}`}, true, "7"},
		{Answer{Ran: true, Out: `{"node_info": {}, "NodeInfo": {"network": "n"}, "sync_info": {"latest_block_height": "9"}}`}, true, "9"},
		{Answer{Ran: true, Out: "warning", Err: `{"node_info": {"network": "n"}, "sync_info": {"latest_block_height": "9"}}`}, true, "9"},
		{Answer{Ran: true, Out: "5", Err: `{"node_info": {"network": "n"}, "sync_info": {"latest_block_height": "9"}}`}, false, ""},
		{Answer{Ran: true, Out: `{"node_info": {"network": "a b"}, "sync_info": {"latest_block_height": "9"}}`}, false, ""},
		{Answer{Ran: true, Out: `{"node_info": {"network": "` + strings.Repeat("n", 65) + `"}, "sync_info": {"latest_block_height": "9"}}`}, false, ""},
		{Answer{Ran: true, Out: `{"node_info": {"network": "n"}, "sync_info": {"latest_block_height": -9}}`}, false, ""},
		{Answer{Ran: true, Out: `{"node_info": {"network": "n"}, "sync_info": {"latest_block_height": "123456789012345678901"}}`}, false, ""},
		{Answer{Ran: true, Out: `{"node_info": {"network": "n"}, "sync_info": {"latest_block_height": 9.0}}`}, false, ""},
	}
	for _, c := range cases {
		_, h, _, ok := ChainStatus(c.a)
		if ok != c.ok || (ok && h.String() != c.height) {
			t.Errorf("%+v: %v %v", c.a, h, ok)
		}
	}
}

func TestEngineModels(t *testing.T) {
	ps := `{"models": [{"name": "registry.lan:5000/team/m:1", "size": 2097152, "size_vram": -1}, {"name": 5},
		{"name": "localhost/x", "size": true}, {"name": "team/y", "size": 1.0}, "z"]}`
	judge := `{"models": [{"name": "j1"}, {"name": "j2"}, {"name": "j3"}, {"name": "j4"}, {"name": "j5"}, {"name": "j6"}, {"name": "j7"}]}`
	var asked []string
	get := func(u string, _ time.Duration) (int, string, int) {
		asked = append(asked, u)
		switch u {
		case "http://engine/api/ps":
			return 200, ps, 1
		case "http://judge/api/ps":
			return 200, judge, 1
		}
		return 500, "", 1
	}
	env := map[string]string{"OLLAMA_ENDPOINT": " http://engine/ ", "DENDRA_JUDGE_ENDPOINT": "http://judge"}
	got := Dumps(EngineModels(env, get, map[string]float64{"registry.lan:5000/team/m:1": 12, "j1": 3.25}), ",", ":")
	want := `[{"name":"team/m:1","size_mb":2,"size_vram_mb":null,"words_per_s":12.0},{"name":"x","size_mb":null,"size_vram_mb":null,"words_per_s":null},` +
		`{"name":"team/y","size_mb":null,"size_vram_mb":null,"words_per_s":null},{"name":"j1","size_mb":null,"size_vram_mb":null,"words_per_s":3.25},` +
		`{"name":"j2","size_mb":null,"size_vram_mb":null,"words_per_s":null},{"name":"j3","size_mb":null,"size_vram_mb":null,"words_per_s":null},` +
		`{"name":"j4","size_mb":null,"size_vram_mb":null,"words_per_s":null},{"name":"j5","size_mb":null,"size_vram_mb":null,"words_per_s":null}]`
	if got != want {
		t.Errorf("models:\n%s\nwant\n%s", got, want)
	}
	asked = nil
	EngineModels(map[string]string{"DENDRA_JUDGE_ENDPOINT": "http://ollama:11434/"}, get, nil)
	if len(asked) != 1 || asked[0] != "http://ollama:11434/api/ps" {
		t.Errorf("the default engine and the same judge are one endpoint: %v", asked)
	}
}

func TestReadSpeeds(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	if s := ReadSpeeds(filepath.Join(t.TempDir(), "none.json"), now); len(s.Values) != 0 || s.Why != NoWriter {
		t.Errorf("absent: %+v", s)
	}
	p := filepath.Join(t.TempDir(), "speed.json")
	_ = os.WriteFile(p, []byte(`{"a": {"words_per_s": 12, "at": 2000000000}, "b": {"words_per_s": true, "at": 2000000000},
		"c": {"words_per_s": 1.5, "at": 1999978399}, "d": {"words_per_s": -1, "at": 2000000000}, "e": {"words_per_s": 2.5, "at": 1999978400}, "f": 3}`), 0o600)
	s := ReadSpeeds(p, now)
	if len(s.Values) != 2 || s.Values["a"] != 12 || s.Values["e"] != 2.5 || s.Why != "" {
		t.Errorf("speeds: %+v", s)
	}
}

// TestNoRedirectIsFollowed: hw_sender.py::_NoRedirect. A redirect is the answer: neither the health read nor
// the signed report reaches the other host, and no relay token travels with the report.
func TestNoRedirectIsFollowed(t *testing.T) {
	var mu sync.Mutex
	var elsewhere []string
	var tokens []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere = append(elsewhere, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(mark))
	}))
	defer other.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Dendra-Token"))
		mu.Unlock()
		code := http.StatusFound
		if r.Method == "POST" {
			code = http.StatusTemporaryRedirect
		}
		http.Redirect(w, r, other.URL+r.URL.Path, code)
	}))
	defer registry.Close()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("fixture-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := relay.ConfigureToken(path, registry.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.ConfigureToken(path+".absent", "") })
	if code, text, _ := Get(registry.URL+"/hw-report/health", time.Second); code != 302 || text != "" {
		t.Errorf("health: %d %q", code, text)
	}
	if code, _ := Post(registry.URL+"/hw-report", []byte("{}"), map[string]string{"X-Dendra-Sig": "s"}); code != 307 {
		t.Errorf("report: %d", code)
	}
	if len(elsewhere) != 0 {
		t.Errorf("followed to another host: %v", elsewhere)
	}
	for _, tok := range tokens {
		if tok != "" {
			t.Errorf("a relay token was sent: %q", tok)
		}
	}
	if code, _ := Post("http://127.0.0.1:9/hw-report", []byte("{}"), nil); code != 0 {
		t.Errorf("nothing listens: %d", code)
	}
}

func TestBenchTarget(t *testing.T) {
	for raw, want := range map[string]bool{"http://127.0.0.1:8080": true, "http://127.0.0.1:8080/": true,
		"http://127.0.0.1:@elsewhere.example/": false, "https://127.0.0.1:8080": false, "http://localhost:8080": false,
		"http://127.0.0.1": false, "http://127.0.0.1:8080/x": false} {
		if BenchTarget(raw) != want {
			t.Errorf("BenchTarget(%q) != %v", raw, want)
		}
	}
}

// TestOpenSignsOnlyTheOpenIdentity: the sender `run` opens signs for the identity it was given, never for
// another name the resolved file holds.
func TestOpenSignsOnlyTheOpenIdentity(t *testing.T) {
	s := Open("dm1a", t.TempDir(), &chaincli.Chain{ID: "dm1a"}, "dendra1x", map[string]string{}, nil)
	if _, err := s.Deps.Sign([]byte("{}"), "dm1b", "hw-detail/n", 1, ""); err == nil || !strings.Contains(err.Error(), "not the open identity") {
		t.Errorf("signed for another identity: %v", err)
	}
	if _, err := Open("dm1a", "", nil, "", nil, nil).Deps.Sign(nil, "dm1a", "k", 1, ""); err == nil {
		t.Error("signed without an identity")
	}
	if s.Status != StatusFileDefault {
		t.Errorf("status file %s", s.Status)
	}
}

func imports(t *testing.T, dir string) map[string]bool {
	out := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range parsed.Imports {
			p, _ := strconv.Unquote(i.Path.Value)
			out[p] = true
		}
	}
	return out
}

// TestHardwareGuard is the guard of G67 in the port: the reader of the cards (internal/hw, nvidia-smi) holds
// no key and no network, and this sender, which holds both, does not reach the reader's code: it reads the
// file the reader wrote, and nothing names nvidia-smi here.
func TestHardwareGuard(t *testing.T) {
	const base = "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/"
	for p := range imports(t, "../hw") {
		if strings.HasPrefix(p, "net") || p == "crypto/tls" || p == base+"relay" || p == base+"chaincli" ||
			p == base+"identity" || p == base+"hwsend" || p == base+"wire" {
			t.Errorf("internal/hw imports %s", p)
		}
	}
	for p := range imports(t, ".") {
		if p == base+"hw" {
			t.Errorf("internal/hwsend imports the card reader")
		}
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if !strings.HasSuffix(f, "_test.go") && strings.Contains(string(b), "nvidia-smi") {
			t.Errorf("%s names nvidia-smi", f)
		}
	}
}

func TestPrivateMemoryReport(t *testing.T) {
	dir := t.TempDir()
	fp := strings.Repeat("a", 64)
	if err := os.WriteFile(filepath.Join(dir, DetailName), []byte(`{"at":2000000000,"cards_state":"read","cards":[{"fingerprint":"`+fp+`"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "memory"), 0700); err != nil {
		t.Fatal(err)
	}
	data := `{"at":2000000000,"kit_version":7,"results":{"` + fp + `":{"state":"failed","bytes_tested":123,"uuid":"PRIVATE"}}}`
	if err := os.WriteFile(filepath.Join(dir, "memory", "result.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	k := uint64(7)
	d := ReadDetail(dir, time.Unix(2000000000, 0))
	b, _ := BuildBody(d, nil, nil, &k)
	if !strings.Contains(string(b), `"state":"failed"`) || strings.Contains(string(b), "PRIVATE") {
		t.Fatalf("memory result missing or private field disclosed: %s", b)
	}
	k++
	b, _ = BuildBody(d, nil, nil, &k)
	if strings.Contains(string(b), `"state":"failed"`) {
		t.Fatal("report from a previous kit")
	}
}

func TestHostMemoryInSignedRound(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	dir := t.TempDir()
	env := map[string]string{ReportURLEnv: testReport, DetailDirEnv: t.TempDir(), "DENDRA_MEMTEST_DIR": dir}
	fp := strings.Repeat("b", 64)
	for _, tc := range []struct {
		at        int64
		row, want string
	}{
		{now.Unix(), `{"state":"passed","bytes_tested":12,"read_mb_s":1,"write_mb_s":2}`, `"state":"passed"`},
		{now.Unix(), `{"state":"passed","bytes_tested":12}`, `"state":"not_read"`},
		{now.Unix(), `{"state":"not_read","reason":"no_cuda"}`, `"reason":"no_cuda"`},
		{now.Unix() - DetailMaxAge - 1, `{"state":"failed","bytes_tested":12}`, `"memtest":[]`},
	} {
		data := fmt.Sprintf(`{"at":%d,"kit_version":17,"results":{"%s":%s}}`, tc.at, fp, tc.row)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		f := fake{healthCode: 200, health: mark, status: status(`"42"`, "false"), postCode: 200}
		res := OneRound("dm1abc", keydir(t, ""), env, f.deps(now))
		if res.Outcome() != Sent || len(f.signed) != 1 || len(f.posted) != 1 || !strings.Contains(string(f.posted[0]), tc.want) {
			t.Fatalf("round %v posted %q, want %s", res, f.posted, tc.want)
		}
	}
}

func TestHardwareReportCarriesEnabledAndDisabledNodeModes(t *testing.T) {
	for _, on := range []bool{false, true} {
		data, _ := BuildBody(Detail{NodeEnabled: &on}, nil, nil, nil)
		if !strings.Contains(string(data), fmt.Sprintf(`"node_enabled":%t`, on)) {
			t.Fatal(string(data))
		}
	}
}

func TestWorkModelInPrivateBody(t *testing.T) {
	b, _ := BuildBody(Detail{WorkModel: "text-12gb", WorkVerdict: "different"}, nil, nil, nil)
	if !strings.Contains(string(b), `"work_model":"text-12gb","work_model_verdict":"different"`) {
		t.Fatal(string(b))
	}
}
