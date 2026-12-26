package websearch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The figures of the envelope are written out here, and not taken from the constants: a reader built before a change of one
// of them would refuse the whole answer. A change here is a new first line and a new offer.
func TestTheBoundsOfTheFormatDoNotMove(t *testing.T) {
	name := strings.Repeat("a", 32)
	address := "https://a.example/" + strings.Repeat("b", 2000-18)
	title, text, passage, query := strings.Repeat("t", 120), strings.Repeat("x", 490-142), strings.Repeat("p", 1000), strings.Repeat("\u00e9", 200)
	full := func() Envelope {
		first := testRound()
		first.Query = query
		second := testRound()
		second.Outcome, second.Web, second.Asked = OutcomeFound, WebFound, []Asked{{"bing", WebFailed}, {name, WebFound}}
		for i := range 5 {
			second.Results = append(second.Results, Result{Number: i + 1, Title: title, Address: address, Text: text, Via: name})
		}
		e := Envelope{Answer: "x", Status: StatusSearched, Rounds: []Round{first, second}}
		for range 5 {
			e.Pages = append(e.Pages, testPage(address, RoadDirect, passage, passage, passage, passage))
		}
		return e
	}
	data := mustWrite(t, full())
	if got, err := ReadEnvelope([]byte(data)); err != nil || !reflect.DeepEqual(got, full()) {
		t.Fatalf("a full envelope is not read: %v", err)
	}
	result, page, round := `{"number":5,`, `{"address":"`+address+`","at"`, `{"query":"`+query
	for _, c := range []struct {
		name     string
		change   func(*Envelope)
		old, new string
	}{
		{"a query of 201", func(e *Envelope) { e.Rounds[0].Query += "a" }, query, query + "a"},
		{"three rounds", func(e *Envelope) { e.Rounds = append(e.Rounds[:1:1], e.Rounds...) }, round, data[strings.Index(data, round):strings.LastIndex(data, `{"query":`)] + round},
		{"six results", func(e *Envelope) {
			more := e.Rounds[1].Results[4]
			more.Number = 6
			e.Rounds[1].Results = append(e.Rounds[1].Results, more)
		}, result, `{"number":5,"title":"t","address":"https://a.example/","text":"x","via":""},{"number":6,`},
		{"three engines", func(e *Envelope) { e.Rounds[1].Asked = append(e.Rounds[1].Asked, Asked{"brave", WebFailed}) }, `"asked":[`, `"asked":[{"engine":"brave","state":"failed"},`},
		{"a name of 33", func(e *Envelope) { e.Rounds[1].Asked[0].Engine = name + "a" }, `"bing"`, `"` + name + `a"`},
		{"a title of 121, in a result of 490", func(e *Envelope) {
			e.Rounds[1].Results[0].Title, e.Rounds[1].Results[0].Text = title+"t", text[1:]
		}, `"title":"` + title + `","address":"` + address + `","text":"x`, `"title":"` + title + `t","address":"` + address + `","text":"`},
		{"a result of 491", func(e *Envelope) { e.Rounds[1].Results[0].Text += "x" }, `"text":"x`, `"text":"xx`},
		{"an address of 2001", func(e *Envelope) { e.Rounds[1].Results[0].Address += "b" }, address, address + "b"},
		{"six pages", func(e *Envelope) { e.Pages = append(e.Pages, e.Pages[0]) }, `"pages":[`, `"pages":[` + data[strings.Index(data, page):strings.Index(data, page)+strings.Index(data[strings.Index(data, page):], "]}")+2] + ","},
		{"five passages", func(e *Envelope) { e.Pages[0].Passages = append(e.Pages[0].Passages, "p") }, `"passages":[`, `"passages":["p",`},
		{"a passage of 1001", func(e *Envelope) { e.Pages[0].Passages[0] += "p" }, `"passages":["`, `"passages":["p`},
	} {
		e := full()
		c.change(&e)
		if _, err := WriteEnvelope(e); err != ErrEnvelope {
			t.Errorf("%s: written, %v", c.name, err)
		}
		changed := strings.Replace(data, c.old, c.new, 1)
		if changed == data {
			t.Fatalf("%s: the case changes nothing", c.name)
		}
		if _, err := ReadEnvelope([]byte(changed)); err != ErrEnvelope {
			t.Errorf("%s: read, %v", c.name, err)
		}
	}
}

// The words an envelope may hold, in full: one more, and the readers already out refuse the answer that carries it.
func TestTheWordsOfTheFormatDoNotMove(t *testing.T) {
	want := map[string][]string{
		"Status":   {"searched", "nothing_found", "not_needed", "failed", "off"},
		"Reason":   {"unavailable", "timeout", "refused", "filtered", "too_long", "engine", "pace", "busy", "resting"},
		"Outcome":  {"found", "nothing_found", "failed"},
		"WebState": {"", "found", "nothing_found", "failed"},
		"Road":     {"direct", "disk", "machine"},
		"Kind":     {"", "facts", "news", "weather", "code"},
	}
	file, err := parser.ParseFile(token.NewFileSet(), "envelope.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			constant := spec.(*ast.ValueSpec)
			if kind, ok := constant.Type.(*ast.Ident); ok {
				word, err := strconv.Unquote(constant.Values[0].(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				got[kind.Name] = append(got[kind.Name], word)
			}
		}
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("the words of the format are %q, want %q", got, want)
	}
	// Each one is accepted where it belongs, and no other.
	others := []string{"cache", "quota", "archive", "proxy", "images", "partial", "Found", "x"}
	try := func(list string, write func(word string) Envelope) {
		for _, word := range slices.Concat(want[list], others) {
			if _, err := WriteEnvelope(write(word)); (err == nil) != slices.Contains(want[list], word) {
				t.Errorf("%s %q: %v", list, word, err)
			}
		}
	}
	try("Reason", func(w string) Envelope { return Envelope{Status: StatusFailed, Reason: Reason(w)} })
	try("Road", func(w string) Envelope {
		return Envelope{Status: StatusNotNeeded, Pages: []Page{testPage("https://shop.example/", Road(w))}}
	})
	try("Kind", func(w string) Envelope {
		r := testRound()
		r.Kind = Kind(w)
		return Envelope{Status: StatusNothingFound, Rounds: []Round{r}}
	})
	try("Status", func(w string) Envelope {
		e := Envelope{Status: Status(w)}
		switch e.Status {
		case StatusSearched:
			e.Rounds = []Round{testRound(Result{Number: 1, Title: "x", Address: "https://shop.example/"})}
		case StatusNothingFound:
			e.Rounds = []Round{testRound()}
		case StatusFailed:
			e.Reason = ReasonBusy
		}
		return e
	})
}
