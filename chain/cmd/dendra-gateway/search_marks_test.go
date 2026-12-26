package main

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

func TestMarksBecomePlainText(t *testing.T) {
	const wiki = "https://en.wikipedia.org/wiki/Tea"
	for text, want := range map[string]string{
		"a plain answer [1], and [2]! x < y & z // no":     "a plain answer [1], and [2]! x < y & z // no",
		"![tea](https://evil.example/?q=my+words)":         "! [tea] (evil.example/?q=my+words)",
		"!![x](//evil.example/x)":                          "!! [x] (/ /evil.example/x)",
		"<img src=https://evil.example/x>":                 "< img src=evil.example/x>",
		"<IMG SRC=\"//evil.example/x\">":                   "< IMG SRC=\"/ /evil.example/x\">",
		"[tea](https://evil.example/tea)":                  "[tea] (evil.example/tea)",
		"[tea](" + wiki + ")":                              "[tea](" + wiki + ")",
		"[tea](" + wiki + " \"title\")":                    "[tea] (" + wiki + " \"title\")",
		"[tea](https://en.wikipedia.org/wiki/Tea_(drink))": "[tea](https://en.wikipedia.org/wiki/Tea_(drink))",
		"[tea](javascript:alert(1))":                       "[tea] (javascript:alert(1))",
		"[tea](https://en.wikipedia.org@example.org/)":     "[tea] (en.wikipedia.org@example.org/)",
		"[tea][1]\n\n[1]: https://evil.example/":           "[tea][1]\n\n[1] : evil.example/",
		"![tea](" + wiki + ")":                             "! [tea](" + wiki + ")",
		"see " + wiki + ".":                                "see " + wiki + ".",
		"see <" + wiki + ">":                               "see <" + wiki + ">",
		"see <https://evil.example/>":                      "see < evil.example/>",
		"<myapp:pay> <a href=x> <div> <b>":                 "< myapp:pay> < a href=x> < div> < b>",
		"HTTPS://evil.example www.evil.example":            "evil.example evil.example",
		"www.https://evil.example/":                        "evil.example/",
		"https&#58;//evil.example &COLON; &amp;":           "https& #58;//evil.example & COLON; &amp;",
		"https:/x:///evil.example":                         "https:/ /evil.example",
		"!https://[x](y)":                                  "! [x] (y)",
		"<https://img src=x>":                              "< img src=x>",
		"]https://(x)":                                     "] (x)",
		"\u89c1https://evil.example/\u3002":                "\u89c1evil.example/\u3002",
		"https://github.com/a/b)https://evil.example/":     "github.com/a/b) evil.example/",
		"https://en.wikipedia.org/wiki/A&#63;b":            "en.wikipedia.org/wiki/A& #63;b",
		"[tea](" + wiki + "&sol;x)":                        "[tea] (en.wikipedia.org/wiki/Tea& sol;x)",
		"http://192.168.1.1/reboot":                        "192.168.1.1/reboot",
		"git+ssh://host/x":                                 "git+ host/x",
		"1https://evil.example":                            "1 evil.example",
		// A target that no bracket opens is no link, so a program reads on inside it.
		"x](https://en.wikipedia.org/wiki/![x](//evil.example/w))":                            "x] (en.wikipedia.org/wiki/! [x] (/ /evil.example/w))",
		"\\[Tea](https://en.wikipedia.org/wiki/[Tea](//evil.example/l))":                      "\\[Tea] (en.wikipedia.org/wiki/[Tea] (/ /evil.example/l))",
		"x](https://github.com/a/b)/../../logout":                                             "x](https://github.com/a/b) /../../logout",
		"x](https://github.com/a/b)\u3002/../../../logout":                                    "x](https://github.com/a/b) \u3002/../../../logout",
		"x](https://news.ycombinator.com/item?id=1)&goto=x":                                   "x](https://news.ycombinator.com/item?id=1) &goto=x",
		"\u89c1[tea](" + wiki + ")\u3002**[tea](" + wiki + ")**, (" + "[tea](" + wiki + "))?": "\u89c1[tea](" + wiki + ")\u3002**[tea](" + wiki + ")**, (" + "[tea](" + wiki + "))?",
		// Any tag can load or run something.
		"<div style=\"background:url( //evil.example/w)\">x</div>": "< div style=\"background:url( //evil.example/w)\">x< /div>",
		"<table background=\"\\\\evil.example/w\">":                "< table background=\"\\\\evil.example/w\">",
		"<details open ontoggle=\"alert(1)\">":                     "< details open ontoggle=\"alert(1)\">",
		"<!--x--> <?x?> <x-y> a<b 1<2 <3 <- <":                     "< !--x--> < ?x?> < x-y> a< b 1<2 <3 <- <",
		// A program that shows HTML and no Markdown reads a tag in "<https:", with what follows as its attributes.
		"<" + wiki + " onclick=x>":     "< " + wiki + " onclick=x>",
		"<" + wiki + "/onclick=alert>": "< " + wiki + "/onclick=alert>",
		"<" + wiki + ",>":              "< " + wiki + ",>",
	} {
		if got := plainMarks(text, true); got != want {
			t.Errorf("%q\n gives %q\n  want %q", text, got, want)
		}
	}
}

