package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Bench of what a link that proves an answer relies on (sites/app/share-link.js): the prompt that the gateway makes of the
// messages, as the miner opens it, and the form of the two names that find its commit. The page computes the same prompt
// from the messages of the link and compares it with prompt_commit. This test writes the cases that the page's bench reads
// (dendra/onchain-staging/dendra_share_link_test.mjs), and dendra-miner/link_prompts_test.go reads them on the miner's side.

const linkPrompts = "testdata/link_prompts.json"

// The forms that share-link.js accepts. A name of another form would make every link damaged.
const (
	linkJobForm   = `^job[0-9]{13}x[0-9a-f]{8}$`
	linkMinerForm = `^dm1[02-9ac-hj-np-z]{22}$`
)

type linkMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type linkCase struct {
	Name         string        `json:"name"`
	Messages     []linkMessage `json:"messages"`
	Prompt       string        `json:"prompt"`
	Salt         string        `json:"salt"`
	PromptCommit string        `json:"prompt_commit"`
}

// deposits stands before the relay of the bench and keeps the last request that the gateway sealed for the miner.
type deposits struct {
	relay *wordsRelay
	mu    sync.Mutex
	last  []byte
}

func (d *deposits) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/req/") {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.last = body
		d.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	d.relay.ServeHTTP(w, r)
}

// opened is the prompt of the last request, opened as the miner opens it (dendra-miner/crypto.go::miner.handle).
func (d *deposits) opened(t *testing.T) string {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	var doc map[string]any
	if err := json.Unmarshal(d.last, &doc); err != nil {
		t.Fatalf("the gateway sealed nothing for the miner: %v", err)
	}
	field := func(name string) []byte {
		raw, err := hex.DecodeString(strField(doc, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return raw
	}
	from, err := ecdh.X25519().NewPublicKey(field("client_eph_pk"))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := d.relay.key.ECDH(from)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := seal.AESGCM(seal.HKDFSHA256Key(shared, []byte(d.relay.jid)))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := aead.Open(nil, field("nonce"), field("ct"), []byte(d.relay.jid))
	if err != nil {
		t.Fatal(err)
	}
	return string(prompt)
}

func TestThePromptsThatTheLinkPageChecks(t *testing.T) {
	jobForm, minerForm := regexp.MustCompile(linkJobForm), regexp.MustCompile(linkMinerForm)
	b := newWordsBench(t, nil, func(s *scribe) { s.seal("yes", seal.FormText, false) })
	front := &deposits{relay: b.relay}
	server := httptest.NewServer(front)
	t.Cleanup(server.Close)
	b.g.jobs.(*networkJobs).relay.base = server.URL

	hashed := func(text string) string { sum := sha256.Sum256([]byte(text)); return hex.EncodeToString(sum[:]) }
	var cases []linkCase
	for n, c := range []struct {
		name     string
		messages []linkMessage
	}{
		{"one question", []linkMessage{{"user", "How does a rainbow form?"}}},
		{"a conversation", []linkMessage{{"user", "What is the capital of Australia?"}, {"assistant", "Canberra."}, {"user", "And its population?"}}},
		{"instructions first", []linkMessage{{"system", "Answer in one word."}, {"user", "Is the sea salted?"}}},
		{"four alphabets", []linkMessage{{"user", "\u017b\u00f3\u0142\u0107 \u0419t\u0439"}, {"assistant", "\u05e9\u05dc\u05d5\u05dd \u0645\u0631\u062d\u0628\u0627 \u200f1"},
			{"user", "\u6f22\u5b57 \u3053\u3093 \U0001F469\u200d\U0001F680 e\u0301"}}},
		{"line ends", []linkMessage{{"user", "one\n\ntwo\r\n\tthree  "}}},
		{"words that look like other turns", []linkMessage{{"user", "a\nAssistant: b\nUser: c"}}},
		{"an empty message", []linkMessage{{"user", "one"}, {"assistant", ""}, {"user", "two"}}},
		{"signs that JSON may escape", []linkMessage{{"user", "\ufeff<b>&amp;</b> \"\\\" / \u2028\u2029 \x00\x01\x7f"}}},
	} {
		body, err := json.Marshal(map[string]any{"model": "auto", "messages": c.messages})
		if err != nil {
			t.Fatal(err)
		}
		r := b.stream("/v1/chat/completions", string(body), map[string]string{"X-Dendra-Trial": takeToken(t, b.g, benchClient)})
		for range r.lines {
		}
		if r.code != http.StatusOK {
			t.Fatalf("%s: the gateway answers %d", c.name, r.code)
		}
		if !jobForm.MatchString(b.relay.jid) {
			t.Errorf("%s: the gateway opens job %q, which no link accepts", c.name, b.relay.jid)
		}
		prompt := front.opened(t)
		commit := hashed(benchSalt + "|" + prompt)
		if n%2 == 1 { // the form for a juror that reads the hash of the answer too
			commit += ":" + hashed("the answer of "+c.name)
		}
		cases = append(cases, linkCase{Name: c.name, Messages: c.messages, Prompt: prompt, Salt: benchSalt, PromptCommit: commit})
	}
	for _, account := range [][]byte{{1}, bytes.Repeat([]byte{7}, 20), bytes.Repeat([]byte{0xfe}, 32)} {
		if id, err := jobstypes.DeriveMinerID(account); err != nil || !minerForm.MatchString(id) {
			t.Errorf("the chain names a miner %q, which no link accepts (%v)", id, err)
		}
	}

	got, err := json.MarshalIndent(map[string]any{"job": linkJobForm, "miner": linkMinerForm, "cases": cases}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	got = plainASCII(got)
	if path := os.Getenv("DENDRA_TEST_LINK_PROMPTS"); path != "" {
		if err := os.WriteFile(path, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(linkPrompts)
	if err != nil || strings.TrimSpace(string(want)) != string(got) {
		t.Errorf("%s is not what the gateway writes (%v). DENDRA_TEST_LINK_PROMPTS=<file> writes it", linkPrompts, err)
	}
}
