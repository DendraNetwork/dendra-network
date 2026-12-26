package searcher

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

type wikiPage struct {
	Index     int    `json:"index"`
	Title     string `json:"title"`
	Extract   string `json:"extract"`
	URL       string `json:"canonicalurl"`
	PageProps struct {
		Disambiguation *string `json:"disambiguation"`
	} `json:"pageprops"`
	Revisions few[struct { // none when the page does not exist
		Slots struct {
			Main struct {
				Content string `json:"content"`
			} `json:"main"`
		} `json:"slots"`
	}] `json:"revisions"`
}

// wikiAnswer is the part of the API's answer that is read. The API gives its errors with the code 200.
type wikiAnswer struct {
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
	Query struct {
		Pages few[wikiPage] `json:"pages"`
	} `json:"query"`
}

func (s *Searcher) wiki(ctx context.Context, job, host string, query url.Values) (wikiAnswer, error) {
	query.Set("action", "query")
	query.Set("format", "json")
	query.Set("formatversion", "2")
	address := &url.URL{Scheme: "https", Host: host, Path: "/w/api.php", RawQuery: query.Encode()}
	p, err := s.fetch(ctx, wikipedia, job, address, "json", nil)
	var a wikiAnswer
	if err != nil {
		return a, err
	}
	if json.Unmarshal(p.body, &a) != nil {
		return a, errUnavailable
	}
	if a.Error != nil {
		if a.Error.Code == "ratelimited" || a.Error.Code == "maxlag" {
			return a, s.refusedBy(wikipedia, restAsked(p.header, s.now()))
		}
		return a, errUnavailable
	}
	return a, nil
}

// encyclopedia searches the Wikipedia of the question's language, then the English one when the first gave fewer than two
// pages.
func (s *Searcher) encyclopedia(ctx context.Context, q question) ([]websearch.Result, error) {
	host := searchdoor.Wikipedia(q.lang)
	found, err := s.wikiSearch(ctx, q, host)
	if english := searchdoor.Wikipedia("en"); host != english && len(found) < enough {
		more, errEnglish := s.wikiSearch(ctx, q, english)
		found = append(found, more...)
		if err == nil {
			err = errEnglish
		}
	}
	if len(found) > 0 {
		err = nil
	}
	return found, err // nothing in one and no answer from the other is a failure: a page may be missed
}

func (s *Searcher) wikiSearch(ctx context.Context, q question, host string) ([]websearch.Result, error) {
	a, err := s.wiki(ctx, q.job, host, url.Values{"generator": {"search"}, "gsrsearch": {q.text}, "gsrlimit": {"4"}, "prop": {"extracts|info|pageprops"},
		"exintro": {"1"}, "explaintext": {"1"}, "exchars": {"500"}, "exlimit": {"4"}, "inprop": {"url"}, "ppprop": {"disambiguation"}})
	if err != nil {
		return nil, err
	}
	pages := a.Query.Pages
	slices.SortStableFunc(pages, func(a, b wikiPage) int { return a.Index - b.Index })
	var out []websearch.Result
	for _, p := range pages {
		// A page that only lists the meanings of a word tells nothing.
		if p.PageProps.Disambiguation == nil && p.Extract != "" {
			out = append(out, websearch.Result{Title: p.Title, Address: p.URL, Text: p.Extract})
		}
	}
	return out, nil
}

var (
	wikiComment = regexp.MustCompile(`(?s)<!--.*?-->|<ref[^>]*/>|<ref.*?</ref>`)
	wikiSource  = regexp.MustCompile(`\[https?://\S+\s*([^\]]*)\]`)
	wikiLink    = regexp.MustCompile(`\[\[(?:[^\]|]*\|)?([^\]|]*)\]\]`)
)

// currentEvents reads the pages that Wikipedia's editors write for each day, in English only: today and the two days before.
// Each line is an event, with the newspaper that told it.
func (s *Searcher) currentEvents(ctx context.Context, q question) ([]websearch.Result, error) {
	today := s.now().UTC()
	var titles []string
	for back := range 3 {
		titles = append(titles, "Portal:Current events/"+today.AddDate(0, 0, -back).Format("2006 January 2"))
	}
	a, err := s.wiki(ctx, q.job, searchdoor.Wikipedia("en"), url.Values{"titles": {strings.Join(titles, "|")}, "prop": {"info|revisions"},
		"inprop": {"url"}, "rvprop": {"content"}, "rvslots": {"main"}})
	if err != nil {
		return nil, err
	}
	var out []websearch.Result
	for back, title := range titles {
		for _, p := range a.Query.Pages {
			if p.Title != title || len(p.Revisions) == 0 {
				continue
			}
			if events := matching(eventLines(p.Revisions[0].Slots.Main.Content), q.words, 4); len(events) > 0 {
				out = append(out, websearch.Result{Title: "Events of " + today.AddDate(0, 0, -back).Format("Monday 2 January 2006"), Address: p.URL,
					Text: strings.Join(events, "\n")})
			}
		}
	}
	return out, nil
}

// eventLines are the plain sentences of a day's page: the lines of its lists that say what happened, not the subjects above
// them.
func eventLines(text string) (out []string) {
	for line := range strings.SplitSeq(withoutTemplates(wikiComment.ReplaceAllString(text, "")), "\n") {
		if !strings.HasPrefix(line, "*") {
			continue
		}
		line = wikiSource.ReplaceAllString(strings.Trim(line, "* "), "$1")
		line = strings.NewReplacer("'''", "", "''", "").Replace(wikiLink.ReplaceAllString(line, "$1"))
		if line = websearch.OneLine(line); strings.Contains(line, ". ") || strings.HasSuffix(line, ".") || strings.HasSuffix(line, ")") {
			out = append(out, line)
		}
	}
	return out
}

// withoutTemplates removes every {{ }}, with what it holds, in one pass: anyone can write a page with thousands of them one
// inside the other. One that is never closed is text.
func withoutTemplates(text string) string {
	out := make([]byte, 0, len(text))
	var open []int // where the templates that are not closed yet begin in out
	for i := 0; i < len(text); i++ {
		switch {
		case strings.HasPrefix(text[i:], "{{"):
			open = append(open, len(out))
			out = append(out, "{{"...)
			i++
		case len(open) > 0 && strings.HasPrefix(text[i:], "}}"):
			out, open = out[:open[len(open)-1]], open[:len(open)-1]
			i++
		default:
			out = append(out, text[i])
		}
	}
	return string(out)
}

func (s *Searcher) now() time.Time { return s.pace.now() }
