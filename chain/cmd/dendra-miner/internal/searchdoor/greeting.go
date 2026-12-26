package searchdoor

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"time"
)

// A TLS connection begins with a greeting that names the site for anyone to read. A site that shares its front with others answers for
// the name of the greeting, not for the one the door was asked for: the two must be the same.

const (
	greetingMax  = 16 << 10
	greetingTime = 5 * time.Second

	// hiddenName is the extension that carries a second, encrypted name (Encrypted Client Hello). The door cannot read it.
	hiddenName = 0xfe0d
)

var errGreeting = errors.New("the first bytes are not a TLS greeting")

type greeting struct {
	name   string // "" when it carries none
	hidden bool
	bytes  []byte // what was read, to send on
}

// recorder gives the bytes of a connection to the reader of the greeting, keeps them, and sends nothing back.
type recorder struct {
	net.Conn
	seen bytes.Buffer
	max  int
}

func (r *recorder) Read(b []byte) (int, error) {
	room := r.max - r.seen.Len()
	if room <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := r.Conn.Read(b[:min(len(b), room)])
	r.seen.Write(b[:n])
	return n, err
}
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) Close() error                { return nil }

// readGreeting reads the greeting in as many pieces as it comes, max bytes at most. The standard library reads it, as
// a server would, and is stopped before it answers.
func readGreeting(c net.Conn, max int) (greeting, error) {
	_ = c.SetReadDeadline(time.Now().Add(greetingTime))
	r := &recorder{Conn: c, max: min(max, greetingMax)}
	var g greeting
	read := false
	_ = tls.Server(r, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		read = true
		g.name, g.hidden = strings.ToLower(h.ServerName), slices.Contains(h.Extensions, hiddenName)
		return nil, errGreeting
	}}).Handshake()
	if !read {
		return greeting{}, errGreeting
	}
	g.bytes = r.seen.Bytes()
	return g, nil
}
