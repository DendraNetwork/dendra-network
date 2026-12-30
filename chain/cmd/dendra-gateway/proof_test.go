package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Bench of the proof of an answer: the gateway, its fake chain and its relay (live_test.go), and a miner that commits to what
// the case says and seals the proof that the case gives.

const benchSalt = "5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de5a17c0de"

var benchWeights = strings.Repeat("4f", 32)

// proof is the field of an honest miner, as it stands in the body of its result.
func (s *scribe) proof(salt string) string {
	sealed, err := seal.SealProof(s.relay.jid, s.key, s.nonce, salt)
	if err != nil {
		s.relay.t.Error(err)
	}
	field, _ := json.Marshal(sealed.Field())
	return `"proof":` + string(field)
}

// beside puts text in the body of the next result.
func (s *scribe) beside(text string) {
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	s.relay.beside = text
}

// record is a commit as the chain gives it.
func record(job, miner, weights, hash string) string {
	fields := map[string]string{"job_id": job + "__" + miner, "result_commit": strings.Repeat("ab", 32), "model_id": "m"}
	if weights != "" {
		fields["weights_hash"] = weights
	}
	if hash != "" {
		fields["answer_hash"] = hash
	}
	raw, _ := json.Marshal(map[string]any{"commit": fields})
	return string(raw)
}

// commits is an honest commit to these bytes, under the key of the bench's only miner.
func (b *wordsBench) commits(s *scribe, committed string) {
	b.set("commit-"+s.relay.jid+"__dm1", record(s.relay.jid, "dm1", benchWeights, jobstypes.AnswerHash(s.relay.jid, "dm1", benchWeights, benchSalt, []byte(committed))))
}

// everything is all that the gateway wrote: its journal, and each file of its home and of its chain.
func (b *wordsBench) everything() string {
	b.t.Helper()
	all := b.log.String()
	if err := filepath.WalkDir(b.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // a payment file leaves while it is listed
		}
		raw, _ := os.ReadFile(path)
		all += "\n" + path + "\n" + string(raw)
		return nil
	}); err != nil {
		b.t.Fatal(err)
	}
	return all
}

