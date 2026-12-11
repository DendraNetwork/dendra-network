// Package pseudonym holds the building blocks of pseudonymous use of Dendra, written once so that
// the gateway, the relay and the device client share them: a scrubbed diagnostic log, fixed-step
// padding of sealed requests, one signing key per job, a SOCKS5 dialer (Tor included), and blind
// tokens for payments that the issuer cannot link to the purchase.
//
// Nothing in this package opens a file or a socket by itself except the dialer, whose address the
// caller names.
package pseudonym

import (
	"io"
	"log"
	"strings"
	"sync"
)

// ServerErrorLog is the logger an http.Server writes its own diagnostics to. The standard library
// writes them to stderr by default, and they name the peer ("http: TLS handshake error from
// 203.0.113.9:51234", "http: panic serving 203.0.113.9:51234: ...", followed by a stack that can
// hold request bytes). Here each message is reduced to a fixed class: the text and the peer are
// dropped, so no address and no request content reaches a journal through this path.
//
// A class is written at most once per minute, so a flood of failing handshakes cannot fill a disk.
func ServerErrorLog(w io.Writer, tag string) *log.Logger {
	return log.New(&scrubWriter{w: w, tag: tag, now: nowFunc}, "", 0)
}

type scrubWriter struct {
	mu   sync.Mutex
	w    io.Writer
	tag  string
	now  func() int64
	last map[string]int64
}

// classOf maps a diagnostic of net/http to one fixed word. An unknown message is "other": its text
// is never echoed, because it is the text that names the peer.
func classOf(msg string) string {
	switch {
	case strings.Contains(msg, "TLS handshake error"):
		return "TLS handshake error"
	case strings.Contains(msg, "panic serving"):
		return "handler panic"
	case strings.Contains(msg, "Accept error"):
		return "accept error"
	}
	return "other diagnostic"
}

func (s *scrubWriter) Write(p []byte) (int, error) {
	class := classOf(string(p))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[string]int64{}
	}
	now := s.now()
	if t, ok := s.last[class]; ok && now-t < 60 {
		return len(p), nil
	}
	s.last[class] = now
	_, err := io.WriteString(s.w, "["+s.tag+"] http server: "+class+" (details withheld: they name the peer)\n")
	return len(p), err
}
