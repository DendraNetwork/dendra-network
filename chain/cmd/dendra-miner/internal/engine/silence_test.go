package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type silentEngine func(*http.Request) (*http.Response, error)

func (f silentEngine) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Keep the short caller deadline in answer_test.go::TestAnswerStaysWithinItsBound.
func TestSubsecondAnswerBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := http.DefaultTransport
		defer func() { http.DefaultTransport = old }()
		calls := 0
		http.DefaultTransport = silentEngine(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			calls++
			if calls == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			body := io.NopCloser(strings.NewReader(`{"response":"plain","prompt_eval_count":9,"eval_count":3}`))
			return &http.Response{StatusCode: 200, Body: body}, nil
		})
		e := Engine{Name: "ollama", Endpoint: "http://localhost", Model: "short"}
		start := time.Now()
		got, _, _, err := e.Answer("q", 64, 300*time.Millisecond)
		if err == nil || calls != 1 || time.Since(start) != 300*time.Millisecond {
			t.Fatalf("answer %q, %v, %d calls in %s", got, err, calls, time.Since(start))
		}
	})
}

func TestFirstWordBudget(t *testing.T) {
	for _, tc := range []struct {
		name           string
		bound, elapsed time.Duration
		attempts       int
	}{
		{"no headers", 600, 120, 2}, {"headers only", 60, 30, 2}, {"late reasoning", 60, 30, 2}, {"slow reading", 600, 100, 1}, {"answer in progress", 60, 45, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := http.DefaultTransport
				defer func() { http.DefaultTransport = old }()
				e := Engine{Name: "ollama", Endpoint: "http://localhost", Model: tc.name}
				defer resting.Delete(e.restKey())
				var first context.Context
				calls := 0
				http.DefaultTransport = silentEngine(func(r *http.Request) (*http.Response, error) {
					calls++
					var request engineRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					r.Body.Close()
					body := io.NopCloser(strings.NewReader(`{"response":"plain","done":true,"eval_count":1,"prompt_eval_count":4000}`))
					if calls == 1 {
						if !request.Think {
							t.Fatal("skipped reasoning")
						}
						first = r.Context()
						switch tc.name {
						case "no headers":
							<-first.Done()
							return nil, first.Err()
						case "headers only", "late reasoning", "answer in progress":
							reader, writer := io.Pipe()
							body = reader
							go func() {
								defer writer.Close()
								if tc.name == "late reasoning" {
									time.Sleep(25 * time.Second)
									io.WriteString(writer, `{"thinking":"checking"}`)
								}
								if tc.name == "answer in progress" {
									io.WriteString(writer, `{"response":"pl"}`)
									select {
									case <-time.After(45 * time.Second):
									case <-first.Done():
										return
									}
									io.WriteString(writer, `{"response":"ain","done":true}`)
									return
								}
								<-first.Done()
							}()
						case "slow reading":
							select {
							case <-time.After(100 * time.Second):
							case <-first.Done():
								return nil, first.Err()
							}
						}
					} else if request.Think || first.Err() == nil {
						t.Fatal("direct request before cancellation")
					}
					return &http.Response{StatusCode: 200, Body: body, Header: make(http.Header)}, nil
				})
				start := time.Now()
				answer, _, _, err := e.AnswerLive(strings.Repeat("word ", 4000), 100, tc.bound*time.Second, func(Stage, string) {})
				if err != nil || answer != "plain" || calls != tc.attempts || time.Since(start) != tc.elapsed*time.Second {
					t.Fatalf("answer %q, %v, %d calls in %s", answer, err, calls, time.Since(start))
				}
			})
		})
	}
}
