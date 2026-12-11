package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
)

type engineRequest struct {
	Stream, Think bool
	Shift         *bool
	Options       struct {
		NumPredict int `json:"num_predict"`
		NumCtx     int `json:"num_ctx"`
	}
}

// answerEngine serves a reasoning generation with stream and any other with the text "plain".
func answerEngine(t *testing.T, stream func(w http.ResponseWriter, r *http.Request)) (*Engine, *[]engineRequest) {
	t.Helper()
	hwsend.ResetSpeeds()
	t.Cleanup(hwsend.ResetSpeeds)
	t.Setenv(hwsend.SpeedFileEnv, filepath.Join(t.TempDir(), "speed.json"))
	var seen []engineRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req engineRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/api/generate" || req.Stream != req.Think {
			t.Errorf("unexpected request %s %+v: %v", r.URL.Path, req, err)
		}
		seen = append(seen, req)
		if req.Think {
			stream(w, r)
			return
		}
		fmt.Fprint(w, `{"response":"plain","prompt_eval_count":9,"eval_count":3}`)
	}))
	t.Cleanup(srv.Close)
	return &Engine{Name: "ollama", Endpoint: srv.URL, Model: "m", NumCtx: 4096}, &seen
}

func chunk(w http.ResponseWriter, kind, text string, n int) {
	for range n {
		fmt.Fprintf(w, "{\"model\":\"m\",%q:%q,\"done\":false}\n", kind, text)
	}
	w.(http.Flusher).Flush()
}

func end(w http.ResponseWriter, reason string) {
	fmt.Fprintf(w, "{\"model\":\"m\",\"response\":\"\",\"done\":true,\"done_reason\":%q,\"prompt_eval_count\":17,\"eval_count\":6,\"eval_duration\":3000000000}\n", reason)
}

func TestAnswerReasonsAndReturnsOnlyTheAnswer(t *testing.T) {
	e, seen := answerEngine(t, func(w http.ResponseWriter, _ *http.Request) {
		chunk(w, "thinking", "private ", 4)
		chunk(w, "response", "ok ", 2)
		end(w, "stop")
	})
	got, in, out, err := e.Answer("q", 100, 5*time.Second)
	if got != "ok ok " || in != 17 || out != 2 || err != nil {
		t.Fatalf("answer %q, %d in, %d out, %v", got, in, out, err)
	}
	if r := (*seen)[0]; len(*seen) != 1 || r.Shift != nil || r.Options.NumPredict != 100+reasoningTokens || r.Options.NumCtx != 4096 {
		t.Fatalf("requests %+v", *seen)
	}
	// Four words of reasoning and two of answer in three seconds.
	if s := hwsend.ReadSpeeds(hwsend.SpeedFile(os.Getenv), time.Now()); s.Values["m"] != 2 {
		t.Fatalf("speed %+v", s)
	}
}

// The generation stops before the context is full, and a prompt that leaves too little room is not reasoned about.
func TestAnswerStaysInTheContext(t *testing.T) {
	for _, c := range []struct{ numCtx, prompt, want int }{
		{4096, 1000, 4096 - 64 - 500},
		{0, 1000, 8192 + reasoningTokens},
		{4096, 2 * (4096 - 64 - reasoningTokens - 1), reasoningTokens + 1},
		{4096, 2 * (4096 - 64 - reasoningTokens), 0},
		{4096, 100000, 0},
	} {
		e, seen := answerEngine(t, func(w http.ResponseWriter, _ *http.Request) {
			chunk(w, "response", "ok", 1)
			end(w, "stop")
		})
		e.NumCtx = c.numCtx
		_, _, _, err := e.Answer(strings.Repeat("q", c.prompt), 8192, 5*time.Second)
		r := (*seen)[0]
		if err != nil || len(*seen) != 1 || r.Think != (c.want > 0) || c.want > 0 && r.Options.NumPredict != c.want {
			t.Errorf("%+v: %v, requests %+v", c, err, *seen)
		}
	}
}

// The client's limit covers the answer alone: the reasoning neither takes from it nor adds to it.
func TestAnswerKeepsTheClientLimit(t *testing.T) {
	e, seen := answerEngine(t, func(w http.ResponseWriter, _ *http.Request) {
		chunk(w, "thinking", "t", reasoningTokens)
		chunk(w, "response", "x", 500)
		end(w, "length")
	})
	got, _, out, err := e.Answer("q", 64, 5*time.Second)
	if got != strings.Repeat("x", 64) || out != 64 || err != nil || len(*seen) != 1 {
		t.Fatalf("answer of %d, %d out, %v, %d requests", len(got), out, err, len(*seen))
	}
}