func TestTheReaderCanCompareTheAnswerWithItsCommit(t *testing.T) {
	const text = "Tea is a drink. \u0419t\u0439, \u0634\u0627\u064a, \U0001F375"
	hash := func(s *scribe, committed string) string {
		return `"` + jobstypes.AnswerHash(s.relay.jid, "dm1", benchWeights, benchSalt, []byte(committed)) + `"`
	}
	salt, weights := `"`+benchSalt+`"`, `"`+benchWeights+`"`
	for name, c := range map[string]struct {
		field  func(*scribe) string
		commit func(*wordsBench, *scribe)
		want   func(*scribe) map[string]string
		reason string // of a reply that gives nothing to compare
		said   int    // lines of the journal about a mismatch
		gone   bool   // the payment finds another document
	}{
		"the words it committed to": {commit: func(b *wordsBench, s *scribe) { b.commits(s, text) },
			want: func(s *scribe) map[string]string {
				return map[string]string{"state": `"match"`, "salt": salt, "weights_hash": weights, "answer_hash": hash(s, text)}
			}},
		"other words": {commit: func(b *wordsBench, s *scribe) { b.commits(s, text+" ") }, said: 1,
			want: func(s *scribe) map[string]string {
				return map[string]string{"state": `"mismatch"`, "salt": salt, "weights_hash": weights, "answer_hash": hash(s, text+" ")}
			}},
		"a commit that names no weights": {commit: func(b *wordsBench, s *scribe) {
			b.set("commit-"+s.relay.jid+"__dm1", record(s.relay.jid, "dm1", "", jobstypes.AnswerHash(s.relay.jid, "dm1", "", benchSalt, []byte(text))))
		}, want: func(*scribe) map[string]string { return map[string]string{"state": `"match"`, "weights_hash": `""`} }},
		"no commit yet": {commit: func(b *wordsBench, s *scribe) { b.unset("commit") },
			want: func(*scribe) map[string]string {
				return map[string]string{"state": `"pending"`, "salt": salt, "answer_hash": "null", "weights_hash": "null"}
			}},
		"the commit of another miner": {commit: func(b *wordsBench, s *scribe) {
			b.set("commit-"+s.relay.jid+"__dm1", record(s.relay.jid, "dm2", benchWeights, jobstypes.AnswerHash(s.relay.jid, "dm2", benchWeights, benchSalt, []byte(text))))
		}, want: func(*scribe) map[string]string {
			return map[string]string{"state": `"pending"`, "salt": salt, "answer_hash": "null"}
		}},
		// sites/app/proof.js reads neither of the next two as a commit.
		"a commit that names no job": {commit: func(b *wordsBench, s *scribe) {
			b.set("commit-"+s.relay.jid+"__dm1", strings.Replace(record(s.relay.jid, "dm1", benchWeights, jobstypes.AnswerHash(s.relay.jid, "dm1", benchWeights, benchSalt, []byte(text))), `"job_id"`, `"id"`, 1))
		}, want: func(*scribe) map[string]string {
			return map[string]string{"state": `"pending"`, "salt": salt, "answer_hash": "null"}
		}},
		"a document without a commit": {gone: true, commit: func(b *wordsBench, s *scribe) { b.set("commit-"+s.relay.jid+"__dm1", "{}") },
			want: func(*scribe) map[string]string {
				return map[string]string{"state": `"pending"`, "salt": salt, "answer_hash": "null"}
			}},
		"a commit without the hash of an answer": {commit: func(b *wordsBench, s *scribe) {
			b.set("commit-"+s.relay.jid+"__dm1", record(s.relay.jid, "dm1", benchWeights, ""))
		}, reason: "commit"},
		"a commit whose hash has another form": {commit: func(b *wordsBench, s *scribe) {
			b.set("commit-"+s.relay.jid+"__dm1", record(s.relay.jid, "dm1", benchWeights, strings.ToUpper(jobstypes.AnswerHash(s.relay.jid, "dm1", benchWeights, benchSalt, []byte(text)))))
		}, reason: "commit"},
		"an older miner": {field: func(*scribe) string { return "" }, reason: "none"},
		"a proof for another job": {reason: "unopened", field: func(s *scribe) string {
			other, _ := seal.SealProof(s.relay.jid+"0", s.key, s.nonce, benchSalt)
			raw, _ := json.Marshal(other.Field())
			return `"proof":` + string(raw)
		}},
		"the answer as its own proof": {reason: "unopened", field: func(s *scribe) string {
			aead, _ := seal.AESGCM(s.key)
			nonce := []byte("twelve bytes")
			raw, _ := json.Marshal(seal.Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, []byte(benchSalt), seal.AnswerAAD(s.relay.jid, s.key, s.nonce))}.Field())
			return `"proof":` + string(raw)
		}},
		"a doubled proof":         {reason: "unopened", field: func(s *scribe) string { return s.proof(benchSalt) + "," + s.proof(benchSalt) }},
		"a proof, then nothing":   {reason: "unopened", field: func(s *scribe) string { return s.proof(benchSalt) + `,"proof":null` }},
		"a proof that is a text":  {reason: "unopened", field: func(*scribe) string { return `"proof":"` + benchSalt + `"` }},
		"a proof that is a list":  {reason: "unopened", field: func(*scribe) string { return `"proof":[1,{"nonce":[]}]` }},
		"a proof of a megabyte":   {reason: "unopened", field: func(*scribe) string { return `"proof":{"nonce":"00","ct":"` + strings.Repeat("ab", 1<<19) + `"}` }},
		"a proof that is a depth": {reason: "unopened", field: func(*scribe) string { return `"proof":` + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) }},
	} {
		for _, way := range []string{"whole", "live"} {
			t.Run(name+", "+way, func(t *testing.T) {
				var b *wordsBench
				var miner *scribe
				ready := make(chan bool)
				b = newWordsBench(t, nil, func(s *scribe) {
					<-ready
					miner = s
					field := s.proof
					if c.field != nil {
						field = func(string) string { return c.field(s) }
					}
					if c.commit != nil {
						c.commit(b, s)
					} else {
						b.commits(s, text)
					}
					s.beside(field(benchSalt))
					if way == "live" {
						s.write(text)
						s.end()
					}
					s.seal(text, seal.FormText, false)
				})
				close(ready)
				before := proofMismatches.Load()
				var doc any
				if way == "live" {
					r := b.question(askWords)
					r.rest()
					var tail map[string]any
					if err := json.Unmarshal([]byte(strings.TrimPrefix(r.tail, "data: ")), &tail); err != nil || r.screen != text {
						t.Fatalf("the reader sees %q, then %q: %v", r.screen, r.tail, err)
					}
					doc = at(tail, "dendra", "proof")
				} else {
					code, reply, raw := b.reply(`"temperature":1`)
					if code != 200 || at(reply, "choices", 0, "message", "content") != text {
						t.Fatalf("the answer is lost: %d %s", code, raw)
					}
					doc = at(reply, "dendra", "proof")
				}
				if c.reason != "" {
					if got, _ := json.Marshal(doc); string(got) != `{"reason":"`+c.reason+`","state":"unavailable"}` {
						t.Errorf("dendra.proof is %s", got)
					}
				} else {
					want := c.want(miner)
					want["sealed"], want["miner_id"] = "null", "null"
					expect(t, "dendra.proof", doc, want)
				}
				if c.gone {
					b.unset("commit-" + b.relay.jid + "__dm1")
				}
				b.set("commit", "") // the payment follows, whatever the proof says
				b.paidOnce()
				// The gateway reads the commit for the reply and again for the payment: a mismatch counts once.
				if got := int(proofMismatches.Load() - before); got != c.said || strings.Count(b.log.String(), saidMismatch) != c.said {
					t.Errorf("%d mismatches counted, %d wanted:\n%s", got, c.said, b.log.String())
				}
				unopened := 0
				if c.reason == "unopened" {
					unopened = 1
				}
				if got := strings.Count(b.log.String(), saidUnopened); got != unopened {
					t.Errorf("%d proofs that do not open are in the journal, %d wanted:\n%s", got, unopened, b.log.String())
				}
				if all := b.everything(); strings.Contains(all, benchSalt) || strings.Contains(all, text) || !strings.Contains(all, "paid ") {
					t.Errorf("the gateway keeps the salt or the answer:\n%.3000s", all)
				}
			})
		}
	}
}

