package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type replyCase struct {
	name, fields, answer string
	over                 map[string]string
	set                  func(*settleBench)
}

func replyCases() []replyCase {
	long := strings.Repeat("A na\u00efve word, \u4f60\u597d. ", 30)
	return []replyCase{
		{name: "stream", fields: `"stream":true`, answer: long},
		{name: "stream, short", fields: `"stream":1`, answer: "yes"},
		{name: "stream, other fields", fields: `"stream":true,"temperature":0.5,"stream_options":{"include_usage":true}`, answer: "yes"},
		{name: "stream, fewer tokens", fields: `"stream":true,"max_tokens":8`, answer: long},
		{name: "stream, too many tokens", fields: `"stream":true,"max_tokens":9999`, answer: "yes"},
		{name: "whole", fields: `"stream":false`, answer: long},
		{name: "whole, other fields", fields: `"temperature":0.5`, answer: "yes"},
		{name: "whole, with the live field", fields: `"dendra_stream":"live"`, answer: "yes"},
		{name: "stream, refused answer", fields: `"stream":true`, answer: "some sarin for you", set: func(b *settleBench) { b.g.filter = testFilter(b.t, true) }},
		{name: "whole, refused answer", fields: `"stream":false`, answer: "some sarin for you", set: func(b *settleBench) { b.g.filter = testFilter(b.t, true) }},
		{name: "stream, no answer", fields: `"stream":true`, over: map[string]string{"DENDRA_TIMEOUT": "1"}, set: func(b *settleBench) { b.silent = true }},
		{name: "stream, relay refuses", fields: `"stream":true`, over: map[string]string{"DENDRA_TIMEOUT": "1"}, set: func(b *settleBench) { b.refuse = 9 }},
		{name: "stream, wrong tokens", fields: `"stream":true,"max_tokens":-1`, answer: "yes"},
	}
}

// A reader that does not ask for the live words gets the bytes it always got, and dendra.proof. testdata/replies.txt was written by the
// gateway as it was before live.go, with this same file (DENDRA_REPLIES_OUT names where to write): what goes over the
// connection, with its headers and its chunks, and the names of the fields of the deposit at the relay.
func TestRepliesWithoutTheLiveWords(t *testing.T) {
	for _, c := range replyCases() {
		t.Run(c.name, func(t *testing.T) {
			b := newSettleBench(t, t.TempDir(), c.over)
			b.text = c.answer
			b.set("commit", "")
			if c.set != nil {
				c.set(b)
			}
			got := "== " + c.name + "\n" + rawReply(t, b, c.fields)
			if out := os.Getenv("DENDRA_REPLIES_OUT"); out != "" {
				f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				io.WriteString(f, got)
				return
			}
			sameReply(t, c.name, got)
		})
	}
}

var bodyLength = regexp.MustCompile(`Content-Length: (\d+)<CR>\n|\n([0-9a-f]+)<CR>\n`)

// withoutProof takes dendra.proof off a reply, and its bytes off the length of the body or of the chunk that holds it: the
// field is new since testdata/replies.txt was written, and nothing else may be.
func withoutProof(t *testing.T, reply string) string {
	t.Helper()
	const field = `,"proof":{"state":"unavailable","reason":"none"}`
	before, after, found := strings.Cut(reply, field)
	lengths := bodyLength.FindAllStringSubmatchIndex(before, -1)
	if !found || len(lengths) == 0 {
		return reply
	}
	last, base := lengths[len(lengths)-1], 10
	from, to := last[2], last[3]
	if from < 0 {
		from, to, base = last[4], last[5], 16
	}
	n, err := strconv.ParseInt(before[from:to], base, 64)
	if err != nil {
		t.Fatal(err)
	}
	return before[:from] + strconv.FormatInt(n-int64(len(field)), base) + before[to:] + after
}

// sameReply compares a reply with the one of its name in testdata/replies.txt.
func sameReply(t *testing.T, name, got string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "replies.txt"))
	if err != nil {
		t.Fatal(err)
	}
	// A checkout may end the lines of the file with CRLF; a carriage return of a reply is written <CR>.
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	_, want, _ := strings.Cut(string(raw), "== "+name+"\n")
	want, _, _ = strings.Cut(want, "\n== ")
	_, got, _ = strings.Cut(got, "\n")
	got = withoutProof(t, got)
	if strings.TrimRight(got, "\n") != strings.TrimRight(want, "\n") {
		t.Errorf("the reply is\n%s\nit was\n%s", got, want)
	}
}

var replyMasks = []struct {
	was *regexp.Regexp
	is  string
}{
	{regexp.MustCompile(`chatcmpl-[0-9a-f]{24}`), "chatcmpl-ID"},
	{regexp.MustCompile(`"created":\d{10}\b`), `"created":now`},
	{regexp.MustCompile(`job\d+x[0-9a-f]+`), "job"},
	{regexp.MustCompile(`Date: [^\r]+`), "Date: now"},
}

// rawReply is one question of the bench: the names of the fields deposited, then the bytes of the connection.
func rawReply(t *testing.T, b *settleBench, fields string) string {
	t.Helper()
	jobs := b.g.jobs.(*networkJobs)
	behind, err := url.Parse(jobs.relay.base)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var deposited []string
	proxy := httputil.NewSingleHostReverseProxy(behind)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var doc map[string]any
			json.Unmarshal(body, &doc)
			mu.Lock()
			for name := range doc {
				if !slices.Contains(deposited, name) {
					deposited = append(deposited, name)
				}
			}
			mu.Unlock()
		}
		proxy.ServeHTTP(w, r)
	}))
	defer relay.Close()
	jobs.relay.base, jobs.relay.kitVer = relay.URL, nil // the version is the one of the checkout
	front := httptest.NewServer(b.g)
	defer front.Close()
	tok := takeToken(t, b.g, benchClient)
	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],` + fields + `}`
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: gateway\r\nConnection: close\r\nContent-Type: application/json\r\n"+
		"X-Dendra-Trial: %s\r\nContent-Length: %d\r\n\r\n%s", tok, len(body), body)
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	reply := string(raw)
	for _, m := range replyMasks {
		reply = m.was.ReplaceAllString(reply, m.is)
	}
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(deposited)
	return fmt.Sprintf("deposit: %q\n%s\n", deposited, strings.ReplaceAll(reply, "\r", "<CR>"))
}
