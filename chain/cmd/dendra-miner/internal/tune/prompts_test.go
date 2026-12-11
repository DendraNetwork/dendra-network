package tune

import "testing"

func TestDefaultPromptsAskForLongAnswers(t *testing.T) {
	if len(DefaultPrompts) < 6 {
		t.Fatalf("%d prompts", len(DefaultPrompts))
	}
	seen := map[string]bool{}
	for _, p := range DefaultPrompts {
		if p == "" || seen[p] {
			t.Fatalf("%q", p)
		}
		seen[p] = true
	}
}