// What the journal says of an answer that its miner did not commit to, and of a proof that does not open.
const (
	saidMismatch = "is not the one it committed to on the chain"
	saidUnopened = "beside its answer does not open"
)

// The commit usually comes after the reply, and the payment reads it: that is when the gateway sees that the words were others.
func TestACommitThatComesAfterTheReplyIsCompared(t *testing.T) {
	for name, c := range map[string]struct {
		committed string
		unlisted  bool              // the registry does not list the weights of the commit
		before    func(*wordsBench) // the reply
		after     func(*wordsBench) // the commit
		said      int
	}{
		"the same words": {committed: "four"},
		"other words":    {committed: "five", said: 1},
		"other words, under weights that the registry does not list": {committed: "five", unlisted: true},
		"other words, and the reply names no job":                    {committed: "five", said: 1, before: func(b *wordsBench) { b.g.cfg.exposeMeta = false }},
		// The queue finds the job paid before it reads any commit.
		"other words, in a job that another one paid": {committed: "five", said: 1, before: func(b *wordsBench) {
			q := b.g.settlements
			q.commitWait, q.firstPause, q.maxPause = 0, 20*time.Millisecond, 20*time.Millisecond
		}, after: func(b *wordsBench) { b.set("job-"+b.relay.jid, "open+paid+optimistic") }},
	} {
		t.Run(name, func(t *testing.T) {
			var b *wordsBench
			miner := make(chan *scribe, 1)
			ready := make(chan bool)
			b = newWordsBench(t, nil, func(s *scribe) {
				<-ready
				b.unset("commit")
				s.beside(s.proof(benchSalt))
				s.seal("four", seal.FormText, false)
				miner <- s
			})
			b.g.payer.workRows = []modelInfo{{id: "m", weights: []string{strings.Repeat("5e", 32), benchWeights}}}
			if c.unlisted {
				b.g.payer.workRows = nil
			}
			if c.before != nil {
				c.before(b)
			}
			close(ready)
			count := proofMismatches.Load()
			_, doc, raw := b.reply(`"temperature":1`)
			expect(t, raw, doc, map[string]string{"dendra.proof.state": `"pending"`})
			b.commits(<-miner, c.committed)
			if c.after == nil {
				b.set("commit", "")
				b.paidOnce()
			} else {
				c.after(b)
				b.until("the end of the payment", 20*time.Second, func() bool { return b.g.settlements.running() == 0 })
			}
			if got := int(proofMismatches.Load() - count); got != c.said || strings.Count(b.log.String(), saidMismatch) != c.said {
				t.Errorf("%d mismatches counted, %d wanted:\n%s", got, c.said, b.log.String())
			}
			if all := b.everything(); strings.Contains(all, benchSalt) || strings.Contains(all, `"four"`) {
				t.Errorf("the gateway writes the salt or the answer:\n%.3000s", all)
			}
		})
	}
}

