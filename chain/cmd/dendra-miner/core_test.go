package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

func TestEncryptedJob(t *testing.T) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := sessionKey(client.Bytes(), sk.PublicKey().Bytes(), "test-job")
	if err != nil {
		t.Fatal(err)
	}
	a, err := gcm(k)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	prompt := "A local test question."
	ct := a.Seal(nil, nonce, []byte(prompt), []byte("test-job"))
	req := object{"client_eph_pk": hex.EncodeToString(client.PublicKey().Bytes()), "nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(ct), "max_out": json.Number("1")}
	m := miner{id: "dm1test", sk: sk.Bytes(), engine: engine{Name: "mock", EmbedMode: "hash"}}
	weights := strings.Repeat("4f", 32)
	body, commit, pc, ah, err := m.handle("test-job", req, weights)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := hex.DecodeString(text(body["nonce"]))
	cipher, _ := hex.DecodeString(text(body["ct"]))
	clear, err := a.Open(nil, n, cipher, []byte("test-job"))
	if err != nil {
		t.Fatal(err)
	}
	if commit != featureEmbed(string(clear)) {
		t.Fatal("answer and commitment differ")
	}
	salt := digest(append(append(sk.Bytes(), []byte("dendra-prompt-commit-v1")...), []byte("test-job")...))
	if pc != digest([]byte(salt+"|"+prompt)) {
		t.Fatal("prompt commitment differs")
	}
	// F15: the answer hash binds the sealed bytes to the job, the miner, the weights and the salt.
	if ah != specAnswerHash("test-job", "dm1test", weights, salt, clear) {
		t.Fatal("answer hash differs from the sealed answer")
	}
	if _, _, _, _, err := m.handle("wrong-job", req, weights); err == nil {
		t.Fatal("accepted wrong associated data")
	}
}

func TestKeyEnvelope(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.sk")
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	sealed, err := sealSecret(raw, "local test passphrase", "dendra-sk")
	if err != nil {
		t.Fatal(err)
	}
	if err := privateWrite(path, sealed); err != nil {
		t.Fatal(err)
	}
	got, err := loadSecret(path, "local test passphrase", "dendra-sk")
	if err != nil || !reflect.DeepEqual(raw, got) {
		t.Fatal("envelope round trip", err)
	}
	for _, pair := range [][2]string{{"wrong", "dendra-sk"}, {"local test passphrase", "dendra-vrf"}, {"", "dendra-sk"}} {
		if _, err := loadSecret(path, pair[0], pair[1]); err == nil {
			t.Fatal("opened invalid envelope")
		}
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSecret(path, "local test passphrase", "dendra-sk"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), envelopeMagic) {
		t.Fatal("legacy key not sealed")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("key mode", err)
	}
}

