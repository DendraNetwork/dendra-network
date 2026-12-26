package engine

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestGenerateReturnsOnlyFinalAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, output, want string
		fail               bool
	}{
		{"separate thinking", `"thinking":"We need answer user: count the letters.","response":"Three."`, "Three.", false},
		{"inline thinking", `"response":"<think>We need answer user: count the letters.</think>Three."`, "Three.", false},
		{"analysis channel", `"response":"<|channel|>analysis<|message|>We need answer user.<|end|><|start|>assistant<|channel|>final<|message|>Three.<|return|>"`, "Three.", false},
		{"unfinished thinking", `"response":"<think>We need answer user"`, "", true},
		{"thinking only", `"thinking":"We need answer user","response":""`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := func(method, url string, body []byte, _ map[string]string, _ time.Duration) ([]byte, int, error) {
				var req map[string]any
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatal(err)
				}
				if method != "POST" || url != "http://localhost:11434/api/generate" || req["think"] != false || req["stream"] != false {
					t.Errorf("generate request should disable thinking and streaming: %s %v", url, req)
				}
				return []byte(`{"model":"text-24gb","created_at":"2026-12-01T15:00:00Z","done":true,"done_reason":"stop","prompt_eval_count":17,"eval_count":33,` + tc.output + `}`), 200, nil
			}
			got, _, _, err := (&Engine{Name: "ollama", Endpoint: "http://localhost:11434", Model: "text-24gb"}).generate("How many r's are in strawberry?", 128, time.Second, request)
			if got != tc.want || (err != nil) != tc.fail {
				t.Fatalf("generation = %q, %v; want %q, error %v", got, err, tc.want, tc.fail)
			}
		})
	}
}

func TestFinalAnswerPreservesLiteralDelimiters(t *testing.T) {
	for _, answer := range []string{"Use </think> to close the tag", "Write <|channel|> here", "Two <think> tags", "  plain text  "} {
		got, err := finalAnswer(answer)
		if got != answer || err != nil {
			t.Errorf("final answer %q became %q (%v)", answer, got, err)
		}
	}
	for _, frame := range []string{"<think>private</think>", "<|channel|>analysis<|message|>private<|end|><|start|>assistant<|channel|>final<|message|>"} {
		const answer = "Use <|end|> and </think> here"
		got, err := finalAnswer(frame + answer)
		if got != answer || err != nil {
			t.Errorf("framed answer became %q (%v)", got, err)
		}
	}
}

// The client would see nothing of it, and a judge would find an answer without content.
func TestFinalAnswerRefusesATextThatShowsNothing(t *testing.T) {
	for _, answer := range []string{"", " \n\t", "\u200b", "\u2800 \n", "<think>private</think>\ufeff"} {
		if got, err := finalAnswer(answer); !errors.Is(err, ErrNoFinalAnswer) || got != "" {
			t.Errorf("%q became the answer %q (%v), want a refusal", answer, got, err)
		}
	}
	for _, answer := range []string{"?", "\u200b.", "\U0001f44d", "\u0646\u200c\u0645"} {
		if got, err := finalAnswer(answer); got != answer || err != nil {
			t.Errorf("%q became %q (%v)", answer, got, err)
		}
	}
}

func TestMentionOfFinalChannelInsideReasoning(t *testing.T) {
	const prefix = "<|channel|>analysis<|message|>Discuss <|channel|>final<|message|> in private."
	if text, err := finalAnswer(prefix); err == nil || text != "" {
		t.Fatalf("analysis became final text: %q", text)
	}
	got, err := finalAnswer(prefix + "<|end|><|start|>assistant<|channel|>final<|message|>ready<|return|>")
	if err != nil || got != "ready" {
		t.Fatalf("final channel: %q, %v", got, err)
	}
}

func TestFramedFinalKeepsWhitespace(t *testing.T) {
	const answer = "    indented code\n\n"
	for _, raw := range []string{
		"<think>private</think>" + answer,
		"<|channel|>analysis<|message|>private<|end|><|start|>assistant<|channel|>final<|message|>" + answer + "<|return|>",
	} {
		got, err := finalAnswer(raw)
		if got != answer || err != nil {
			t.Errorf("framing changed final whitespace: %q, %v", got, err)
		}
	}
}