// The registry names the weights that a commit can name, and the payment keeps a hash for each: never the words nor the salt.
func TestThePaymentKeepsHashesAlone(t *testing.T) {
	var model map[string]any
	if err := json.Unmarshal([]byte(`{"kind":"MODEL_KIND_TEXT","artifacts":[{"path":"a","sha256":"w1","role":"ARTIFACT_ROLE_WEIGHTS"},
		{"path":"b","sha256":"w2","role":"ARTIFACT_ROLE_ADAPTER"},{"path":"c","sha256":"aux","role":"ARTIFACT_ROLE_AUX"},{"path":"d","sha256":"none"},7]}`), &model); err != nil {
		t.Fatal(err)
	}
	c := nodeOnly("http://127.0.0.1:1").payer
	c.workRows = []modelInfo{readModelInfo("one", model), {id: "two", weights: []string{"w3"}}}
	for name, want := range map[string]string{"one": "[w1 w2]", "two": "[w3]", "three": "[]", modelID: "[w1 w2 w3]"} {
		if got := fmt.Sprint(c.knownWeights(name)); got != want {
			t.Errorf("the weights of %s are %s, want %s", name, got, want)
		}
	}
	m, a := &txMeter{}, &openedAnswer{miner: "dm1", bytes: []byte("four"), salt: benchSalt}
	m.compareLater("job1", a, c.knownWeights("one"))
	kept := m.toCompare()
	for _, weights := range []string{"", "w1", "w2"} {
		if kept.hashes[weights] != jobstypes.AnswerHash("job1", "dm1", weights, benchSalt, []byte("four")) {
			t.Errorf("the hash for the weights %q is %q", weights, kept.hashes[weights])
		}
	}
	if all := fmt.Sprintf("%+v", *kept); len(kept.hashes) != 3 || strings.Contains(all, "four") || strings.Contains(all, benchSalt) {
		t.Errorf("the payment keeps %s", all)
	}
}

// What is compared leaves the memory then, and at the latest when the job is said to be late.
func TestAnAnswerIsNotKeptForEver(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	q := b.g.settlements
	job := func() *settleJob {
		j := &settleJob{jid: "job1", meter: &txMeter{}, queuedSettlement: queuedSettlement{Height: 10}}
		j.meter.compareLater("job1", &openedAnswer{miner: "dm1", bytes: []byte("four"), salt: benchSalt}, nil)
		return j
	}
	j := job()
	b.set("height", strconv.Itoa(10+settleLateBlocks))
	if q.late(t.Context(), j); j.meter.toCompare() == nil {
		t.Error("the answer is gone before its commit could come")
	}
	b.set("height", strconv.Itoa(11+settleLateBlocks))
	if q.late(t.Context(), j); j.meter.toCompare() != nil {
		t.Error("the answer of a late job is kept")
	}
	for text, kept := range map[string]bool{record("job1", "dm2", "", ""): true, record("job1", "dm1", "", ""): false,
		record("job1", "dm1", "", jobstypes.AnswerHash("job1", "dm1", "", benchSalt, []byte("four"))): false} {
		j := job()
		b.set("commit", "")
		b.set("commit-job1__dm1", text)
		want := 1
		if kept { // the record of another miner anchors nothing
			want = 0
		}
		if n := q.chain.commitsAnchored("job1", []string{"dm1"}, j.meter); n != want || (j.meter.toCompare() != nil) != kept {
			t.Errorf("%d commits, kept %v after the payment read %s", n, !kept, text)
		}
	}
	var none *txMeter // a settlement that nobody meters
	none.compareLater("job1", &openedAnswer{salt: benchSalt}, nil)
	none.sawCommit(q.chain, "job1", nil)
	m := &txMeter{}
	if m.compareLater("job1", &openedAnswer{miner: "dm1"}, nil); m.toCompare() != nil {
		t.Error("an answer without a proof is kept")
	}
}

