package pseudonym

import (
	"bytes"
	"strings"
	"testing"
)

// The standard library's server diagnostics name the peer; none of that text may reach the writer.
func TestServerErrorLogDropsPeerAndText(t *testing.T) {
	var out bytes.Buffer
	l := ServerErrorLog(&out, "gateway")
	l.Printf("http: TLS handshake error from 203.0.113.9:51234: EOF")
	l.Printf("http: panic serving 198.51.100.4:4000: runtime error\ngoroutine 1 [running]:\nmain.handle(0xc000, \"SECRET-PROMPT\")")
	l.Printf("something else naming 192.0.2.77")
	got := out.String()
	for _, leak := range []string{"203.0.113.9", "198.51.100.4", "192.0.2.77", "SECRET-PROMPT", "51234", "goroutine"} {
		if strings.Contains(got, leak) {
			t.Errorf("the journal carries %q:\n%s", leak, got)
		}
	}
	for _, want := range []string{"TLS handshake error", "handler panic", "other diagnostic"} {
		if !strings.Contains(got, want) {
			t.Errorf("the class %q is not written:\n%s", want, got)
		}
	}
}

// A flood of one class writes one line a minute, not one line a failure.
func TestServerErrorLogIsRateLimitedPerClass(t *testing.T) {
	now := int64(1000)
	saved := nowFunc
	nowFunc = func() int64 { return now }
	defer func() { nowFunc = saved }()
	var out bytes.Buffer
	l := ServerErrorLog(&out, "relay")
	for i := 0; i < 50; i++ {
		l.Printf("http: TLS handshake error from 203.0.113.9:%d: EOF", i)
	}
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Fatalf("%d lines for one burst, want 1", n)
	}
	now += 61
	l.Printf("http: TLS handshake error from 203.0.113.9:1: EOF")
	if n := strings.Count(out.String(), "\n"); n != 2 {
		t.Fatalf("%d lines after the minute, want 2", n)
	}
}
