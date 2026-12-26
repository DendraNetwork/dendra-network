package searcher

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// repositories searches GitHub, without an account.
func (s *Searcher) repositories(ctx context.Context, q question) ([]websearch.Result, error) {
	address := &url.URL{Scheme: "https", Host: searchdoor.GitHub, Path: "/search/repositories", RawQuery: url.Values{"q": {q.text}, "per_page": {"5"}}.Encode()}
	p, err := s.fetch(ctx, github, q.job, address, "json", http.Header{"Accept": {"application/vnd.github+json"}, "X-Github-Api-Version": {"2022-11-28"}})
	if err != nil {
		return nil, err
	}
	var a struct {
		Items *few[struct {
			Name     string    `json:"full_name"`
			URL      string    `json:"html_url"`
			About    string    `json:"description"`
			Stars    int       `json:"stargazers_count"`
			Language string    `json:"language"`
			Pushed   time.Time `json:"pushed_at"`
		}] `json:"items"`
	}
	if json.Unmarshal(p.body, &a) != nil || a.Items == nil {
		return nil, errUnavailable
	}
	var out []websearch.Result
	for _, it := range *a.Items {
		facts := []string{fmt.Sprintf("%d stars on GitHub", it.Stars)}
		if it.Language != "" {
			facts = append(facts, "written in "+it.Language)
		}
		if !it.Pushed.IsZero() {
			facts = append(facts, "last change "+it.Pushed.UTC().Format("2 January 2006"))
		}
		out = append(out, websearch.Result{Title: it.Name, Address: it.URL, Text: it.About + "\n" + strings.Join(facts, ", ") + "."})
	}
	return out, nil
}

// stories searches the titles of Hacker News.
func (s *Searcher) stories(ctx context.Context, q question) ([]websearch.Result, error) {
	address := &url.URL{Scheme: "https", Host: searchdoor.HackerNews, Path: "/api/v1/search",
		RawQuery: url.Values{"query": {q.text}, "tags": {"story"}, "hitsPerPage": {"5"}}.Encode()}
	p, err := s.fetch(ctx, hackerNews, q.job, address, "json", nil)
	if err != nil {
		return nil, err
	}
	var a struct {
		Hits *few[struct {
			ID       string    `json:"objectID"`
			Title    string    `json:"title"`
			Text     string    `json:"story_text"`
			Points   int       `json:"points"`
			Comments int       `json:"num_comments"`
			At       time.Time `json:"created_at"`
		}] `json:"hits"`
	}
	if json.Unmarshal(p.body, &a) != nil || a.Hits == nil {
		return nil, errUnavailable
	}
	var out []websearch.Result
	for _, it := range *a.Hits {
		out = append(out, websearch.Result{Title: it.Title, Address: "https://news.ycombinator.com/item?id=" + url.QueryEscape(it.ID),
			Text: fmt.Sprintf("Hacker News, %s, %d points, %d comments.\n%s", it.At.UTC().Format("2 January 2006"), it.Points, it.Comments, websearch.OneLine(plainHTML(it.Text)))})
	}
	return out, nil
}
