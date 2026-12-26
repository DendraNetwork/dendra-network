package searchdoor

import (
	"bytes"
	"errors"
	"io"
	"strings"
)

// The answers of SOCKS5 (RFC 1928) that the door gives.
const (
	socksOpen       = 0
	socksNotAllowed = 2
	socksNoAnswer   = 4
	socksNoCommand  = 7
	socksNoAddress  = 8 // a raw address: the door takes names only
)

var errNotSocks = errors.New("the first bytes are not a SOCKS5 request")

// readRequest reads whom the caller wants, and not one byte more. It returns the host in small letters, or the answer that
// refuses it.
func readRequest(c io.ReadWriter) (host string, refusal byte, err error) {
	b := make([]byte, 257)
	if _, err := io.ReadFull(c, b[:2]); err != nil || b[0] != 5 {
		return "", 0, errNotSocks
	}
	methods := b[2 : 2+int(b[1])]
	if _, err := io.ReadFull(c, methods); err != nil {
		return "", 0, errNotSocks
	}
	if !bytes.Contains(methods, []byte{0}) { // no password is ever asked
		_, _ = c.Write([]byte{5, 0xff})
		return "", 0, errNotSocks
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return "", 0, err
	}
	if _, err := io.ReadFull(c, b[:4]); err != nil || b[0] != 5 {
		return "", 0, errNotSocks
	}
	if b[1] != 1 {
		return "", socksNoCommand, nil
	}
	if b[3] != 3 {
		return "", socksNoAddress, nil
	}
	if _, err := io.ReadFull(c, b[:1]); err != nil {
		return "", 0, errNotSocks
	}
	n := int(b[0])
	if _, err := io.ReadFull(c, b[:n+2]); err != nil {
		return "", 0, errNotSocks
	}
	if port := int(b[n])<<8 | int(b[n+1]); port != 443 {
		return "", socksNotAllowed, nil
	}
	return strings.ToLower(string(b[:n])), socksOpen, nil
}

func reply(c io.Writer, code byte) error {
	_, err := c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}
