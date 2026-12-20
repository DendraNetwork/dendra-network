package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// A request must never call for an answer made of letters, numbers, a bare list, code or one word: the judges read such
// an answer as gibberish. Every request asks for plain sentences.
var (
	forbiddenInRequest = regexp.MustCompile(`(?i)\b(only|list|lists|bullets?|format\w*|json|code|table|words?|letters?|numbers?|digits?|exactly|strictly|single|one|yes|no|return|output|answer\w*|reply|respond|spell|sort|reverse|count\w*|calculate|sum)\b`)
	anyDigit           = regexp.MustCompile(`[0-9]`)
	markedQuestion     = regexp.MustCompile(`^[^\n]+\n\[ref [0-9a-f]{8}\]$`)
	askedSentences     = regexp.MustCompile(` in (two|three) short sentences\.$`)
)

// requestProblem says why a question is not a plain request for sentences, or "" when it is. It reads the question
// without its mark.
func requestProblem(question string) string {
	switch {
	case strings.ContainsAny(question, "{}\n"):
		return "an unfilled slot or a line break"
	case anyDigit.MatchString(question):
		return "a digit"
	case forbiddenInRequest.MatchString(question):
		return "a word that asks for a format or a bare value: " + forbiddenInRequest.FindString(question)
	case !askedSentences.MatchString(question):
		return "no request for two or three short sentences, closed by a full stop"
	}
	return ""
}

func TestTheRequestCheckRefusesBareAnswers(t *testing.T) {
	for _, bad := range []string{
		"What is 17 plus 25? Number only.",
		"Reverse this list: 3, 4, 5. List only.",
		"Return only these letters, same case: XUwgjPEHza",
		"Return a compact JSON array in two short sentences.",
		"Answer in one word.",
		"Name the capital of France in one word.",
		"Explain tides to a tourist.",
		"Explain tides to a tourist in two short sentences",
		"Explain tides to a tourist in 3 short sentences.",
		"List tips about tides in two short sentences.",
		"Write the code for tides in two short sentences.",
		"Explain tides to a tourist in two short sentences. Use a table.",
		"Explain {subject} to a tourist in two short sentences.",
	} {
		if requestProblem(bad) == "" {
			t.Errorf("%q passed the request check", bad)
		}
	}
	for _, good := range []string{
		"Explain tides to a tourist in two short sentences.",
		"Tell a story about a nurse who learns about the moon's phases, in three short sentences.",
	} {
		if why := requestProblem(good); why != "" {
			t.Errorf("%q refused: %s", good, why)
		}
	}
}

func TestEveryFormAndSlotIsAPlainRequest(t *testing.T) {
	if len(requestForms) < 6 || len(requestSubjects) < 40 || len(requestAudiences) < 10 {
		t.Fatalf("%d forms, %d subjects, %d audiences", len(requestForms), len(requestSubjects), len(requestAudiences))
	}
	ids := map[string]bool{}
	for _, f := range requestForms {
		if f.ID == "" || ids[f.ID] {
			t.Fatalf("form %q is unnamed or repeated", f.ID)
		}
		ids[f.ID] = true
		if !strings.Contains(f.Prompt, "{subject}") || !strings.Contains(f.Prompt, "{audience}") || !strings.Contains(f.Prompt, "{count}") {
			t.Errorf("form %s lacks a slot: %q", f.ID, f.Prompt)
		}
		filled := strings.NewReplacer("{subject}", "tides", "{other}", "clouds", "{audience}", "a nurse", "{count}", "two").Replace(f.Prompt)
		if why := requestProblem(filled); why != "" {
			t.Errorf("form %s: %s", f.ID, why)
		}
	}
	for _, slot := range [][]string{requestSubjects[:], requestAudiences[:], requestCounts[:]} {
		seen := map[string]bool{}
		for _, v := range slot {
			if seen[v] || anyDigit.MatchString(v) || forbiddenInRequest.MatchString(v) {
				t.Errorf("slot value %q is repeated, holds a digit or a forbidden word", v)
			}
			seen[v] = true
		}
	}
}

func TestEveryRenderedQuestionIsAPlainRequest(t *testing.T) {
	key := bytes.Repeat([]byte{17}, 32)
	for _, form := range requestForms {
		for i := range 400 {
			p := renderQuestion(form, key, fmt.Sprint(i))
			question, mark, _ := strings.Cut(p.Prompt, questionMark)
			if why := requestProblem(question); why != "" || !markedQuestion.MatchString(question+questionMark+mark) {
				t.Fatalf("%s rendered %q: %s", form.ID, p.Prompt, why)
			}
			if p.ID != form.ID {
				t.Fatalf("rendering changed the form %s into %s", form.ID, p.ID)
			}
		}
	}
}

func TestRenderedQuestionsAreUniqueAndVaried(t *testing.T) {
	key := bytes.Repeat([]byte{17}, 32)
	texts, marks := map[string]bool{}, map[string]bool{}
	const total = 4000
	for i := range total {
		p := renderQuestion(requestForms[i%len(requestForms)], key, fmt.Sprint(i))
		question, mark, _ := strings.Cut(p.Prompt, questionMark)
		texts[question], marks[mark] = true, true
	}
	if len(marks) != total || len(texts) < total*8/10 {
		t.Fatalf("%d marks and %d different requests out of %d", len(marks), len(texts), total)
	}
	for i := range 5 {
		t.Logf("example %d: %q", i+1, renderQuestion(requestForms[i], key, "example").Prompt)
	}
	first := renderQuestion(requestForms[0], key, "a")
	again := renderQuestion(requestForms[0], key, "a")
	other := renderQuestion(requestForms[0], bytes.Repeat([]byte{18}, 32), "a")
	if first != again || first == other {
		t.Fatal("a question is not a function of the secret and the domain")
	}
}