// The two ways of a gateway whose questions are paid by their caller.
func TestAPaidAnswerHasItsProof(t *testing.T) {
	for name, ask := range map[string]func(*networkJobs) (*jobResult, error){
		"a flat price":  func(n *networkJobs) (*jobResult, error) { return n.quick("hi", 500, 100, "payer", "", 5) },
		"a metered one": func(n *networkJobs) (*jobResult, error) { return n.quickMetered("hi", 100, 1, 32, "payer", "", 5) },
	} {
		for state, committed := range map[string]string{"match": "four", "mismatch": "five"} {
			t.Run(name+", "+state, func(t *testing.T) {
				var b *wordsBench
				ready := make(chan bool)
				b = newWordsBench(t, nil, func(s *scribe) {
					<-ready
					b.commits(s, committed)
					s.beside(s.proof(benchSalt))
					s.seal("four", seal.FormText, false)
				})
				close(ready)
				count := proofMismatches.Load()
				r, err := ask(b.g.jobs.(*networkJobs))
				if err != nil || r.Answer == nil {
					t.Fatal(r, err)
				}
				got := b.g.proofMeta(r, *r.Answer)
				if got == nil || got.State != state || got.Salt != benchSalt {
					t.Errorf("the reader is told %+v", got)
				}
				if said := proofMismatches.Load() - count; (said == 1) != (state == "mismatch") || said > 1 {
					t.Errorf("%d mismatches counted", said)
				}
			})
		}
	}
}

// With a search the bytes sealed are the envelope, and the words are cleaned: the reader gets the bytes, and what he hashes is
// what the chain holds.
func TestTheProofOfASearch(t *testing.T) {
	raw, err := websearch.WriteEnvelope(searched("Tea is a drink [1]. See http://elsewhere.example/x", "tea", nil, teaPage))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		text   string
		form   seal.Form
		shown  string
		sealed bool
	}{
		"an envelope":            {string(raw), seal.FormEnvelope, "Tea is a drink [1]. See elsewhere.example/x", true},
		"a text with an address": {"See http://elsewhere.example/x", seal.FormText, "See elsewhere.example/x", true},
		"a text without one":     {"Tea is a drink.", seal.FormText, "Tea is a drink.", false},
		"bytes that are no text": {"Tea \xff is \xe2\x82 a drink.", seal.FormText, "Tea \ufffd is \ufffd\ufffd a drink.", true},
	} {
		t.Run(name, func(t *testing.T) {
			var b *wordsBench
			ready := make(chan bool)
			b = newSearchBench(t, "sources", "", nil, func(s *scribe) {
				<-ready
				b.commits(s, c.text)
				s.beside(s.proof(benchSalt))
				s.seal(c.text, c.form, true)
			})
			close(ready)
			code, doc, reply := b.reply(askSearch)
			if code != 200 {
				t.Fatalf("%d %s", code, reply)
			}
			want := "null"
			if c.sealed {
				want = `"` + base64.StdEncoding.EncodeToString([]byte(c.text)) + `"`
			}
			expect(t, name, doc, map[string]string{"dendra.proof.state": `"match"`, "dendra.proof.sealed": want, "choices.0.message.content": `"` + c.shown + `"`})
		})
	}
}

// nodeOnly is a gateway that can do nothing but read this node.
func nodeOnly(address string) *gateway {
	g := &gateway{cfg: &config{exposeMeta: true, env: envReader(map[string]string{restURLEnv: address})}, logf: func(string, ...any) {}}
	g.payer = newChainClient(g.cfg, g.logf)
	return g
}

// A node that does not answer holds the reply back for a few seconds at most, and the reader is told that nothing was compared.
func TestANodeThatHangsDoesNotHoldTheAnswer(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer node.Close()
	g := nodeOnly(node.URL)
	g.payer.readUnit = 20 * time.Millisecond
	start := time.Now()
	got := g.proofMeta(&jobResult{JID: "job1", Committee: []string{"dm1"}, opened: &openedAnswer{miner: "dm1", bytes: []byte("four"), salt: benchSalt}}, "four")
	if took := time.Since(start); took > time.Second || got == nil || got.State != proofPending || got.Salt != benchSalt {
		t.Errorf("after %s: %+v", took, got)
	}
}

// With DENDRA_EXPOSE_META=0 the reply names no job: the reader is told the state, and nothing that names the job.
func TestAHiddenJobStaysHidden(t *testing.T) {
	for state, committed := range map[string]string{"match": "four", "mismatch": "five"} {
		var b *wordsBench
		ready := make(chan bool)
		b = newWordsBench(t, map[string]string{"DENDRA_EXPOSE_META": "0"}, func(s *scribe) {
			<-ready
			b.commits(s, committed)
			s.beside(s.proof(benchSalt))
			s.seal("four", seal.FormText, false)
		})
		close(ready)
		_, doc, raw := b.reply(`"temperature":1`)
		expect(t, state, doc, map[string]string{"dendra.proof": `{"state":"` + state + `"}`})
		if strings.Contains(raw, benchSalt) || strings.Contains(raw, b.relay.jid) {
			t.Errorf("the reply names the job: %s", raw)
		}
		b.paidOnce()
	}
}

