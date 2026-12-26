package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Stage is what the model is doing with a question.
type Stage int

const (
	Reasoning Stage = iota + 1 // it reasons: the text of the reasoning is told to nobody
	Writing                    // it writes its answer; the words told with this stage are the next ones
	Withdrawn                  // the words told so far are not the answer: the reader forgets them
)

// Tell hears each stage of an answer. It returns at once: the generation waits for it.
type Tell func(stage Stage, words string)

// teller tells the words of an answer while the engine writes them, and never one that finalAnswer removes: it reads the
// same markers and holds back a text that can still become one. A nil teller hears nothing.
type teller struct {
	tell   Tell
	strict bool // the answer is refused when it holds </think> (Engine.reason)
	state  int
	until  string // the marker that ends the hidden text
	held   string // read and not told
	told   strings.Builder
}

const (
	opening = iota // a marker may still come before the first word
	hidden         // the reasoning
	plain          // the answer
	framed         // the answer of the final channel, which a last marker may close
	refused        // nothing more is told
)

func newTeller(tell Tell, strict bool) *teller {
	if tell == nil {
		return nil
	}
	return &teller{tell: tell, strict: strict}
}

func (t *teller) reasoning() {
	if t != nil {
		t.tell(Reasoning, "")
	}
}

// write reads the next text of the engine.
func (t *teller) write(text string) {
	if t == nil || t.state == refused {
		return
	}
	t.held += text
	if t.state == opening && !t.opened() {
		return
	}
	if t.state == hidden {
		_, rest, closed := strings.Cut(t.held, t.until)
		if !closed {
			t.held = t.held[max(0, len(t.held)-len(t.until)):]
			t.reasoning()
			return
		}
		t.held, t.state = rest, plain
		if t.until == thenFinal {
			t.state = framed
		}
	}
	if t.strict && strings.Contains(t.held, endThink) {
		t.state, t.held = refused, ""
		return
	}
	words := t.held[:len(t.held)-t.undecided()]
	if t.told.Len() == 0 && strings.TrimSpace(words) == "" {
		return // blanks alone are no answer
	}
	t.held = t.held[len(words):]
	t.say(words)
}

// opened reads the first marker, once there is enough text to know which one it is, if any.
func (t *teller) opened() bool {
	leading := strings.TrimLeft(t.held, blanks)
	for _, marker := range []string{startThink, analysis, final} {
		if len(leading) < len(marker) && strings.HasPrefix(marker, leading) {
			return false
		}
	}
	switch {
	case strings.HasPrefix(leading, startThink):
		t.state, t.until = hidden, endThink
	case strings.HasPrefix(leading, analysis):
		t.state, t.until = hidden, thenFinal
	case strings.HasPrefix(leading, final):
		t.state, t.held = framed, leading[len(final):]
	default:
		t.state = plain
	}
	return true
}

// undecided is the length of the tail that can still become a marker.
func (t *teller) undecided() int {
	n := 0
	if t.strict {
		n = overlap(t.held, endThink)
	}
	if t.state == framed {
		n = max(n, overlap(t.held, endFinal))
	}
	return n
}

// overlap is the length of the longest end of text that begins marker.
func overlap(text, marker string) int {
	for n := min(len(text), len(marker)); n > 0; n-- {
		if strings.HasSuffix(text, marker[:n]) {
			return n
		}
	}
	return 0
}

func (t *teller) say(words string) {
	if words != "" {
		t.told.WriteString(words)
		t.tell(Writing, words)
	}
}

// end tells the rest of the answer. Without one, or when the words told do not begin it, they are withdrawn.
func (t *teller) end(answer string, err error) {
	if t == nil {
		return
	}
	rest, begun := strings.CutPrefix(answer, t.told.String())
	if err != nil || !begun {
		t.tell(Withdrawn, "")
		t.told.Reset()
		rest = answer
	}
	if err == nil {
		t.say(rest)
	}
}

// direct is Generate for a job, told while the engine writes.
func (e *Engine) direct(prompt string, limit int, bound time.Duration, tell Tell) (string, int, int, error) {
	if tell == nil {
		return e.Generate(prompt, limit, bound)
	}
	tell(Writing, "")
	words := newTeller(tell, false)
	answer, inTok, outTok, err := e.generate(prompt, limit, bound, words.stream)
	words.end(answer, err)
	return answer, inTok, outTok, err
}

// stream sends a request of GenerationRequest as a streamed one, and gives back the object the engine would have answered
// without the stream: the same text and the same counts.
func (t *teller) stream(_, url string, body []byte, _ map[string]string, bound time.Duration) ([]byte, int, error) {
	ask, err := wire.Parse(body)
	if err != nil {
		return nil, 0, err
	}
	ask["stream"] = true
	if body, err = json.Marshal(ask); err != nil {
		return nil, 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	resp, err := openStream(ctx, url, body)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var whole strings.Builder
	stream := json.NewDecoder(io.LimitReader(resp.Body, wire.MaxHTTPBody))
	stream.UseNumber()
	for {
		var chunk wire.Object
		if err := stream.Decode(&chunk); err != nil {
			return nil, 0, err
		}
		if chunk["thinking"] != nil && chunk["thinking"] != "" {
			t.reasoning()
		}
		text, ok := chunk["response"].(string)
		if _, present := chunk["response"]; chunk["error"] != nil || present && !ok {
			return nil, 0, errors.New("inference engine refused")
		}
		whole.WriteString(text)
		t.write(text)
		if chunk["done"] == true {
			chunk["response"] = whole.String()
			out, err := json.Marshal(chunk)
			return out, http.StatusOK, err
		}
	}
}