func TestJournalRestart(t *testing.T) {
	m := miner{dir: t.TempDir()}
	e := object{"commit": "-1,2,3", "pcommit": "prompt-hash", "model_id": "old-model", "weights_hash": "old-weights", "ts": 123}
	d := object{"job__miner": e}
	if err := m.writeJournal(d); err != nil {
		t.Fatal(err)
	}
	restarted := miner{dir: m.dir, model: "new-model"}
	got, err := restarted.journal()
	if err != nil {
		t.Fatal(err)
	}
	entry := obj(got["job__miner"])
	if text(entry["commit"]) != "-1,2,3" || !reflect.DeepEqual(journalFlags(entry), []string{"--model-id", "old-model", "--weights-hash", "old-weights"}) {
		t.Fatal("journal changed across restart")
	}
	if err := os.WriteFile(filepath.Join(m.dir, journalName), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.journal(); err == nil {
		t.Fatal("corrupt journal read as empty")
	}
	if err := os.WriteFile(filepath.Join(m.dir, journalName), []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.journal(); err == nil {
		t.Fatal("null journal read as empty")
	}
}

func TestTransactionReaders(t *testing.T) {
	h := strings.Repeat("ab", 32)
	for _, bad := range []string{"{}", "[]", "null", `{"txhash":"bad","code":0}`, `{"txhash":"` + h + `","code":null}`, `{"txhash":"` + h + `","code":false}`, `{"txhash":"` + h + `","code":4294967296}`} {
		if _, _, ok := transaction(bad); ok {
			t.Fatalf("accepted %s", bad)
		}
	}
	if _, code, ok := transaction(`{"txhash":"` + h + `"}`); !ok || code != 0 {
		t.Fatal("omitted proto3 code")
	}
}

func TestAvailabilityWindows(t *testing.T) {
	for _, tc := range []struct {
		h, dl  uint64
		dk, hk bool
		want   string
	}{{42, 0, true, true, "open"}, {42, 42, true, true, "open"}, {43, 42, true, true, "closed"}, {100, 0, true, true, "stale"}, {42, 0, false, true, "unknown"}, {42, 0, true, false, "unknown"}} {
		got, next := availabilityWindow(0, 100, tc.dl, tc.h, tc.dk, tc.hk)
		if got != tc.want || next == nil || *next != 100 {
			t.Fatalf("window %+v: %s", tc, got)
		}
	}
}

func TestEngineCapsAndTokenFallback(t *testing.T) {
	var got object
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d object
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&d); err != nil {
			t.Error(err)
		}
		got = d
		_, _ = w.Write([]byte(`{"response":"  answer  "}`))
	}))
	defer server.Close()
	e := engine{Name: "ollama", Endpoint: server.URL, Model: "test"}
	for _, tc := range []struct{ limit, want int }{{1, 64}, {100000, 8192}, {0, 2048}} {
		answer, in, out, err := e.Generate("test", tc.limit, 0)
		if err != nil || answer != "  answer  " || in != 1 || out != 2 {
			t.Fatal(answer, in, out, err)
		}
		n, _ := pythonInt(obj(got["options"])["num_predict"])
		if n != tc.want {
			t.Fatal("cap", n, tc.want)
		}
	}
}

func TestEmbeddingSplitAndQuantize(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d object
		_ = json.NewDecoder(r.Body).Decode(&d)
		calls++
		if len([]rune(text(d["prompt"]))) > 6 {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":"maximum context length"}`))
			return
		}
		_, _ = w.Write([]byte(`{"embedding":[-0.25,0.125,0.5]}`))
	}))
	defer server.Close()
	e := engine{Endpoint: server.URL, EmbedMode: "backend", EmbedModel: "test"}
	got, err := e.Embedding("alpha beta gamma")
	if err != nil || got != "-250000,125000,500000" || calls < 3 {
		t.Fatal(got, calls, err)
	}
	q, err := quantize([]float64{0.0000005, 0.0000015, -2, 2})
	if err != nil || q != "0,2,-1048576,1048576" {
		t.Fatal(q, err)
	}
}

func TestNewestAndDrain(t *testing.T) {
	if featureEmbed("A\u0130B") != featureEmbed("ai b") {
		t.Fatal("Python lowercase expansion lost")
	}
	keys := []any{"old__m", "job1800000000001__m", "new__m", "job1800000000002__m", "other__x", "__m"}
	want := []string{"job1800000000002__m", "job1800000000001__m", "new__m", "old__m"}
	if got := newest(keys, "__m"); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	m := miner{dir: t.TempDir()}
	if m.drain() {
		t.Fatal("drain invented")
	}
	if err := os.Symlink("absent", filepath.Join(m.dir, "drain")); err != nil {
		t.Fatal(err)
	}
	if !m.drain() {
		t.Fatal("dangling drain ignored")
	}
}

