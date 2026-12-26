package searcher

import (
	"bytes"
	"context"
	"encoding/xml"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

const (
	feedTime  = 30 * time.Minute
	feedItems = 40 // the last stories: the rest of the feed is not read
	feedDepth = 20 // tags inside tags
)

type feedItem struct {
	Title string `xml:"title"`
	Link  string `xml:"link"`
	Date  string `xml:"pubDate"`
	Text  string `xml:"description"`
}

// keptFeed is the feed of one edition, kept for 30 minutes: the site asks that a feed is not read again and again.
type keptFeed struct {
	until time.Time
	items []feedItem
}

var htmlTag = regexp.MustCompile(`<[^>]*>`)

func plainHTML(s string) string { return html.UnescapeString(htmlTag.ReplaceAllString(s, " ")) }

// worldNews looks in the last stories of Global Voices, in the question's language when there is such an edition.
func (s *Searcher) worldNews(ctx context.Context, q question) ([]websearch.Result, error) {
	items, err := s.feed(ctx, q.job, searchdoor.GlobalVoices(q.lang))
	if err != nil {
		return nil, err
	}
	var texts []string
	byText := map[string]websearch.Result{}
	for _, it := range items {
		title, text := websearch.OneLine(plainHTML(it.Title)), websearch.OneLine(plainHTML(it.Text))
		if at, err := time.Parse(time.RFC1123Z, strings.TrimSpace(it.Date)); err == nil {
			text = at.UTC().Format("2 January 2006") + ". " + text
		}
		key := title + "\n" + text
		texts = append(texts, key)
		byText[key] = websearch.Result{Title: title, Address: strings.TrimSpace(it.Link), Text: text}
	}
	var out []websearch.Result
	for _, key := range matching(texts, q.words, 3) {
		out = append(out, byText[key])
	}
	return out, nil
}

func (s *Searcher) feed(ctx context.Context, job, host string) ([]feedItem, error) {
	s.mu.Lock()
	kept := s.feeds[host]
	s.mu.Unlock()
	if s.now().Before(kept.until) {
		return kept.items, nil
	}
	p, err := s.fetch(ctx, globalVoices, job, &url.URL{Scheme: "https", Host: host, Path: "/feed/"}, "xml", http.Header{})
	if err != nil {
		return nil, err
	}
	items, err := readFeed(p.body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.feeds[host] = keptFeed{s.now().Add(feedTime), items}
	s.mu.Unlock()
	return items, nil
}

// shallow stops at tags deep inside others: a decoder keeps every one that is open.
type shallow struct {
	*xml.Decoder
	depth int
}

func (s *shallow) Token() (xml.Token, error) {
	t, err := s.Decoder.Token()
	switch t.(type) {
	case xml.StartElement:
		if s.depth++; s.depth > feedDepth {
			return nil, errUnavailable
		}
	case xml.EndElement:
		s.depth--
	}
	return t, err
}

// readFeed reads the first items of a feed, one at a time: a feed of a million empty ones must not fill the memory.
func readFeed(body []byte) (items []feedItem, err error) {
	inner := xml.NewDecoder(bytes.NewReader(body))
	inner.Strict, inner.Entity = false, xml.HTMLEntity
	d := xml.NewTokenDecoder(&shallow{Decoder: inner})
	for len(items) < feedItems {
		t, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errUnavailable
		}
		if start, ok := t.(xml.StartElement); ok && start.Name.Local == "item" {
			var one feedItem
			if d.DecodeElement(&one, &start) != nil {
				return nil, errUnavailable
			}
			items = append(items, one)
		}
	}
	if len(items) == 0 {
		return nil, errUnavailable
	}
	return items, nil
}