// The escrow ceiling of the host was priced with questionInputTokens. A question above it would be refused as above the
// ceiling; one below it is quoted for its own length.
func TestRequestsStayWithinTheEscrowBound(t *testing.T) {
	key := bytes.Repeat([]byte{9}, 32)
	smallest, largest, sum, n := int64(1<<62), int64(0), int64(0), int64(0)
	var longest string
	for _, form := range requestForms {
		for i := range 2000 {
			p := renderQuestion(form, key, fmt.Sprint(i))
			tokens := workloadbudget.PromptTokens("User: " + p.Prompt + "\nAssistant:")
			smallest, sum, n = min(smallest, tokens), sum+tokens, n+1
			if tokens > largest {
				largest, longest = tokens, p.Prompt
			}
		}
	}
	if largest > questionInputTokens {
		t.Fatalf("%q takes %d input tokens, above the bound %d", longest, largest, questionInputTokens)
	}
	// A priced model charges the escrow of the question sent, never more than the ceiling.
	bound, _ := workloadbudget.QuestionFee(questionInputTokens, 256, 1, 1000000, 1000000)
	sent, _ := workloadbudget.QuestionFee(largest, 256, 1, 1000000, 1000000)
	if sent > bound {
		t.Fatalf("escrow %d above the ceiling %d", sent, bound)
	}
	t.Logf("input tokens per question: min %d, mean %.1f, max %d (bound %d)", smallest, float64(sum)/float64(n), largest, questionInputTokens)
}

// A reply to two or three short sentences takes far fewer tokens than the limit a job is given, so that it is not cut
// in the middle of a sentence (a cut answer can be read as incoherent).
func TestAnAnswerFitsTheOutputLimit(t *testing.T) {
	const sentencesAsked, tokensPerShortSentence = 3, 45 // 25 words at 1.8 tokens each, a generous reading
	if sentencesAsked*tokensPerShortSentence*3/2 > maxTokens {
		t.Fatalf("a full answer of %d sentences does not fit with half again as much room in the %d tokens of a job", sentencesAsked, maxTokens)
	}
	if requestCounts[len(requestCounts)-1] != "three" {
		t.Fatal("a request may ask for more than three sentences")
	}
}

// installedInputBound is the bound the escrow ceiling of the host was approved with. An update whose bound differs
// reprices the ceiling (workload_exception.sh::update_worker), so it moves only with the ceiling.
const installedInputBound = 186

// installedQuoteInputs is the quote-inputs.json the installed escrow ceiling was priced with, byte for byte: the input
// bound, the priced transactions and the single reference speed (catalog.go::workloadReferenceTPS). An update whose
// build prints anything else reprices the ceiling.
const installedQuoteInputs = `{"input": 186, "transactions": 4, "speed": 17}`

// The host build reads the input bound from questions.go: the value it prints is the one the Go side holds, and the
// file it prints is the installed one.
func TestTheHostBuildReadsTheInputBound(t *testing.T) {
	if questionInputTokens != installedInputBound {
		t.Fatalf("the input bound is %d, the installed ceiling was priced with %d", questionInputTokens, installedInputBound)
	}
	script, err := filepath.Abs("../../../../dendra/ops/hote/mainnet-host/workload_exception.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("the host script is not in this checkout")
	}
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	cmd := exec.Command("bash", "-c", `source <(sed '$d' "$1"); quote_inputs ../../`, "bound-test", script)
	out, err := cmd.Output()
	var inputs struct {
		Input int64 `json:"input"`
	}
	if err != nil || json.Unmarshal(out, &inputs) != nil || inputs.Input != installedInputBound {
		t.Fatalf("host build input bound %q (%v), want %d", out, err, installedInputBound)
	}
	if string(out) != installedQuoteInputs {
		t.Fatalf("host build quote inputs %q, the installed ceiling was priced with %q", out, installedQuoteInputs)
	}
}

// The build also has to read the tree it replaces: restoring a version rebuilds its commit with this script,
// and that tree has no constant, only embedded question files.
func TestTheHostBuildReadsTheEarlierTreeToo(t *testing.T) {
	script, err := filepath.Abs("../../../../dendra/ops/hote/mainnet-host/workload_exception.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("the host script is not in this checkout")
	}
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	tree := t.TempDir()
	client := filepath.Join(tree, "dendra-accounts", "client")
	if err := os.MkdirAll(client, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "internal", "workloadbudget"), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copyFile("catalog.go", filepath.Join(client, "catalog.go"))
	copyFile("../../internal/workloadbudget/limits.go", filepath.Join(tree, "internal", "workloadbudget", "limits.go"))
	question := strings.Repeat("x", 100)
	files := map[string]string{
		"main.go":      "package main\n\n//go:embed prompts.json\nvar promptFile []byte\n",
		"questions.go": "package main\n\nconst questionSecretSize = 32\n",
		"prompts.json": `[{"id":"a","prompt":"` + question + `","expect":"1"},{"id":"b","prompt":"short","expect":"2"}]`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(client, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := (len("User: "+question+"\nAssistant:") / 4)
	cmd := exec.Command("bash", "-c", `source <(sed '$d' "$1"); quote_inputs "$2"`, "earlier-tree", script, tree)
	out, err := cmd.CombinedOutput()
	var inputs struct {
		Input int64 `json:"input"`
	}
	if err != nil || json.Unmarshal(out, &inputs) != nil || inputs.Input != int64(want) {
		t.Fatalf("earlier tree input bound %q (%v), want %d", out, err, want)
	}
}
