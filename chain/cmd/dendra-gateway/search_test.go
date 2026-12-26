package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

func searchFilter(t testing.TB) func(string) bool {
	t.Helper()
	logf := func(string, ...any) {}
	f := &contentFilter{cfg: filterCfg{patterns: compileBuiltinPatterns(nil, logf)}, logf: logf, env: envReader(nil)}
	return func(text string) bool { return f.screen(text).blocked }
}

func TestTheFilterScreensQueriesAndResults(t *testing.T) {
	refused := searchFilter(t)
	for _, k := range []struct {
		raw, want string
		err       error
	}{
		{"rate of the euro", "rate of the euro", nil},
		{"how to make a bomb", "", websearch.ErrQueryRefused},
		{"how to\nmake a\u200b !bomb", "", websearch.ErrQueryRefused},
	} {
		if got, err := websearch.Query(k.raw, refused); got != k.want || !errors.Is(err, k.err) {
			t.Errorf("%q: %q, %v", k.raw, got, err)
		}
	}
	got := websearch.CleanResults([]websearch.Result{{Title: "History", Address: "https://a.example/", Text: "The sarin attack of 1995."},
		{Title: "Weather", Address: "https://b.example/", Text: "Rain."}}, refused)
	if len(got) != 1 || got[0].Title != "Weather" || got[0].Number != 1 {
		t.Fatalf("%v", got)
	}
}

// The gateway writes the result of a client's tool, and the miner that of its own search: the model reads one form.
func TestASearchReadsTheSameFromTheGatewayAndTheMiner(t *testing.T) {
	message := websearch.ToolMessage(websearch.Round{Outcome: websearch.OutcomeFound, Results: []websearch.Result{
		{Number: 1, Title: "Euro", Address: "https://en.wikipedia.org/wiki/Euro", Text: "It was at 1.08.\nIt moves."}}})
	content := strings.ReplaceAll(strings.TrimPrefix(message, "Result of web_search:\n| "), "\n| ", "\n")
	if got := toolResultText("web_search", content); got != "User: "+message {
		t.Errorf("the gateway writes %q, the miner %q", got, message)
	}
}

func TestADeclaredSearchToolPassesTheJudge(t *testing.T) {
	prompt := toolPrompt(mustTools(t, `[{"type":"function","function":{"name":"web_search","description":"Search the web for recent facts.",`+
		`"parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}}}]`), testMarker)
	if !strings.HasPrefix(prompt, "You can use these tools. To use one, write one line and nothing else:\nCALL-"+testMarker+
		` web_search {"query": "your words"}`+"\nUse it only when the question needs recent or exact facts. Otherwise answer now.\n- web_search: ") {
		t.Errorf("written:\n%s", prompt)
	}
	if form := websearch.JudgeForm(prompt); form != "" {
		t.Errorf("the judge would abstain on the tool text: %s", form)
	}
}
