package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// readingEngine loads a model, then reads each prompt at the next of the speeds, in tokens a second. refuses makes the load fail.
func readingEngine(t *testing.T, model string, tokens int, refuses bool, rates ...float64) *Engine {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ask struct{ Prompt string }
		if err := json.NewDecoder(r.Body).Decode(&ask); err != nil {
			t.Error(err)
		}
		if ask.Prompt == "" { // the load
			if refuses {
				w.WriteHeader(http.StatusInternalServerError)
			}
			fmt.Fprintln(w, `{"model":"m","response":"","done":true,"done_reason":"load"}`)
			return
		}
		rate := rates[0]
		if len(rates) > 1 {
			rates = rates[1:]
		}
		fmt.Fprintf(w, `{"model":"m","response":"Yes.","done":true,"done_reason":"stop","prompt_eval_count":%d,"prompt_eval_duration":%d,"eval_count":2,"eval_duration":20000000}`+"\n",
			tokens, int64(float64(tokens)/rate*float64(time.Second)))
	}))
	t.Cleanup(s.Close)
	return &Engine{Name: "ollama", Endpoint: s.URL, Model: model, NumCtx: 4096}
}

func (e *Engine) read(t *testing.T) float64 {
	t.Helper()
	if _, _, _, err := e.AnswerLive("a question", 100, 0, nil); err != nil {
		t.Fatal(err)
	}
	return e.ReadingSpeed(time.Now())
}

func near(got, want float64) bool { return got > want*0.99 && got < want*1.01 }

// An engine that has just loaded its model can read the first prompt hundreds of times slower than the next ones. That is not
// the speed of the machine: counted, it kept the search from every question of the next hours.
func TestTheFirstPromptAfterALoadIsNotTheSpeed(t *testing.T) {
	e := readingEngine(t, "m", 90, false, 1, 450, 400, 2)
	if !e.Load() {
		t.Fatal("not loaded")
	}
	if got := e.read(t); got != 0 {
		t.Errorf("after the first prompt the machine reads %.1f tokens a second, and nothing is known of it yet", got)
	}
	if got := e.read(t); !near(got, 450) {
		t.Errorf("after the second prompt: %.1f tokens a second, want 450", got)
	}
	if got := e.read(t); !near(got, 400) { // one load leaves one reading out, and the slowest of the others counts
		t.Errorf("after the third prompt: %.1f tokens a second, want 400", got)
	}
	if !e.Load() {
		t.Fatal("not loaded again")
	}
	if got := e.read(t); !near(got, 400) {
		t.Errorf("a second load: %.1f tokens a second, want 400", got)
	}
}

// A first prompt too short to be a measure has paid for the start all the same: the next one is measured.
func TestAShortFirstPromptPaysForTheStart(t *testing.T) {
	e := readingEngine(t, "m", readingLeast-1, false, 1)
	if !e.Load() {
		t.Fatal("not loaded")
	}
	if got := e.read(t); got != 0 {
		t.Fatalf("%d tokens were a measure: %.1f", readingLeast-1, got)
	}
	e.noteReading(90, 200*time.Millisecond, time.Now())
	if got := e.ReadingSpeed(time.Now()); !near(got, 450) {
		t.Errorf("the prompt after it: %.1f tokens a second, want 450", got)
	}
}

// Only a load that worked, and only of this model, leaves a reading out.
func TestALoadOfAnotherModelChangesNothing(t *testing.T) {
	refused := readingEngine(t, "m", 90, true, 300)
	if refused.Load() {
		t.Fatal("an error 500 was a load")
	}
	if got := refused.read(t); !near(got, 300) {
		t.Errorf("after a load that failed: %.1f tokens a second, want 300", got)
	}
	e := readingEngine(t, "m", 90, false, 300)
	other := *e
	other.Model = "another"
	if !other.Load() {
		t.Fatal("not loaded")
	}
	if got := e.read(t); !near(got, 300) {
		t.Errorf("after the load of another model: %.1f tokens a second, want 300", got)
	}
}