// The gateway gives a site question a time and eight random digits. Its age counts like the age of any other job.
func TestSiteQuestionsHaveAnAge(t *testing.T) {
	site := func(at time.Time) string { return "job" + strconv.FormatInt(at.UnixMilli(), 10) + "x0123abcd" }
	now := time.Now()
	fakeCLI(t, "exit 1")
	keys := []any{"opaque__m", "job" + strconv.FormatInt(now.Add(-time.Minute).UnixMilli(), 10) + "__m", site(now.Add(-time.Hour)) + "__m", site(now) + "__m"}
	if got := newest(keys, "__m"); !reflect.DeepEqual(got, []string{text(keys[3]), text(keys[1]), text(keys[2]), text(keys[0])}) {
		t.Errorf("the site's questions are not taken by age: %v", got)
	}
	m := miner{id: "m", dir: t.TempDir()}
	if !m.stale(site(now.Add(-20 * time.Minute))) {
		t.Error("a site question 20 minutes old is still served")
	}
	if m.stale(site(now.Add(-time.Minute))) {
		t.Error("a site question one minute old is dropped")
	}
	// An entry of an earlier kit has no time: the job gives it.
	key := site(now.Add(-8*24*time.Hour)) + "__m"
	entry := object{"commit": "x"}
	journal, fails := object{key: entry}, object{}
	if gone, err := m.expireDelivery(key, entry, journal, fails, now); err != nil || !gone || len(journal) != 0 {
		t.Errorf("a pending answer eight days old is kept: %v, %v, %v", gone, err, journal)
	}
}

func fakeCLI(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestProofFlags(t *testing.T) {
	fakeCLI(t, "printf 'Usage:\\n  dendrad tx jobs prove-availability [flags]\\n\\nFlags:\\n      --kit-version uint\\n'")
	kit := uint64(17)
	m := miner{epochApplied: true, kit: &kit}
	if got := m.proofFlags(); !reflect.DeepEqual(got, []string{"--kit-version", "17"}) {
		t.Fatal(got)
	}
	m.epochApplied = false
	if got := m.proofFlags(); len(got) != 0 {
		t.Fatal("epoch 14 carried kit flag")
	}
}

func TestKeyringResolution(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "passphrase")
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", file)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	t.Setenv("DENDRA_KEYRING_BACKEND", "file")
	if err := os.Mkdir(filepath.Join(dir, "keyring-test"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keyring-test", "entry.info"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "keyring-file"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keyring-file", "unrelated"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, _, err := resolveKeyring(dir); err != nil || got != "test" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "line one\nline two", strings.Repeat("x", 4097), string([]byte{0xff})} {
		if err := os.WriteFile(file, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := resolveKeyring(dir); err == nil {
			t.Fatal("accepted invalid passphrase file")
		}
	}
}

func TestStructuredQueryStreamsAndNodeFlags(t *testing.T) {
	fakeCLI(t, `printf 'warning: field result_commit is misleading\n' >&2
case "$*" in
  *'--node tcp://127.0.0.1:1 -- jobs') printf '{"module_versions":[{"name":"jobs","version":"2"}]}' ;;
  *'--node tcp://127.0.0.1:1 -- job') printf '{"commit":{"result_commit":"exact"}}' ;;
  *) exit 1 ;;
esac`)
	c := chain{chaincli.Chain{Node: "tcp://127.0.0.1:1"}}
	if !c.matches("job", "exact") || c.matches("job", "misleading") {
		t.Fatal("query mixed streams or matched text")
	}
	d, err := c.read("query", "upgrade", "module-versions", "--output", "json", "--", "jobs")
	if err != nil || d["module_versions"] == nil {
		t.Fatal("node flag after terminator", err)
	}
}

func TestChainClockSurvivesFailedRead(t *testing.T) {
	fakeCLI(t, "exit 1")
	// The retained block measurement advances from its own monotonic sample,
	// even when a later status query fails.
	now := time.Now()
	m := miner{blockTime: now.Add(-700 * time.Second), blockMeasuredAt: now.Add(-200 * time.Second), blockReadAt: now.Add(-31 * time.Second)}
	jid := "job" + strconv.FormatInt(now.Add(-1200*time.Second).UnixMilli(), 10)
	if !m.stale(jid) {
		t.Fatal("failed read reset the retained clock's elapsed time")
	}
}

func TestListingRejectsInvalidQueue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"req":"wrong shape","res":[]}`)) }))
	defer server.Close()
	m := miner{id: "miner", relay: server.URL}
	if got := m.listing(); got != nil {
		t.Fatal("unread queue became a successful read")
	}
}
