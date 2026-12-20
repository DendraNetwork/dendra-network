package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestJudgeRecalibration(t *testing.T) {
	corpus, err := os.Open("testdata/judge_calibration_honest.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer corpus.Close()
	cases, err := readCalibrationCorpus(corpus)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]calibrationCase, len(cases))
	for _, c := range cases {
		byID[c.ID] = c
	}
	for _, tt := range []struct{ name, id string }{
		{"short list", "facts-05"},
		{"equivalent translation", "translation-06"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, ok := byID[tt.id]
			if !ok {
				t.Fatal("missing calibration case", tt.id)
			}
			e := judgeEngine{model: "fixture-judge", endpoint: "http://judge.invalid"}
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			candidateReads := 0
			http.DefaultTransport = healthTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.URL.Path {
				case "/api/ps":
					_ = json.NewEncoder(w).Encode(object{"models": []object{{"name": e.model, "context_length": 4096}}})
				case "/api/chat":
					var d object
					if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
						t.Fatal(err)
					}
					turns := d["messages"].([]any)
					rules, data := text(obj(turns[0])["content"]), text(obj(turns[1])["content"])
					isCandidate := strings.Contains(data, judgeClip(c.Answer))
					v := true
					switch {
					case strings.Contains(data, "<<<DATA TEXT "):
						// This engine reads a bare list as salad unless the rules say how to read a list without its question.
						v = tt.id != "facts-05" || strings.Contains(rules, "A comma-separated or line-by-line list of values, labels or names can stand on its own.")
					case strings.Contains(data, "<<<DATA REFERENCE "):
						if isCandidate {
							candidateReads++
							// The engine compares wording unless told to check translations against the source.
							v = tt.id != "translation-06" || strings.Contains(rules, "For translations, compare both answers against the source text in the question.")
						}
					case strings.Contains(data, "<<<DATA ANSWER "), strings.Contains(data, "<<<DATA QUESTION "):
						v = isCandidate
					default:
						t.Fatalf("unexpected chat: %s", data)
					}
					reply := "NO"
					if v {
						reply = "YES"
					}
					_ = json.NewEncoder(w).Encode(object{"message": object{"content": reply}, "prompt_eval_count": 512})
				default:
					t.Fatalf("unexpected engine route %s", r.URL.Path)
				}
				return w.Result(), nil
			})
			calls := e.calls(nil)
			calls.generate = func(string, *int, float64) (string, error) { return c.Reference, nil }
			calls.count = func(s string) (int, bool, error) { return len(strings.Fields(s)), true, nil }
			r := calibrateJudge(c, e.model, defaultJudgeConfig(), calls)
			if r.Verdict != judgeTrue || r.Stage != "sc-valid" || !r.Bound || candidateReads != 2 {
				t.Errorf("got %v at %s, bound=%t, candidate readings=%d", r.Verdict, r.Stage, r.Bound, candidateReads)
			}
		})
	}
}
