package account

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const addr = "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2"

var at = time.Date(2026, 12, 3, 21, 15, 0, 0, time.UTC)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// service answers with status and body, and records the body it received.
func service(t *testing.T, status int, body string, got *string) *Client {
	t.Helper()
	hc := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return w.Result(), nil
		}
		b, _ := io.ReadAll(r.Body)
		if got != nil {
			*got = string(b)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return w.Result(), nil
	})}
	return &Client{URL: "https://accounts.example.invalid/account/v1/open", HTTP: hc, Now: func() time.Time { return at }}
}

// Each answer of the contract has its own state and its own next step.
func TestOpenEachAnswerOfTheContract(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	cases := []struct {
		name         string
		status       int
		body, state  string
		retry        time.Time
		lineContains string
	}{
		{"opened", 200, `{"txhash":"` + hash + `","amount_udndr":1}`, Opened, time.Time{}, "opened this machine's account"},
		{"already exists", 409, `{"error":"already_exists"}`, Exists, time.Time{}, "already knows"},
		{"daily cap", 429, `{"error":"daily_cap"}`, DailyCap, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), "connection or the network reached its daily limit. This machine asks again at 00:00 UTC, in 2h45m"},
		{"bad address", 400, `{"error":"bad_address"}`, BadAddress, time.Time{}, "refused this machine's address"},
		{"unavailable", 503, `{"error":"unavailable"}`, Unavailable, at.Add(RetryLater), "unavailable for now"},
		{"an error under another status", 500, `{"error":"daily_cap"}`, Unread, at.Add(RetryLater), "does not name"},
		{"an unknown error", 429, `{"error":"slow_down"}`, Unread, at.Add(RetryLater), "does not name"},
		{"no JSON", 502, `<html>bad gateway</html>`, Unread, at.Add(RetryLater), "without the JSON"},
		{"200 without a hash", 200, `{"amount_udndr":1}`, Unread, at.Add(RetryLater), "without a transaction hash"},
		{"200 with a short hash", 200, `{"txhash":"abcd"}`, Unread, at.Add(RetryLater), "without a transaction hash"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var sent string
			cl := service(t, c.status, c.body, &sent)
			r := cl.Open(context.Background(), addr)
			if r.State != c.state || !r.RetryAt.Equal(c.retry) || !strings.Contains(r.Line, c.lineContains) {
				t.Fatalf("%+v", r)
			}
			var body map[string]string
			if json.Unmarshal([]byte(sent), &body) != nil || len(body) != 1 || body["address"] != addr {
				t.Fatalf("the body sent is %q", sent)
			}
			if c.state == Opened && r.TxHash != strings.ToUpper(hash) {
				t.Fatalf("hash %q", r.TxHash)
			}
		})
	}
}

// A service that cannot be reached, or an unencrypted address of a remote host, is never a pass.
func TestOpenUnreachableOrInClear(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	r := (&Client{URL: url, Now: func() time.Time { return at }}).Open(context.Background(), addr)
	if r.State != Unread || !r.RetryAt.Equal(at.Add(RetryLater)) {
		t.Fatalf("unreachable: %+v", r)
	}
	r = (&Client{URL: "http://accounts.example.com/account/v1/open"}).Open(context.Background(), addr)
	if r.State != BadAddress || !r.RetryAt.IsZero() {
		t.Fatalf("unencrypted address: %+v", r)
	}
}

func TestNextUTCDay(t *testing.T) {
	for in, want := range map[time.Time]time.Time{
		time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC):                 time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC):                     time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 23, 30, 0, 0, time.FixedZone("x", -3600)): time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
	} {
		if got := NextUTCDay(in); !got.Equal(want) {
			t.Errorf("NextUTCDay(%s) = %s, want %s", in, got, want)
		}
	}
}