// Of several members, the proof is the one of a member that gave the answer shown.
func TestTheProofOfAMemberOfTheCommittee(t *testing.T) {
	four, five := "four", "five"
	opened := func(miner, text, salt string) openedAnswer {
		return openedAnswer{miner: miner, bytes: []byte(text), salt: salt}
	}
	for name, c := range map[string]struct {
		answer  *string
		results map[string]*string
		opened  map[string]openedAnswer
		want    string
	}{
		"the first that gave it": {&four, map[string]*string{"a": &five, "b": &four, "c": &four}, map[string]openedAnswer{"a": opened("a", five, "1"), "b": opened("b", four, "2"), "c": opened("c", four, "3")}, "b"},
		"the first with a proof": {&four, map[string]*string{"a": &four, "b": &four, "c": nil}, map[string]openedAnswer{"a": opened("a", four, ""), "b": opened("b", four, "2")}, "b"},
		"none has a proof":       {&four, map[string]*string{"a": &five, "b": &four}, map[string]openedAnswer{"a": opened("a", five, "1"), "b": opened("b", four, "")}, "b"},
		"no answer":              {nil, map[string]*string{"a": nil}, map[string]openedAnswer{"a": opened("a", five, "1")}, ""},
	} {
		sub := &submission{committee: []string{"a", "b", "c"}, opened: c.opened}
		if got := sub.openedFor(c.answer, c.results); got.miner != c.want {
			t.Errorf("%s: the proof of %q", name, got.miner)
		}
	}
	meta := nodeOnly("http://127.0.0.1:1").proofMeta(&jobResult{JID: "job1", Committee: []string{"a", "b"}, opened: &openedAnswer{miner: "b", bytes: []byte(four), salt: benchSalt}}, four)
	if meta.MinerID != "b" || meta.State != proofPending {
		t.Errorf("the reader is told %+v", meta)
	}
}

// The chat suite checks these same replies with the shipped proof.js.
const proofReplies = "testdata/proof_replies.json"

type proofReply struct {
	Name      string          `json:"name"`
	Miner     string          `json:"miner"`
	Weights   string          `json:"weights"`
	Sealed    string          `json:"sealed_hex"`
	Committed string          `json:"committed_hex"`
	Shown     string          `json:"shown"`
	Commit    json.RawMessage `json:"commit"` // null when there is none yet
	Dendra    json.RawMessage `json:"dendra"`
}

// plainASCII escapes what is outside ASCII, so that a joiner or a mark of direction is seen by who reads the file.
func plainASCII(text []byte) []byte {
	var out []byte
	for _, unit := range utf16.Encode([]rune(string(text))) {
		if unit < utf8.RuneSelf {
			out = append(out, byte(unit))
		} else {
			out = fmt.Appendf(out, "\\u%04x", unit)
		}
	}
	return out
}

