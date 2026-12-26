package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func serveRelayFixture(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	base := relayTestTransport(t)
	base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				t.Error(err)
				return
			}
			rec := httptest.NewRecorder()
			handler(rec, req)
			resp := rec.Result()
			defer resp.Body.Close()
			resp.Close = true
			_ = resp.Write(server)
		}()
		return client, nil
	}
}

func TestListingRemembersSuffixRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var filtered, full, bodies atomic.Int32
		var supportsSuffix atomic.Bool
		serveRelayFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("suffix") != "" {
				filtered.Add(1)
				if supportsSuffix.Load() {
					fmt.Fprint(w, `{"req":["fresh__m"],"res":[]}`)
				} else {
					w.WriteHeader(400)
				}
				return
			}
			full.Add(1)
			const tag = `"whole-queue"`
			w.Header().Set("ETag", tag)
			if r.Header.Get("If-None-Match") == tag {
				w.WriteHeader(304)
				return
			}
			bodies.Add(1)
			fmt.Fprint(w, `{"req":["job__m","job__other"],"res":[]}`)
		})
		c := Client{URL: "http://localhost:80", ID: "m"}
		for i := 0; i < 3; i++ {
			d, err := c.ReadListing()
			if err != nil || !reflect.DeepEqual(d["req"], []any{"job__m"}) {
				t.Fatalf("fallback read %d: %v, %v", i, d, err)
			}
		}
		if filtered.Load() != 1 || full.Load() != 3 || bodies.Load() != 1 {
			t.Errorf("got %d suffix probes, %d full requests and %d full bodies", filtered.Load(), full.Load(), bodies.Load())
		}
		supportsSuffix.Store(true)
		time.Sleep(10 * time.Minute)
		d, err := c.ReadListing()
		if err != nil || !reflect.DeepEqual(d["req"], []any{"fresh__m"}) ||
			filtered.Load() != 2 || full.Load() != 3 {
			t.Fatalf("after the relay update: %v, %v, suffix=%d full=%d", d, err, filtered.Load(), full.Load())
		}
	})
}

func TestListingRevalidatesOnlyItsOwnURL(t *testing.T) {
	var sent atomic.Int32
	serveRelayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		const tag = `"miner-queue"`
		if r.URL.Query().Get("suffix") != "__m" {
			if got := r.Header.Get("If-None-Match"); got != "" {
				t.Errorf("another miner's URL received %q", got)
			}
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(304)
			return
		}
		sent.Add(1)
		fmt.Fprint(w, `{"req":["job__m"],"res":[]}`)
	})
	c := Client{URL: "http://localhost:80", ID: "m"}
	first, err := c.ReadListing()
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.ReadListing()
	if err != nil || sent.Load() != 1 || !reflect.DeepEqual(first, second) {
		t.Fatalf("revalidated queue: first=%v second=%v bodies=%d err=%v", first, second, sent.Load(), err)
	}
	first["req"].([]any)[0] = "changed by caller"
	third, err := c.ReadListing()
	if err != nil || !reflect.DeepEqual(second, third) {
		t.Fatalf("a caller changed the cached queue: %v, %v", third, err)
	}
	c.ID = "other"
	if got, err := c.ReadListing(); err == nil || got != nil {
		t.Fatalf("304 without a cached queue returned %v, %v", got, err)
	}
}

func TestFullListingSharesDeadlineWithSuffixProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probes, full atomic.Int32
		serveRelayTLS(t, true, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("suffix") != "" {
				probes.Add(1)
				time.Sleep(10 * time.Second)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			full.Add(1)
			w.Header().Set("Content-Length", "2097152")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		c := Client{URL: relayTLSURL, ID: "m"}
		for i := 1; i <= 2; i++ {
			start := time.Now()
			_, err := c.ReadListing()
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second ||
				probes.Load() != 1 || full.Load() != int32(i) {
				t.Fatalf("pass %d took %s with %d probes and %d full reads: %v", i, time.Since(start), probes.Load(), full.Load(), err)
			}
		}
	})
}

// The preference goes with a tag and to the miner's own list only, and only the relay's word counts as a wait.
func TestHoldListingAsksAndReadsThePreference(t *testing.T) {
	const tag = `"queue"`
	for _, tc := range []struct {
		name, applied  string
		seconds        int
		status, second int // of the suffix route, then of the second answer
		asked          string
		held           bool
	}{
		{"held", "wait=3", 3, 200, 304, "wait=3", true},
		{"changed", "wait=3", 3, 200, 200, "wait=3", true},
		{"older relay", "", 3, 200, 304, "wait=3", false},
		{"another preference", "respond-async", 3, 200, 304, "wait=3", false},
		{"not wanted", "wait=3", 0, 200, 304, "", false},
		{"full list", "wait=3", 3, 404, 304, "", false},
		{"failed", "wait=3", 3, 200, 503, "wait=3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			serveRelayFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("suffix") != "" && tc.status != 200 {
					w.WriteHeader(tc.status)
					return
				}
				asked = append(asked, r.Header.Get("Prefer"))
				if tc.applied != "" {
					w.Header().Set("Preference-Applied", tc.applied)
				}
				w.Header().Set("ETag", tag)
				if r.Header.Get("If-None-Match") == tag {
					w.WriteHeader(tc.second)
				}
				if r.Header.Get("If-None-Match") != tag || tc.second == 200 {
					fmt.Fprint(w, `{"req":["job__m"],"res":[]}`)
				}
			})
			c := Client{URL: "http://localhost:80", ID: "m"}
			if _, held, err := c.HoldListing(t.Context(), tc.seconds); err != nil || held {
				t.Fatalf("first list: held %v, %v", held, err)
			}
			d, held, err := c.HoldListing(t.Context(), tc.seconds)
			if held != tc.held || (err != nil) != (tc.second == 503) || err == nil && !reflect.DeepEqual(d["req"], []any{"job__m"}) {
				t.Fatalf("second list: %v, held %v, %v", d, held, err)
			}
			if want := []string{"", tc.asked}; !reflect.DeepEqual(asked, want) {
				t.Fatalf("preferences %q, want %q", asked, want)
			}
		})
	}
}

// A piece carries its token and nothing of the miner, and the word of a refusal comes back.
func TestPostPiece(t *testing.T) {
	serveRelayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/live/job__m" || string(body) != "frame" || r.ContentLength != 5 ||
			r.Header.Get("X-Dendra-Live") != "token" || r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("X-Dendra-Sig") != "" {
			t.Errorf("%s %s %q %v", r.Method, r.URL, body, r.Header)
		}
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":"pace"}`)
	})
	c := Client{URL: "http://localhost:80", ID: "m"}
	if status, word, err := c.PostPiece("job__m", "token", []byte("frame")); status != 429 || word != "pace" || err != nil {
		t.Fatalf("%d %q %v", status, word, err)
	}
}
