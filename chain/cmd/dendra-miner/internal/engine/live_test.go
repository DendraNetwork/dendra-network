package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
)

// reader keeps what a client would show.
type reader struct {
	shown     string
	withdrawn int
	blank     bool    // blanks alone were shown
	stages    []Stage // without the repetitions
}

func (r *reader) hear(stage Stage, words string) {
	if n := len(r.stages); n == 0 || r.stages[n-1] != stage {
		r.stages = append(r.stages, stage)
	}
	if stage == Withdrawn {
		if r.shown != "" {
			r.withdrawn++
		}
		r.shown = ""
	}
	r.shown += words
	r.blank = r.blank || r.shown != "" && strings.TrimSpace(r.shown) == ""
}

// expected is the answer of a generation: finalAnswer, and the refusal of Engine.reason when strict.
func expected(raw string, strict bool) (string, error) {
	answer, err := finalAnswer(raw)
	if err == nil && strict && strings.Contains(answer, endThink) {
		return "", errReasoning
	}
	return answer, err
}

// tellAll tells raw, cut every size bytes or at the character after.
func tellAll(raw string, size int, strict bool) (before, after reader) {
	words := newTeller(before.hear, strict)
	part := ""
	for _, c := range raw {
		if part += string(c); len(part) >= size {
			words.write(part)
			part = ""
		}
	}
	words.write(part)
	after = before
	words.tell = after.hear
	words.end(expected(raw, strict))
	return before, after
}

func checkTold(t *testing.T, raw string, size int, strict bool) {
	t.Helper()
	answer, err := expected(raw, strict)
	before, after := tellAll(raw, size, strict)
	if before.blank {
		t.Errorf("%q cut at %d: blanks alone are told while the engine writes", raw, size)
	}
	switch {
	case err != nil:
		if after.shown != "" {
			t.Errorf("%q cut at %d: a refused answer leaves %q", raw, size, after.shown)
		}
	case after.shown != answer || after.withdrawn != 0:
		t.Errorf("%q cut at %d: %q shown, %d withdrawn; the answer is %q", raw, size, after.shown, after.withdrawn, answer)
	case strings.TrimSpace(answer) != "" && len(strings.TrimSpace(answer))-len(before.shown) > len(analysis):
		t.Errorf("%q cut at %d: %d bytes of the answer wait for the end", raw, size, len(answer)-len(before.shown))
	}
}

// The words told are the final answer, byte for byte, whatever the markers and wherever the engine cuts the text.
func TestTheWordsToldAreTheFinalAnswer(t *testing.T) {
	const toFinal = "<|end|><|start|>assistant<|channel|>final<|message|>"
	for _, raw := range []string{
		"Three.", "  plain text  ", "\n\n", "", "ßtß, 日本 \U0001F600 <b>bold</b>",
		"<think>private</think>Three.", " \n<think>private</think>\n\nThree.", "<think>private", "<think>a</think>b</think>c", "<think></think>",
		"private</think>42", "Use </think> to close", "a < b, </thin, </b>, a </", "<thin air", "<", "<thinking aloud", "Two <think> tags",
		"<|channel|>analysis<|message|>private" + toFinal + "Three.<|return|>",
		"<|channel|>analysis<|message|>Discuss <|channel|>final<|message|> here." + toFinal + "ready<|return|>",
		"<|channel|>analysis<|message|>private", "<|channel|>analysis<|message|>private<|end|><|start|>assistant",
		"<|channel|>final<|message|>Three.<|return|>", "\t<|channel|>final<|message|>    code\n\n<|return|>", "<|channel|>final<|message|>a<|return|>b",
		"<|channel|>final<|message|>a<|return|><|return|>", "<|channel|>final<|message|>a<|ret", "<|channel|>final<|message|>",
		"<|channel|>commentary<|message|>x", "Write <|channel|> here", "Three.<|return|>", "<|channel|>",
	} {
		for size := 1; size <= len(raw)+1; size++ {
			checkTold(t, raw, size, true)
			checkTold(t, raw, size, false)
		}
	}
}

func FuzzTheWordsTold(f *testing.F) {
	marks := []string{startThink, endThink, channel, analysis, final, thenFinal, endFinal, "<", "</", "<|", "a", " ", "\n", "ß", "word "}
	f.Add([]byte{0, 10, 1, 14}, byte(1), true)
	f.Add([]byte{3, 10, 5, 14, 6}, byte(3), false)
	f.Fuzz(func(t *testing.T, picks []byte, size byte, strict bool) {
		raw := ""
		for _, p := range picks {
			raw += marks[int(p)%len(marks)]
		}
		checkTold(t, raw, int(size)+1, strict)
	})
}

// scriptedEngine answers a reasoning request with think and any other with direct, both streamed when they are asked so.
func scriptedEngine(t *testing.T, think, direct http.HandlerFunc) (*Engine, *[]engineRequest) {
	t.Helper()
	hwsend.ResetSpeeds()
	t.Cleanup(hwsend.ResetSpeeds)
	t.Setenv(hwsend.SpeedFileEnv, filepath.Join(t.TempDir(), "speed.json"))
	var seen []engineRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req engineRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen = append(seen, req)
		if req.Think {
			think(w, r)
			return
		}
		direct(w, r)
	}))
	t.Cleanup(srv.Close)
	return &Engine{Name: "ollama", Endpoint: srv.URL, Model: "m", NumCtx: 4096}, &seen
}