func TestAnswerAsksAgainWithoutReasoning(t *testing.T) {
	reasoningTime = 300 * time.Millisecond
	defer func() { reasoningTime = 30 * time.Second }()
	for name, stream := range map[string]func(http.ResponseWriter, *http.Request){
		"refused by the engine": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"m does not support thinking"}`, http.StatusBadRequest)
		},
		"too many tokens": func(w http.ResponseWriter, _ *http.Request) {
			chunk(w, "thinking", "t", reasoningTokens+1)
			chunk(w, "response", "late", 1)
			end(w, "stop")
		},
		"too slow": func(w http.ResponseWriter, r *http.Request) {
			chunk(w, "thinking", "t", 1)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("the slow reasoning was not cancelled")
			}
		},
		"no answer":         func(w http.ResponseWriter, _ *http.Request) { chunk(w, "thinking", "t", 3); end(w, "length") },
		"cut by the memory": func(w http.ResponseWriter, _ *http.Request) { chunk(w, "response", "half", 9); end(w, "length") },
		"interrupted":       func(w http.ResponseWriter, _ *http.Request) { chunk(w, "response", "half", 1) },
		"unmarked": func(w http.ResponseWriter, _ *http.Request) {
			chunk(w, "response", "private</think>42", 1)
			end(w, "stop")
		},
		"left in the text": func(w http.ResponseWriter, _ *http.Request) {
			chunk(w, "response", "<think>private", 1)
			end(w, "stop")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, seen := answerEngine(t, stream)
			got, _, _, err := e.Answer("q", 64, 8*time.Second)
			if got != "plain" || err != nil || len(*seen) != 2 || (*seen)[1].Think || (*seen)[1].Options.NumPredict != 64 {
				t.Fatalf("answer %q, %v, requests %+v", got, err, *seen)
			}
		})
	}
}

// Only the reasoning is held to its time. An answer that has begun goes on.
func TestAnswerSlowButStartedIsKept(t *testing.T) {
	reasoningTime = 200 * time.Millisecond
	defer func() { reasoningTime = 30 * time.Second }()
	e, seen := answerEngine(t, func(w http.ResponseWriter, _ *http.Request) {
		chunk(w, "response", "a", 1)
		time.Sleep(500 * time.Millisecond)
		chunk(w, "response", "b", 1)
		end(w, "stop")
	})
	if got, _, _, err := e.Answer("q", 64, 5*time.Second); got != "ab" || err != nil || len(*seen) != 1 {
		t.Fatalf("answer %q, %v, %d requests", got, err, len(*seen))
	}
}

func TestAnswerStaysWithinItsBound(t *testing.T) {
	e, _ := answerEngine(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	started := time.Now()
	if _, _, _, err := e.Answer("q", 64, 300*time.Millisecond); err == nil || time.Since(started) > 3*time.Second {
		t.Fatalf("error %v after %s", err, time.Since(started))
	}
}

// A slow card does not lose the time of a reasoning on each job, and asking again takes none from the bound.
func TestAnswerRestsAfterASlowReasoning(t *testing.T) {
	reasoningTime = time.Second
	defer func() { reasoningTime = 30 * time.Second }()
	e, seen := answerEngine(t, func(w http.ResponseWriter, r *http.Request) {
		chunk(w, "thinking", "t", 1)
		<-r.Context().Done()
	})
	for i := range 2 {
		if got, _, _, err := e.Answer("q", 64, 8*time.Second); got != "plain" || err != nil || len(*seen) != 2+i {
			t.Fatalf("answer %d: %q, %v, requests %+v", i, got, err, *seen)
		}
	}
	resting.Store(e.restKey(), time.Now().Add(-time.Second))
	if _, _, _, err := e.Answer("q", 64, 8*time.Second); err != nil || len(*seen) != 5 {
		t.Fatalf("the rest did not end: %v, %d requests", err, len(*seen))
	}
}

func TestAnswerRestsAfterALongReasoning(t *testing.T) {
	reasoningTime = 900 * time.Millisecond
	defer func() { reasoningTime = 30 * time.Second }()
	for _, wait := range []time.Duration{0, 400 * time.Millisecond, 750 * time.Millisecond} {
		e, seen := answerEngine(t, func(w http.ResponseWriter, r *http.Request) {
			chunk(w, "thinking", "t", 1)
			time.Sleep(wait)
			chunk(w, "thinking", "t", reasoningTokens)
		})
		for range 2 {
			if got, _, _, err := e.Answer("q", 64, 8*time.Second); got != "plain" || err != nil {
				t.Fatalf("answer %q, %v", got, err)
			}
		}
		if rested := len(*seen) == 3; rested != (wait > reasoningTime*2/3) {
			t.Fatalf("after %s, %d requests", wait, len(*seen))
		}
	}
}

// A long answer that fills the context is returned as it is: written again, it would come after the gateway's wait.
func TestAnswerKeepsALongCutAnswer(t *testing.T) {
	reasoningTime = 300 * time.Millisecond
	defer func() { reasoningTime = 30 * time.Second }()
	e, seen := answerEngine(t, func(w http.ResponseWriter, _ *http.Request) {
		chunk(w, "response", "a", 1)
		time.Sleep(500 * time.Millisecond)
		chunk(w, "response", "b", 1)
		end(w, "length")
	})
	if got, _, _, err := e.Answer("q", 64, 5*time.Second); got != "ab" || err != nil || len(*seen) != 1 {
		t.Fatalf("answer %q, %v, %d requests", got, err, len(*seen))
	}
}

func TestAnswerAskedAgainKeepsTheBound(t *testing.T) {
	reasoningTime = time.Second
	defer func() { reasoningTime = 30 * time.Second }()
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server sees that its client left only once the request is read.
		_, _ = io.Copy(io.Discard, r.Body)
		chunk(w, "thinking", "t", 1)
		<-r.Context().Done()
	}))
	defer hung.Close()
	e := &Engine{Name: "ollama", Endpoint: hung.URL, Model: "m"}
	started := time.Now()
	if _, _, _, err := e.Answer("q", 64, 1300*time.Millisecond); err == nil || time.Since(started) > 2*time.Second {
		t.Fatalf("error %v after %s", err, time.Since(started))
	}
}
