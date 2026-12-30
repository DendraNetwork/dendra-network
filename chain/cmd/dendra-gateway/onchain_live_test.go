package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLiveWordsOnChain: the words of an answer from the engine of a real miner to a reader, through a real relay and this
// gateway, on a real chain. It is driven by dendra/onchain-staging/dendra_live_words_disposable_test.sh, which builds the
// programs and starts the chain; without DENDRA_LIVE_WORDS_MINER it is skipped. Only the model is not real: the case
// writes what it says, when.
func TestLiveWordsOnChain(t *testing.T) {
	if os.Getenv("DENDRA_LIVE_WORDS_MINER") == "" {
		t.Skip("no miner: run dendra/onchain-staging/dendra_live_words_disposable_test.sh")
	}
	c := newFirstChain(t)
	const early = "role, accepted, reasoning, writing, "

	t.Run("the words, then the same answer", func(t *testing.T) {
		seen := make(chan bool)
		s := newWordsStage(t, c, "RELAY", "MINER", nil, func(say func(kind, words string)) {
			say("thinking", "a private thought ")
			time.Sleep(2 * time.Second)
			say("response", "One two ")
			<-seen
			say("response", "three four.")
		})
		r := s.ask()
		r.until("words")
		first := time.Since(s.asked)
		if !strings.HasPrefix("One two three four.", r.screen) || s.committed() {
			t.Errorf("%q on the screen while the model writes; a commit is there: %v", r.screen, s.committed())
		}
		close(seen)
		s.ends(r, early+`finish stop, tail live {"matches":true}, done`, "One two three four.")
		t.Logf("first words %s after the question, the end %s after it", first.Round(time.Millisecond), time.Since(s.asked).Round(time.Millisecond))
		s.paid(t)
		if raw := strings.Join(r.raw, "\n"); strings.Contains(raw, "private") {
			t.Errorf("the reader was told the reasoning:\n%s", raw)
		}
	})
	t.Run("an old relay", func(t *testing.T) {
		s := newWordsStage(t, c, "OLD_RELAY", "MINER", nil, sayAll("One two three."))
		s.ends(s.ask(), "role, accepted, finish stop, tail replayed, done", "One two three.")
		s.paid(t)
	})
	t.Run("an old kit", func(t *testing.T) {
		s := newWordsStage(t, c, "RELAY", "OLD_MINER", nil, sayAll("One two three."))
		s.ends(s.ask(), "role, accepted, finish stop, tail replayed, done", "One two three.")
		s.paid(t)
	})
	t.Run("words that are not the answer", func(t *testing.T) {
		s := newWordsStage(t, c, "RELAY", "LIAR", nil, func(say func(kind, words string)) {
			say("response", "One two ")
			time.Sleep(3 * time.Second)
			say("response", "three.")
		})
		r := s.ask()
		r.until("words")
		if !strings.HasPrefix(r.screen, "ONE") {
			t.Fatalf("this miner does not lie: %q", r.screen)
		}
		s.ends(r, `role, accepted, writing, restart differs, finish stop, tail live {"matches":false}, done`, "One two three.")
		s.paid(t) // it did answer: what it answered is what is paid and judged
	})
	t.Run("a miner that stops in the middle", func(t *testing.T) {
		stopped := make(chan bool)
		s := newWordsStage(t, c, "RELAY", "MINER", map[string]string{"DENDRA_TIMEOUT": "12"}, func(say func(kind, words string)) {
			say("response", "One two ")
			<-stopped
		})
		defer close(stopped)
		r := s.ask()
		r.until("words")
		s.miner.Process.Kill()
		got := r.rest()
		if !strings.HasSuffix(got, "writing, error no_committee_response") || r.screen != "One two " && r.screen != "One " {
			t.Errorf("the reply is %s, with %q on the screen", got, r.screen)
		}
		time.Sleep(4 * time.Second)
		if state := observeNode(s.b.g.jobs.(*networkJobs).chain).jobState(s.jid()); state != "open" || len(s.b.files()) != 0 {
			t.Errorf("state %q and files %v, want an open job that nobody pays", state, s.b.files())
		}
	})
	t.Run("a reader who leaves", func(t *testing.T) {
		left := make(chan bool)
		s := newWordsStage(t, c, "RELAY", "MINER", nil, func(say func(kind, words string)) {
			say("response", "One two ")
			<-left
			say("response", "three.")
		})
		r := s.ask()
		r.until("words")
		r.leave()
		close(left)
		s.paid(t)
	})
}

func sayAll(answer string) func(func(kind, words string)) {
	return func(say func(kind, words string)) {
		for _, word := range strings.SplitAfter(answer, " ") {
			say("response", word)
			time.Sleep(500 * time.Millisecond)
		}
	}
}

// wordsStage is one question on the chain, with its own relay, its own miner and its own gateway.
type wordsStage struct {
	*wordsBench
	b     *settleBench
	chain *firstChain
	store string // of the relay
	miner *exec.Cmd
	asked time.Time
}