// The first words are told while the engine still writes the rest.
func TestWordsAreToldBeforeTheAnswerEnds(t *testing.T) {
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	for name, reasoned := range map[string]bool{"reasoned": true, "direct": false} {
		t.Run(name, func(t *testing.T) {
			told := make(chan struct{})
			write := func(w http.ResponseWriter, _ *http.Request) {
				chunk(w, "thinking", "private ", 2) // some models reason even when they are asked not to
				chunk(w, "response", "one ", 1)
				select {
				case <-told:
				case <-time.After(5 * time.Second):
					t.Error("the first word waited for the end")
				}
				chunk(w, "response", "two", 1)
				end(w, "stop")
			}
			e, seen := scriptedEngine(t, write, write)
			if !reasoned {
				e, seen = scriptedEngine(t, refuse, write)
			}
			var r reader
			got, in, _, err := e.AnswerLive("q", 100, 10*time.Second, func(stage Stage, words string) {
				if words != "" && r.shown == "" {
					close(told)
				}
				r.hear(stage, words)
			})
			if got != "one two" || err != nil || in != 17 || r.shown != got || r.withdrawn != 0 {
				t.Fatalf("answer %q, %d in, %v; told %q, %d withdrawn", got, in, err, r.shown, r.withdrawn)
			}
			want := []Stage{Reasoning, Writing}
			if !reasoned {
				want = []Stage{Withdrawn, Writing, Reasoning, Writing}
			}
			if !reflect.DeepEqual(r.stages, want) || strings.Contains(fmt.Sprint(r.stages, r.shown), "private") {
				t.Fatalf("stages %v, want %v", r.stages, want)
			}
			tokens := 100 // what the client paid for
			if reasoned {
				tokens += reasoningTokens
			}
			if last := (*seen)[len(*seen)-1]; !last.Stream || last.Think != reasoned || last.Options.NumPredict != tokens {
				t.Fatalf("requests %+v, want the last one bounded to %d tokens", *seen, tokens)
			}
		})
	}
}

// A reasoning that fails after its first words withdraws them, and the answer is the one of a job nobody listens to.
func TestWordsAreWithdrawnWhenTheReasoningFails(t *testing.T) {
	think := func(w http.ResponseWriter, _ *http.Request) {
		chunk(w, "response", "private ", 3)
		chunk(w, "response", "</think>42", 1)
		end(w, "stop")
	}
	direct := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"model":"m","response":"forty","done":false}`)
		fmt.Fprintln(w, `{"model":"m","response":"-two","done":true,"prompt_eval_count":9,"eval_count":3,"eval_duration":1000}`)
	}
	e, _ := scriptedEngine(t, think, direct)
	var r reader
	got, in, out, err := e.AnswerLive("q", 64, 5*time.Second, r.hear)
	if got != "forty-two" || in != 9 || out != 3 || err != nil {
		t.Fatalf("answer %q, %d in, %d out, %v", got, in, out, err)
	}
	if r.shown != got || r.withdrawn != 1 || !reflect.DeepEqual(r.stages, []Stage{Writing, Withdrawn, Writing}) {
		t.Fatalf("told %q, %d withdrawn, stages %v", r.shown, r.withdrawn, r.stages)
	}
	quiet, _ := scriptedEngine(t, think, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"model":"m","response":"forty-two","done":true,"prompt_eval_count":9,"eval_count":3,"eval_duration":1000}`)
	})
	got2, in2, out2, err2 := quiet.Answer("q", 64, 5*time.Second)
	if got2 != got || in2 != in || out2 != out || err2 != nil {
		t.Fatalf("without a reader: %q, %d in, %d out, %v", got2, in2, out2, err2)
	}
}

// A streamed answer that the engine does not finish is no answer.
func TestACutStreamIsNoAnswer(t *testing.T) {
	for name, body := range map[string]string{
		"cut":     `{"response":"half","done":false}`,
		"error":   `{"response":"half","done":false}` + "\n" + `{"error":"out of memory"}`,
		"done":    `{"response":"half","done":true,"error":"out of memory","prompt_eval_count":1,"eval_count":1}`,
		"number":  `{"response":7,"done":true}`,
		"blank":   `{"response":"  ","done":true,"prompt_eval_count":1,"eval_count":1}`,
		"refused": "",
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := scriptedEngine(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) },
				func(w http.ResponseWriter, _ *http.Request) {
					if body == "" {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					fmt.Fprintln(w, body)
				})
			var r reader
			if got, _, _, err := e.AnswerLive("q", 64, 5*time.Second, r.hear); err == nil || got != "" || r.shown != "" {
				t.Fatalf("answer %q, %v, shown %q", got, err, r.shown)
			}
		})
	}
	e, _ := scriptedEngine(t, nil, nil)
	e.Name = "mock"
	var r reader
	if got, _, _, err := e.AnswerLive("q", 64, 0, r.hear); err != nil || r.shown != got || got == "" {
		t.Fatalf("the mock answered %q, %v, and told %q", got, err, r.shown)
	}
}

// An engine that goes quiet in the middle of an answer holds the miner for the time of the job, and no longer.
func TestAQuietEngineEndsWithItsBound(t *testing.T) {
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	quiet := func(w http.ResponseWriter, r *http.Request) {
		chunk(w, "response", "one ", 1)
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	}
	e, _ := scriptedEngine(t, refuse, quiet)
	var r reader
	started := time.Now()
	got, _, _, err := e.AnswerLive("q", 64, 500*time.Millisecond, r.hear)
	if took := time.Since(started); err == nil || got != "" || r.shown != "" || took > 5*time.Second {
		t.Fatalf("answer %q, %v, shown %q after %s, want none after half a second", got, err, r.shown, took)
	}
}