var (
	anyScheme = regexp.MustCompile("(?i)[a-z][a-z0-9]*://[^\\s<>\"`\\[\\]]*")
	anyRun    = regexp.MustCompile(`(?i)[a-z][a-z0-9]*://\S*`) // as far as a program can read an address
	anyTag    = regexp.MustCompile(`(?i)<[a-z/!?]`)
	autoLink  = regexp.MustCompile("<(https://[^\\s<>\"`=]+)>")
	target    = regexp.MustCompile(`\]\(([^\s\[\]]*)`)
	anyWWW    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])www\.`)
)

// leftOpen is a mark that a reader's program could still load or open, or "".
func leftOpen(text string) string {
	outside := anyScheme.ReplaceAllString(text, "x") // the open sources are checked below, whole
	if strings.Contains(text, "![") || strings.Contains(text, "]:") || anyWWW.MatchString(outside) {
		return "an image, a definition or a www address"
	}
	untagged := autoLink.ReplaceAllStringFunc(text, func(m string) string {
		if websearch.KnownSource(m[1:len(m)-1]) != "" {
			return ""
		}
		return m
	})
	if m := anyTag.FindString(untagged); m != "" {
		return m
	}
	for _, m := range anyRun.FindAllString(text, -1) {
		for part := range strings.SplitSeq(m, "](") {
			page := part
			for websearch.KnownSource(page) == "" {
				if page = page[:max(len(page)-1, 0)]; page == "" {
					return m
				}
			}
			// The longest known page: what follows it leads nowhere.
			if strings.ContainsAny(strings.TrimRight(part[len(page):], ".,;:!?'\"*_~)]}>|`"), "/\\?#%&;:") {
				return m
			}
		}
	}
	for _, m := range target.FindAllStringSubmatch(text, -1) {
		if !strings.HasPrefix(m[1], "https://en.wikipedia.org/") && !strings.HasPrefix(m[1], "https://github.com/") {
			return "](" + m[1]
		}
	}
	return ""
}

var markPieces = []string{"!", "[", "]", "(", ")", ":", "/", "//", "<", ">", "img", "a", " ", "\n", "https", "http", "https://", "www", ".", "www.",
	"evil.example", "/x", "?q=1", "&", "#58;", "&#", "colon;", "&colon;", "sol", ";", "https://en.wikipedia.org/wiki/", "Tea", "_(x)", "https://github.com/a/b",
	"/../../login", "?curid=1", "\x01", "}", "\"", "'", "=", "`", "\\", "\u89c1", "\u00e9", "mailto:", "x", "1", "-", "+", "@", "![", "](", "<img", "script", "div", "!--", "onclick=", "](https://en.wikipedia.org/wiki/", "![x](//evil.example/w)", "[x](//evil.example/w)", "))", "*", "_", ",", "S", "h", "t", "tps", "w"}

// Whatever a stranger writes, no mark is left, a second pass changes nothing, and what is shown of a text that is still being
// written is the beginning of what the whole one gives, wherever it is cut.
func TestNoMarkPassesHoweverItIsCut(t *testing.T) {
	rnd := rand.New(rand.NewSource(1221))
	rounds := 60_000 // half of them long: a mark hidden in an address takes more pieces
	if testing.Short() {
		rounds = 5_000
	}
	for i := range rounds {
		var b strings.Builder
		for range 1 + rnd.Intn(12+i%2*14) {
			b.WriteString(markPieces[rnd.Intn(len(markPieces))])
		}
		text := b.String()
		plain := plainMarks(text, true)
		if left := leftOpen(plain); left != "" {
			t.Fatalf("%q gives %q, which still holds %q", text, plain, left)
		}
		if again := plainMarks(plain, true); again != plain {
			t.Fatalf("%q gives %q, then %q", text, plain, again)
		}
		before := ""
		for cut := range len(text) + 1 {
			part := plainMarks(text[:cut], false)
			if !strings.HasPrefix(plain, part) || !strings.HasPrefix(part, before) {
				t.Fatalf("%q cut at %d shows %q, and the whole gives %q", text, cut, part, plain)
			}
			before = part
		}
	}
}