// program starts one of the programs the script built, and ends it with the case.
func program(t *testing.T, which string, env []string, args ...string) *exec.Cmd {
	t.Helper()
	bin := os.Getenv("DENDRA_LIVE_WORDS_" + which)
	if bin == "" {
		t.Fatalf("DENDRA_LIVE_WORDS_%s is not set", which)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
		cmd.Wait()
		if t.Failed() {
			t.Logf("%s said:\n%s", which, out.String())
		}
	})
	return cmd
}

func newWordsStage(t *testing.T, c *firstChain, relay, miner string, over map[string]string, model func(say func(kind, words string))) *wordsStage {
	t.Helper()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			fmt.Fprint(w, `{"models":[{"name":"bench-work-model:latest"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		stream := strings.Contains(string(body), `"stream":true`)
		answer := ""
		model(func(kind, words string) {
			if kind == "response" {
				answer += words
			}
			if stream {
				fmt.Fprintf(w, "{\"model\":\"bench-work-model\",%q:%q,\"done\":false}\n", kind, words)
				w.(http.Flusher).Flush()
			}
		})
		if stream {
			answer = ""
		}
		fmt.Fprintf(w, "{\"model\":\"bench-work-model\",\"response\":%q,\"done\":true,\"done_reason\":\"stop\",\"prompt_eval_count\":17,\"eval_count\":6,\"eval_duration\":3000000000}\n", answer)
	}))
	t.Cleanup(engine.Close)

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(free.Addr().String())
	free.Close()
	url, store := "http://127.0.0.1:"+port, t.TempDir()
	program(t, relay, []string{"DENDRA_RELAY_HOST=127.0.0.1", "DENDRA_RELAY_STORE=" + store, "DENDRA_RELAY_SIGN=observe",
		"DENDRA_RELAY_REGISTRY=" + c.rest}, port)

	keys, vrf := t.TempDir(), make([]byte, 64)
	rand.Read(vrf)
	for name, secret := range map[string][]byte{".sk": c.sealing.Bytes(), ".vrf": []byte(hex.EncodeToString(vrf))} {
		if err := os.WriteFile(filepath.Join(keys, c.miner+name), secret, 0600); err != nil {
			t.Fatal(err)
		}
	}
	version := filepath.Join(keys, "KIT_VERSION")
	if err := os.WriteFile(version, []byte("9\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &wordsStage{chain: c, store: store}
	s.miner = program(t, miner, []string{"DENDRA_NODE=" + c.node, "DENDRA_CHAIN_ID=" + c.id, "DENDRA_KEYRING_DIR=" + c.keys,
		gasPriceEnv + "=" + c.price, "OLLAMA_ENDPOINT=" + engine.URL, "OLLAMA_MODEL=bench-work-model", "DENDRA_MODEL_ID=bench-work-model",
		"DENDRA_EMBED_MODE=hash", "DENDRA_KIT_VERSION_FILE=" + version}, "-id", c.miner, "-relay", url, "-keydir", keys, "-poll", "0.5")

	settings := map[string]string{"DENDRA_RELAY": url, "DENDRA_TIMEOUT": "60"}
	for k, v := range over {
		settings[k] = v
	}
	s.b = c.gateway(t, t.TempDir(), settings)
	s.b.g.filter = testFilter(t, true) // the content check of the host, without its classifier
	s.wordsBench = &wordsBench{settleBench: s.b, client: http.DefaultClient}
	s.serve(s.b.g.ServeHTTP)
	return s
}

func (s *wordsStage) ask() *reader {
	s.asked = time.Now()
	return s.question(askWords)
}

// ends reads the reply to its end.
func (s *wordsStage) ends(r *reader, want, answer string) {
	s.b.t.Helper()
	if got := r.rest(); got != want || r.screen != answer {
		s.b.t.Errorf("the reply is\n%s with %q on the screen, want\n%s with %q\n%s", got, r.screen, want, answer, s.b.log.String())
	}
}

// jid is the job of the question, found in the relay's store.
func (s *wordsStage) jid() (jid string) {
	filepath.WalkDir(s.store, func(path string, _ os.DirEntry, _ error) error {
		if raw, err := os.ReadFile(path); err == nil && jid == "" {
			jid = regexp.MustCompile(`job[0-9]+x[0-9a-f]+`).FindString(path + " " + string(raw))
		}
		return nil
	})
	return jid
}

func (s *wordsStage) state() string { return s.b.g.jobs.(*networkJobs).chain.jobState(s.jid()) }

func (s *wordsStage) committed() bool {
	return s.b.g.jobs.(*networkJobs).chain.commitAnchored(s.jid() + "__" + s.chain.miner)
}

func (s *wordsStage) paid(t *testing.T) {
	t.Helper()
	s.b.until("the payment", 90*time.Second, func() bool { return s.b.g.settlements.running() == 0 && jobPaid(s.state()) })
	if len(s.b.files()) != 0 {
		t.Errorf("files %v after the payment", s.b.files())
	}
	t.Logf("%s, paid %s after the question", s.state(), time.Since(s.asked).Round(time.Millisecond))
}