func TestTheRepliesThatThePageChecks(t *testing.T) {
	envelope, err := websearch.WriteEnvelope(searched("Tea [1] is a drink, see http://elsewhere.example/x and https://en.wikipedia.org/wiki/Tea.", "tea", nil, teaPage))
	if err != nil {
		t.Fatal(err)
	}
	padded := func(text string) string {
		frame, err := pseudonym.Pad([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return string(frame)
	}
	const everyMark = "![x](http://a.example) [y]: b <b>c</b> <!-- d --> &#33; &colon; (\"//e =/\\f \"http://www.g 1https://h)" +
		" https://en.wikipedia.org/wiki/Tea\"/x https://en.wikipedia.org/wiki/Tea<?x [t](https://en.wikipedia.org/wiki/Tea)/x" +
		" [t](https://en.wikipedia.org/wiki/Tea_(leaf))\"/x [t](https://en.wikipedia.org/wiki/Tea)~//x (https://en.wikipedia.org/wiki/Tea). \u043d\u0435\u043c\u043d\u043e\u0433\u043e http://\u0434"
	const job = "job1797902728781x516ff8af"
	var replies []proofReply
	for _, c := range []struct {
		name, sealed, committed, weights string
		late, marks                      bool // marks: the answer of a search that is no envelope
	}{
		{name: "plain", sealed: "The sea that rises and falls.", weights: benchWeights},
		{name: "no weights", sealed: "The sea that rises and falls."},
		{name: "accents", sealed: "\u017b\u00f3\u0142\u0107 \u00df\u00df, e\u0301", weights: benchWeights},
		{name: "right to left", sealed: "\u05e9\u05dc\u05d5\u05dd \u0645\u0631\u062d\u0628\u0627 \u200f1", weights: benchWeights},
		{name: "emoji", sealed: "\U0001F30A\U0001F469\u200d\U0001F680", weights: benchWeights},
		{name: "nothing", sealed: "", weights: benchWeights},
		{name: "one byte", sealed: "4", weights: benchWeights},
		{name: "line ends and a mark of order", sealed: "\ufeffa\r\nb\n\x00<&>", weights: benchWeights},
		{name: "bytes that are no text", sealed: "a\xffb\xe2\x82 \xf0\x9f c", weights: benchWeights},
		{name: "a search", sealed: string(envelope), weights: benchWeights},
		{name: "padded", sealed: padded("The sea that rises and falls. \u0419t\u0439"), weights: benchWeights},
		{name: "nothing, padded", sealed: padded(""), weights: benchWeights},
		{name: "a search, padded", sealed: padded(string(envelope)), weights: benchWeights},
		{name: "marks between bytes that are no text", sealed: "\xffWWW.\xff https://\xe2\x82", marks: true, weights: benchWeights},
		{name: "marks", sealed: everyMark, marks: true, weights: benchWeights},
		{name: "other words", sealed: "The answer is 41.", committed: "The answer is 42.", weights: benchWeights},
		{name: "a search with other words", sealed: string(envelope), committed: string(envelope) + " ", weights: benchWeights},
		{name: "not on the chain yet", sealed: "The sea that rises and falls.", weights: benchWeights, late: true},
		{name: "a search, not on the chain yet", sealed: string(envelope), weights: benchWeights, late: true},
	} {
		if c.committed == "" {
			c.committed = c.sealed
		}
		text, err := pseudonym.Unpad([]byte(c.sealed)) // as seal.OpenAnswerForm reads it
		if err != nil {
			t.Fatal(err)
		}
		shown := string(text)
		if e, err := websearch.ReadEnvelope(text); err == nil {
			shown = plainMarks(e.Answer, true)
		}
		if c.marks {
			shown = plainMarks(shown, true)
		}
		commit := record(job, "dm1", c.weights, jobstypes.AnswerHash(job, "dm1", c.weights, benchSalt, []byte(c.committed)))
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.late || r.URL.Path != jobsPath+"commit/"+job+"__dm1" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, commit)
		}))
		g := nodeOnly(node.URL)
		result := &jobResult{JID: job, Committee: []string{"dm1"}, opened: &openedAnswer{miner: "dm1", bytes: []byte(c.sealed), salt: benchSalt}}
		meta := g.dendraMeta(result)
		meta.Proof = g.proofMeta(result, shown)
		node.Close()
		dendra, err := json.Marshal(map[string]any{"job_id": meta.JobID, "miner_id": meta.MinerID, "proof": meta.Proof})
		if err != nil {
			t.Fatal(err)
		}
		if c.late {
			commit = "null"
		}
		replies = append(replies, proofReply{Name: c.name, Miner: "dm1", Weights: c.weights, Sealed: hex.EncodeToString([]byte(c.sealed)),
			Committed: hex.EncodeToString([]byte(c.committed)), Shown: shown, Commit: json.RawMessage(commit), Dendra: dendra})
	}
	got, err := json.MarshalIndent(replies, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	got = plainASCII(got)
	if path := os.Getenv("DENDRA_TEST_PROOF_REPLIES"); path != "" {
		if err := os.WriteFile(path, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(proofReplies)
	if err != nil || strings.TrimSpace(string(want)) != string(got) {
		t.Errorf("%s is not what the gateway answers (%v). DENDRA_TEST_PROOF_REPLIES=<file> writes it", proofReplies, err)
	}
}

// A paid job keeps its reply on disk for a second reading, so it carries no proof, from whatever miner.
func TestAWorkloadKeepsNoProof(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	first := deliveryPost(t, g, workloadPath)
	if first.Code != 200 || !strings.Contains(first.Body.String(), `"content":"42"`) {
		t.Fatalf("the bench measures nothing: %d %s", first.Code, first.Body.String())
	}
	all, files := first.Body.String(), 0
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		all += string(raw)
		files++
		return err
	}); err != nil || files == 0 {
		t.Fatal(files, err)
	}
	if strings.Contains(all, benchSalt) || strings.Contains(all, `"proof":`) {
		t.Errorf("a proof is kept or given: %.3000s", all)
	}
}

