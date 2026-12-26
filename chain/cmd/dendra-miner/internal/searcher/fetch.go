package searcher

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// Agent is the name our requests carry: what the program is, and a page that says what it does and how to write to us. It is
// never a browser's.
const Agent = "DendraMiner (+https://docs.dendranetwork.com/web-search)"

const (
	bodyMax   = 1 << 20 // after decompression
	itemsMax  = 300     // of one list: the longest that is used, a forecast, has about 100
	headerMax = 64 << 10

	restDefault = time.Hour // after a refusal that names no time
	restCaptcha = 24 * time.Hour
	restMin     = time.Minute
	restMax     = 7 * 24 * time.Hour
)

// failure is why a source gave no answer. It holds no address: the address of a request holds the query.
type failure struct {
	why  websearch.Reason
	rest time.Duration // how long the source asked to be left alone, 0 if it did not refuse
}

func (f failure) Error() string { return "the source gave no answer: " + string(f.why) }

var errUnavailable = failure{why: websearch.ReasonUnavailable}

// newClient reaches the open sources through the door, and nothing else: the program has no network of its own. A nil roots
// takes the certificates of the image.
func newClient(door string, roots *x509.CertPool) (*http.Client, error) {
	socks, err := proxy.SOCKS5("unix", door, nil, nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: &http.Transport{ // no Proxy: a variable of the environment changes nothing
			DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
				return socks.(proxy.ContextDialer).DialContext(ctx, "tcp", address)
			},
			TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/1.1
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: headerMax,
		},
		// Searcher.fetch follows a redirect, so that each request is counted and has its receipt.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// page is an answer that has the form that was asked for.
type page struct {
	header http.Header
	body   []byte   // nil when the source says that nothing changed
	moved  *url.URL // where the same site has it now, instead of a body
}

// few is a list of an answer, read one item at a time and no further than itemsMax: a list of empty objects takes fifty
// times more room once read than in the answer.
type few[T any] []T

func (l *few[T]) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return errUnavailable
	}
	for len(*l) < itemsMax && d.More() {
		var one T
		if err := d.Decode(&one); err != nil {
			return err
		}
		*l = append(*l, one)
	}
	return nil
}

// Words of a page that wants a person to prove he is one. They are looked for in HTML only: no source we ask answers in HTML.
var challenge = regexp.MustCompile(`(?i)captcha|cf-chl|challenge-platform|are you (?:a )?(?:human|robot)|unusual traffic|just a moment`)

// get asks for one address of a source. want is "json" or "xml". It returns the page, or a failure.
func get(ctx context.Context, c *http.Client, address *url.URL, want string, header http.Header) (page, error) {
	req := (&http.Request{Method: http.MethodGet, URL: address, Host: address.Host, Header: http.Header{}}).WithContext(ctx)
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("User-Agent", Agent)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", map[string]string{"json": "application/json", "xml": "application/rss+xml, application/xml, text/xml"}[want])
	}
	resp, err := c.Do(req)
	if err != nil {
		return page{}, failed(ctx, err)
	}
	defer resp.Body.Close()
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	html := strings.Contains(kind, "html")
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyMax+1))
	if html && challenge.Match(body[:min(len(body), bodyMax)]) {
		return page{}, failure{websearch.ReasonRefused, restCaptcha}
	}
	switch code := resp.StatusCode; {
	case code == http.StatusForbidden || code == http.StatusTooManyRequests || code == http.StatusUnauthorized,
		code >= 500 && resp.Header.Get("Retry-After") != "":
		return page{}, failure{websearch.ReasonRefused, restAsked(resp.Header, time.Now())}
	case code == http.StatusNotModified:
		return page{header: resp.Header}, nil
	case code >= 300 && code < 400:
		to, err := resp.Location()
		if err != nil || to.Scheme != "https" || to.Host != address.Host || to.User != nil {
			return page{}, errUnavailable
		}
		return page{moved: to}, nil
	case code != http.StatusOK && code != http.StatusNonAuthoritativeInfo:
		return page{}, errUnavailable
	case err != nil:
		return page{}, failed(ctx, err)
	case len(body) > bodyMax || html || !strings.Contains(kind, want):
		return page{}, errUnavailable
	}
	return page{header: resp.Header, body: body}, nil
}

// failed keeps of an error only whether time ran out: the text of one holds the whole address.
func failed(ctx context.Context, err error) failure {
	var slow net.Error
	if ctx.Err() != nil || errors.As(err, &slow) && slow.Timeout() {
		return failure{why: websearch.ReasonTimeout}
	}
	return errUnavailable
}

// restAsked reads how long a source wants to be left alone, between a minute and a week. GitHub gives a time instead of a
// delay.
func restAsked(h http.Header, now time.Time) time.Duration {
	d := restDefault
	after := strings.TrimSpace(h.Get("Retry-After"))
	if n, err := strconv.ParseInt(after, 10, 32); err == nil && n >= 0 {
		d = time.Duration(n) * time.Second
	} else if at, err := http.ParseTime(after); err == nil {
		d = at.Sub(now)
	} else if at, err := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64); err == nil && h.Get("X-Ratelimit-Remaining") == "0" {
		d = time.Unix(at, 0).Sub(now)
	}
	return min(max(d, restMin), restMax)
}
