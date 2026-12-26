package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The whole way of a question with a search, on this machine alone: this gateway, the miner's own program in another
// process, a scripted model, a scripted searcher behind its socket, and the juror's reading of what came out. No chain and
// no network.

const lighthouseAnswer = "It reopened on 21 December [1]."

type minerBench struct {
	*wordsBench
	program string // the tests of cmd/dendra-miner, which hold the miner and the juror
	work    string
	engine  string
	relayed string

	mu       sync.Mutex
	requests map[string]map[string]any // left on the relay, by job
	journal  map[string]map[string]any // of the miner, by job
	keys     map[string]*scribe
	asked    []map[string]any // of the searcher
	paths    []string         // of the engine
}

func newMinerBench(t *testing.T, program string) *minerBench {
	t.Helper()
	b := &minerBench{program: program, work: t.TempDir(), requests: map[string]map[string]any{}, journal: map[string]map[string]any{}, keys: map[string]*scribe{}}
	b.wordsBench = newSearchBench(t, "web", "bing:20", nil, nil)
	b.relay.miner = b.answer
	front := httptest.NewServer(http.HandlerFunc(b.serveRelay))
	t.Cleanup(front.Close)
	b.relayed = front.URL
	b.g.jobs.(*networkJobs).relay.base = front.URL
	engine := httptest.NewServer(http.HandlerFunc(b.serveEngine))
	t.Cleanup(engine.Close)
	b.engine = engine.URL
	if err := os.Mkdir(filepath.Join(b.work, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	chain := `#!/bin/sh
case "$*" in
*assigned-committee*) echo '{"members":["dm1"]}';;
*get-job*) echo '{"job":{"client":"dendra1payer"}}';;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(b.work, "bin", "dendrad"), []byte(chain), 0o700); err != nil {
		t.Fatal(err)
	}
	b.serveSearcher()
	return b
}

// serveRelay is the relay of the gateway's bench, with the routes that a miner uses.
func (b *minerBench) serveRelay(w http.ResponseWriter, r *http.Request) {
	kind, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	jid, _, _ := strings.Cut(key, "__")
	switch {
	case r.Method == http.MethodPost && kind == "req":
		raw, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		b.mu.Lock()
		b.requests[jid] = doc
		b.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
	case r.Method == http.MethodGet && kind == "req":
		b.mu.Lock()
		defer b.mu.Unlock()
		_ = json.NewEncoder(w).Encode(b.requests[jid])
		return
	case kind == "list":
		b.relay.mu.Lock()
		defer b.relay.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"req": []string{b.relay.jid + "__dm1"}, "res": []string{}})
		return
	case r.Method == http.MethodPost && kind == live.Route:
		frame, _ := io.ReadAll(r.Body)
		(&scribe{relay: b.relay}).deliver(frame, nil)
		return
	}
	b.relay.ServeHTTP(w, r)
}

// serveEngine is a model that asks for one search when it can, and writes from what came back.
func (b *minerBench) serveEngine(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.paths = append(b.paths, r.URL.Path)
	b.mu.Unlock()
	const end = `"done":true,"done_reason":"stop","prompt_eval_count":20,"eval_count":6,"eval_duration":120000000}` + "\n"
	switch {
	case r.URL.Path == "/api/ps":
		_, _ = io.WriteString(w, `{"models":[{"name":"worker:latest"}]}`)
	case r.URL.Path == "/api/generate":
		_, _ = io.WriteString(w, `{"model":"worker","response":"I do not know the day.","done":false}`+"\n"+`{"model":"worker","response":"",`+end)
	case strings.Contains(string(raw), `"tools":`):
		_, _ = io.WriteString(w, `{"model":"worker","message":{"content":"","tool_calls":[{"function":{"name":"web_search","arguments":{"query":"Arlen lighthouse"}}}]},"done":false}`+"\n"+
			`{"model":"worker","message":{"content":""},`+end)
	case strings.Contains(string(raw), "| The Arlen lighthouse reopened on 21 December."):
		_, _ = io.WriteString(w, `{"model":"worker","message":{"content":"`+lighthouseAnswer+`"},"done":false}`+"\n"+`{"model":"worker","message":{"content":""},`+end)
	default:
		b.t.Errorf("the model was asked %s %s", r.URL.Path, raw)
	}
}

func (b *minerBench) serveSearcher() {
	folder, err := os.MkdirTemp("", "ask") // the name of a socket is short
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { os.RemoveAll(folder) })
	l, err := net.Listen("unix", filepath.Join(folder, "ask.sock"))
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { l.Close() })
	b.t.Setenv("DENDRA_TEST_SOCKET", l.Addr().String())
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			var ask map[string]any
			_ = json.Unmarshal(line, &ask)
			if ask["do"] == "status" {
				_ = json.NewEncoder(c).Encode(map[string]any{"at": time.Now()})
			} else {
				b.mu.Lock()
				b.asked = append(b.asked, ask)
				b.mu.Unlock()
				_ = json.NewEncoder(c).Encode(map[string]any{"outcome": "found", "at": time.Now(), "web": "found",
					"asked": []websearch.Asked{{Engine: "bing", State: websearch.WebFound}},
					"results": []websearch.Result{{Number: 1, Title: "Arlen lighthouse", Address: "https://en.wikipedia.org/wiki/Arlen_lighthouse",
						Text: "The Arlen lighthouse reopened on 21 December.", Via: "bing"}}})
			}
			c.Close()
		}
	}()
}

// run hands a case to the other program and reads what it wrote.
func (b *minerBench) run(c map[string]any) map[string]any {
	folder, err := os.MkdirTemp(b.work, "case")
	if err != nil {
		b.t.Error(err)
		return nil
	}
	path, result := filepath.Join(folder, "case.json"), filepath.Join(folder, "out.json")
	c["Out"], c["Miner"], c["Key"] = result, "dm1", hex.EncodeToString(b.relay.key.Bytes())
	raw, _ := json.Marshal(c)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		b.t.Error(err)
		return nil
	}
	cmd := exec.Command(b.program, "-test.run", "^TestTheOtherProgramOfTheGatewayBench$", "-test.timeout", "60s")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(b.work, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"), "DENDRA_TEST_GATEWAY_BENCH="+path,
		"DENDRA_ENGINE_SPEED_FILE="+filepath.Join(folder, "speed.json"))
	if out, err := cmd.CombinedOutput(); err != nil {
		b.t.Errorf("the other program: %v\n%s", err, out)
	}
	var doc map[string]any
	if raw, err = os.ReadFile(result); err == nil {
		err = json.Unmarshal(raw, &doc)
	}
	if err != nil {
		b.t.Error(err)
	}
	return doc
}

// answer runs one pass of the miner, for each question left on the relay. A deposit is signed with an account that only a chain
// can give, so what the miner was about to deposit is read in its journal and put on the relay from here.
func (b *minerBench) answer(s *scribe) {
	b.relay.mu.Lock()
	jid := b.relay.jid
	b.relay.mu.Unlock()
	journal := b.run(map[string]any{"Do": "answer", "Relay": b.relayed, "Engine": b.engine, "Model": "worker", "Socket": os.Getenv("DENDRA_TEST_SOCKET"),
		"Dir": b.t.TempDir(), "Network": "KIT_VERSION=12\nWEB_SEARCH=bing:20\n"})
	entry, _ := journal[jid+"__dm1"].(map[string]any)
	sealed, _ := entry["sealed"].(map[string]any)
	if sealed == nil {
		b.t.Errorf("the miner has no answer: %v", journal)
	}
	b.set("commit-"+jid+"__dm1", record(jid, "dm1", strField(entry, "weights_hash"), strField(entry, "answer_hash")))
	b.relay.mu.Lock()
	b.relay.answer = sealed
	b.relay.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keys[jid], b.journal[jid] = s, entry
}

// job is the last question, once its miner is done with it.
func (b *minerBench) job() string {
	b.t.Helper()
	b.relay.mu.Lock()
	jid := b.relay.jid
	b.relay.mu.Unlock()
	for range 1000 {
		b.mu.Lock()
		done := b.keys[jid] != nil
		b.mu.Unlock()
		if done {
			return jid
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.t.Fatal("the miner never ended")
	return ""
}

// revealed opens the answer that the relay holds for a job, as the reveal of the miner does.
func (b *minerBench) revealed(jid string) (string, seal.Form) {
	b.t.Helper()
	b.relay.mu.Lock()
	nonce, _ := hex.DecodeString(strField(b.relay.answer, "nonce"))
	ct, _ := hex.DecodeString(strField(b.relay.answer, "ct"))
	b.relay.mu.Unlock()
	text, form, err := seal.OpenAnswerForm(jid, b.keys[jid].key, b.keys[jid].nonce, seal.Sealed{Nonce: nonce, CT: ct})
	if err != nil {
		b.t.Fatal(err)
	}
	return text, form
}

func (b *minerBench) judge(jid, answer string) map[string]any {
	b.t.Helper()
	return b.run(map[string]any{"Do": "judge", "Job": jid, "Request": b.requests[jid], "Commit": b.journal[jid],
		"Reveal": map[string]any{"prompt": "User: hi\nAssistant:", "answer": answer, "session_key": hex.EncodeToString(b.keys[jid].key)}})
}

func TestASearchFromEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripted chain is a shell script")
	}
	program := filepath.Join(t.TempDir(), "miner.test")
	if out, err := exec.Command("go", "test", "-c", "-o", program, "../dendra-miner").CombinedOutput(); err != nil {
		t.Fatalf("the miner does not build: %v\n%s", err, out)
	}
	t.Run("the whole answer", func(t *testing.T) { wholeQuestion(t, newMinerBench(t, program)) })
	t.Run("live", func(t *testing.T) { liveQuestion(t, newMinerBench(t, program)) })
}

func wholeQuestion(t *testing.T, b *minerBench) {

	// The switch is on: the answer comes with its sources.
	code, doc, raw := b.reply(askSearch)
	if code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	expect(t, "with the switch on", doc, map[string]string{"dendra.search.status": `"searched"`, "dendra.search.miner": `"dm1"`,
		"choices.0.message.content": `"` + lighthouseAnswer + `"`, "dendra.proof.state": `"match"`})
	for _, want := range []string{"Arlen lighthouse", "https://en.wikipedia.org/wiki/Arlen_lighthouse"} {
		if !strings.Contains(raw, want) {
			t.Errorf("the reply does not show %q: %s", want, raw)
		}
	}
	searched := b.job()
	if len(b.asked) != 1 || b.asked[0]["account"] != "dendra1payer" || fmt.Sprint(b.asked[0]["engines"]) == "<nil>" {
		t.Errorf("the searcher was asked %v", b.asked)
	}
	envelope, form := b.revealed(searched)
	if form != seal.FormEnvelope {
		t.Fatalf("the answer has the form %d", form)
	}
	// The juror accepts it, from the texts that it holds.
	if v := b.judge(searched, envelope); v["accepted"] != true || v["read"] != true || v["why"] != "" {
		t.Errorf("the juror says %v of an honest search", v)
	}

	// The switch is off: the same miner, the same model, and today's answer.
	b.paths = nil
	code, doc, raw = b.reply(`"temperature":1`)
	if code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	expect(t, "with the switch off", doc, map[string]string{"choices.0.message.content": `"I do not know the day."`, "dendra.search": "null",
		"dendra.proof.state": `"match"`, "dendra.proof.sealed": "null"})
	plain := b.job()
	if answer, form := b.revealed(plain); form == seal.FormEnvelope || answer != "I do not know the day." || len(b.asked) != 1 ||
		strings.Contains(strings.Join(b.paths, " "), "/api/chat") {
		t.Errorf("form %d, answer %q, %d searches, engine %q", form, answer, len(b.asked), b.paths)
	}
	// The same envelope, committed and revealed for this job, whose request offered nothing, is judged as the text that it is.
	b.journal[plain] = nil
	if v := b.judge(plain, envelope); v["refused"] != true || v["read"] == true || v["why"] != "the request did not offer to read one" {
		t.Errorf("the juror says %v of a search that was never offered", v)
	}
}

// The person who reads the words live sees the search first.
func liveQuestion(t *testing.T, b *minerBench) {
	r := b.question(askWords + "," + askSearch)
	for {
		if _, ok := r.see(60 * time.Second); !ok {
			break
		}
	}
	b.job()
	raw := strings.Join(r.raw, "\n")
	last := -1
	for _, event := range []string{`"phase":"searching","query":"Arlen lighthouse"`, `"phase":"reading","results":1`} {
		at := strings.Index(raw, event)
		if at <= last {
			t.Errorf("%s is missing or late\n%s", event, raw)
		}
		last = at
	}
	if r.screen != lighthouseAnswer {
		t.Errorf("the screen ends with %q", r.screen)
	}
	var tail map[string]any
	_ = json.Unmarshal([]byte(r.tail), &tail)
	expect(t, "the last block", tail, map[string]string{"dendra.search.status": `"searched"`, "dendra.live.matches": "true"})
}