// A reader who lost the connection after acceptance can still check and share
// the answer. The chain has no commit yet when the stream ends.
func TestResumedSearchProof(t *testing.T) {
	const job = "job1797902728781x516ff8af"
	const miner = "dm1j7gkmq2hurd4fcuxs5rf7c"
	const sealed = "dendra/answer/v2\n" +
		`{"answer":"See https://tea.example.com [1].","status":"searched","rounds":[` +
		`{"query":"tea","kind":"","lang":"","at":"2027-01-02T03:04:05Z","outcome":"found","web":"","results":[` +
		`{"number":1,"title":"Tea","address":"https://en.wikipedia.org/wiki/Tea","text":"A drink.","via":""},` +
		`{"number":2,"title":"Shop","address":"https://tea.example.com/","text":"Tea leaves.","via":""}]}]}`
	g := keptGateway()
	g.cfg.exposeMeta = true
	g.payer = nodeOnly("https://chain.example").payer
	reads := 0
	g.payer.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++
		if r.Method != "GET" || r.URL.RequestURI() != "/dendra/jobs/v1/commit/"+job+"__"+miner {
			t.Errorf("unexpected commit read: %s %s", r.Method, r.URL)
		}
		http.NotFound(w, r)
	}))

	ask := &searchAsk{offer: seal.OfferSearch, refuses: g.filter.inBlocklist}
	answer := plainMarks(ask.read(miner, sealed, seal.FormEnvelope), true)
	result := &jobResult{JID: job, Committee: []string{miner}, opened: &openedAnswer{miner: miner, salt: benchSalt, bytes: []byte(sealed)}}
	meta := g.contractMeta(nil, result, true, 128, false, "text-8gb")
	meta.Search, meta.Proof = ask.meta(g, answer), g.proofMeta(result, answer)
	first := httptest.NewRecorder()
	stream := g.liveReplyFor(first, httptest.NewRequest("POST", "/v1/chat/completions", nil), json.RawMessage(`"live"`), 128)
	stream.begin("text-8gb")
	stream.finish(answer, "stop", usage{}, meta)
	stream.close()
	defer g.keeper.drop(stream.kept)

	payload := func(raw string, id int) string {
		t.Helper()
		data, ok := strings.CutPrefix(raw, fmt.Sprintf("id: %d\ndata: ", id))
		if !ok {
			t.Fatalf("missing event %d", id)
		}
		return data
	}
	event := func(raw string, id int) map[string]any {
		t.Helper()
		var doc map[string]any
		if json.Unmarshal([]byte(payload(raw, id)), &doc) != nil {
			t.Fatalf("invalid event %d", id)
		}
		return doc
	}
	head, _, _ := strings.Cut(first.Body.String(), "\n\n")
	value, _ := at(event(head, 1), "dendra", "live", "resume").(string)
	req := httptest.NewRequest("POST", "/v1/chat/resume", strings.NewReader(fmt.Sprintf(`{"resume":%q,"from":3}`, value)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	parts := strings.Split(w.Body.String(), "\n\n")
	if w.Code != 200 || reads != 1 || len(parts) != 5 || payload(parts[3], 6) != "[DONE]" || parts[4] != "" {
		t.Fatalf("resume: HTTP %d, %d commit reads, %d parts", w.Code, reads, len(parts))
	}
	expect(t, "answer", event(parts[0], 3), map[string]string{"choices.0.delta.content": `"See tea.example.com [1]."`})
	expect(t, "finish", event(parts[1], 4), map[string]string{"choices.0.finish_reason": `"stop"`})
	tail := event(parts[2], 5)
	expect(t, "receipt", tail["dendra"], map[string]string{
		"job_id": `"` + job + `"`, "miner_id": `"` + miner + `"`, "proof.state": `"pending"`, "proof.salt": `"` + benchSalt + `"`,
		"search.status": `"searched"`, "search.queries.0.query": `"tea"`,
		"search.sources.0.link": "true", "search.sources.0.address": `"https://en.wikipedia.org/wiki/Tea"`,
		"search.sources.1.link": "false", "search.sources.1.copy": "true", "search.sources.1.address": `"https://tea.example.com/"`,
	})
	encoded, _ := at(tail, "dendra", "proof", "sealed").(string)
	if raw, err := base64.StdEncoding.DecodeString(encoded); err != nil || string(raw) != sealed {
		t.Fatal("the proof lost the original envelope")
	}
}