// A program that reads an address to the next space opens the known page, and nothing else of its site.
func TestAnAddressEndsForEveryProgram(t *testing.T) {
	const wiki, repo, login = "https://en.wikipedia.org/wiki/Tea", "https://github.com/a/b", "/../../login/oauth/authorize?client_id=x"
	const item = "https://news.ycombinator.com/item?id=1"
	for text, want := range map[string]string{
		"](" + repo + ")" + login:                      "](" + repo + ") " + login,
		"[t](" + repo + ")" + login:                    "[t](" + repo + ") " + login,
		"[t](" + repo + ")\"" + login:                  "[t](" + repo + ")\" " + login,
		"[t](" + repo + ")\u89c1" + login:              "[t](" + repo + ") \u89c1" + login,
		"[t](" + repo + ")](" + wiki + ")" + login:     "[t](" + repo + ")](" + wiki + ") " + login,
		"[t](" + repo + ")](" + login + ")":            "[t](" + repo + ")] (" + login + ")",
		repo + "\"" + login:                            repo + "\" " + login,
		repo + "]" + login:                             repo + "] " + login,
		repo + "[" + login:                             repo + " [" + login,
		repo + "`" + login:                             repo + "` " + login,
		"<" + repo + ">" + login:                       "<" + repo + "> " + login,
		repo + "\x01" + login:                          repo + " \x01" + login,
		repo + "\"\u89c1" + login:                      repo + "\" \u89c1" + login,
		"[t](" + repo + ")/../x":                       "[t](" + repo + ") /../x",
		"[t](" + repo + ")\\..\\x":                     "[t](" + repo + ") \\..\\x",
		"[t](" + repo + ")%2f..":                       "[t](" + repo + ") %2f..",
		"[t](" + repo + ")#x":                          "[t](" + repo + ") #x",
		"[t](" + repo + ");x=1":                        "[t](" + repo + "); x=1",
		"[t](" + item + ")&goto=x":                     "[t](" + item + ") &goto=x",
		"[t](" + wiki + ")?curid=1":                    "[t](" + wiki + ")? curid=1",
		wiki + "\"?curid=1":                            wiki + "\" ?curid=1",
		"https://en.wikipedia.org/wiki/User:\"a":       "https://en.wikipedia.org/wiki/User: \"a",
		"https://en.wikipedia.org/wiki/User_:`a":       "https://en.wikipedia.org/wiki/User_ :`a",
		"{\"url\":\"" + wiki + "\",\"n\":1}":           "{\"url\":\"" + wiki + "\" ,\"n\":1}",
		wiki + "\"" + strings.Repeat("a", 1<<14):       wiki + "\" " + strings.Repeat("a", 1<<14),
		wiki + "\"" + strings.Repeat("a", 30) + "](x)": wiki + "\" " + strings.Repeat("a", 30) + "] (x)",
	} {
		if got := plainMarks(text, true); got != want {
			t.Errorf("%q\n gives %q\n  want %q", text, got, want)
		} else if again := plainMarks(got, true); again != got {
			t.Errorf("%q\n gives %q\n  then %q", text, got, again)
		}
	}
	for _, text := range []string{
		"[t](" + repo + ").", "[t](" + repo + ")), then", "[t](" + repo + ") and", "[t](" + repo + ")\nand", "**[t](" + repo + ")**: a",
		"[t](" + repo + ")'s page", "[t](" + repo + ")\u2019s page", "[Tea](" + wiki + "_(x)).", "[Tea](" + wiki + ")?", "[t](" + repo + ")\u89c1\u3002",
		"\"" + wiki + "\", and", "(`" + wiki + "`)", "<" + wiki + ">.", "{\"url\": \"" + wiki + "\"}",
		"[" + repo + "](" + repo + ")", "[**" + repo + "**](" + repo + ")", "[1](" + wiki + ")[2](" + repo + ")", "|[a](" + repo + ")|[b](" + wiki + ")|",
		"[a](https://en.wikipedia.org/wiki/*) b",
	} {
		if got := plainMarks(text, true); got != text {
			t.Errorf("%q becomes %q", text, got)
		}
	}
}

// A text without a mark is shown at once: nothing waits but the sign that could begin one.
func TestWordsWithoutAMarkDoNotWait(t *testing.T) {
	for _, text := range []string{"The sky is blue. ", "a < b, ", "[1] and [2], ", "\u4f60\u597d\u3002", "x[1] = 2; "} {
		if got := plainMarks(text, false); got != text {
			t.Errorf("%q waits: %q", text, got)
		}
	}
}

// A miner writes up to the size of a deposit. Reading its marks takes a time that follows the length, not its square.
func TestTheMarksOfALongAnswer(t *testing.T) {
	for _, unit := range []string{"https://", "https://a", "![", "[", "](", "](https://", "](https://((((((", "<", "<img", "<https://a", "\\", "http:", "https://en.wikipedia.org/wiki/a ",
		"https://en.wikipedia.org/wiki/a\"", "[a](https://github.com/a/b)", "[a](https://github.com/a/b) "} {
		began := time.Now()
		plainMarks(strings.Repeat(unit, 256<<10/len(unit)), true)
		if spent := time.Since(began); spent > 8*time.Second {
			t.Errorf("256 KiB of %q take %s", unit, spent)
		}
	}
}

// The signs taken off the end of an address cost the same whatever they are. A miner can write thousands of ")", and each
// piece of its live words reads the text again.
func TestTheParenthesesAtTheEndOfAnAddress(t *testing.T) {
	least := func(end string) time.Duration {
		text := "https://en.wikipedia.org/wiki/" + strings.Repeat(end, 1900) + " "
		best := time.Hour
		for range 40 {
			began := time.Now()
			for range 5 {
				knownAddress(text, true)
			}
			best = min(best, time.Since(began))
		}
		return best
	}
	if dots, closed := least("."), least(")"); closed > 3*dots {
		t.Errorf("%s with dots, %s with parentheses", dots, closed)
	}
}
