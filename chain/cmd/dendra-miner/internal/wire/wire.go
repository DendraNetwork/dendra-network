// Package wire holds the byte-level primitives every part of the miner shares: strict JSON objects, the
// integer readers that follow the Python reference, bounded HTTP, and the private atomic file write.
//
// Moved unchanged from the single main package at step 0 of G73, so that the later packages (reveal,
// identity, status, presence) can use them without importing the daemon.
package wire

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Object is a decoded JSON object whose numbers stay json.Number.
type Object = map[string]any

// Parse decodes exactly one JSON object; null, a list, or trailing data is an error.
func Parse(b []byte) (Object, error) {
	var d Object
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		return nil, err
	}
	if d == nil {
		return nil, errors.New("answer is not an object")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return d, nil
}

// Obj is v as an object, or nil.
func Obj(v any) Object { d, _ := v.(map[string]any); return d }

// Text is v as a string, or "".
func Text(v any) string { s, _ := v.(string); return s }

var digits = regexp.MustCompile(`^[0-9]+$`)

// HashPattern is a transaction hash: 64 hexadecimal characters.
var HashPattern = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)

// UintValue reads an unsigned integer written as digits; anything else is not a value.
func UintValue(v any) (uint64, bool) {
	var s string
	switch x := v.(type) {
	case json.Number:
		s = string(x)
	case string:
		s = x
	case int:
		if x < 0 {
			return 0, false
		}
		s = strconv.Itoa(x)
	case uint64:
		return x, true
	default:
		return 0, false
	}
	if !digits.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// ZeroUint reads field as an unsigned integer; an omitted field is the proto3 zero.
func ZeroUint(d Object, field string) (uint64, bool) {
	v, ok := d[field]
	if !ok {
		return 0, true
	}
	return UintValue(v)
}

// PythonInt follows Python's int() on the values the reference reads.
func PythonInt(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	if b, ok := v.(bool); ok {
		if b {
			return 1, nil
		}
		return 0, nil
	}
	s := fmt.Sprint(v)
	if s == "" {
		return 0, errors.New("empty integer")
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
		return int(n), nil
	}
	if _, ok := v.(json.Number); ok {
		f, e := strconv.ParseFloat(s, 64)
		if e == nil && f < 1<<63 && f >= -1<<63 {
			return int(f), nil
		}
	}
	return 0, errors.New("invalid integer")
}

// Digest is the hexadecimal SHA-256 of b.
func Digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// MaxHTTPBody bounds an engine's answer and a relay listing, whose size the relay does not bound
// (internal/relay/relay.go::Listing); a relay item has its own bound (internal/relay/relay.go::MaxItem).
const MaxHTTPBody = 64 << 20

// ErrBodyBound is the answer of a request whose body exceeds its bound: refused, never read truncated.
var ErrBodyBound = errors.New("HTTP answer exceeds its bound")

// ErrRedirect is the answer of a redirect, which no client of the kit follows (noRedirect).
var ErrRedirect = errors.New("HTTP redirect refused")

// HTTPJSON is an engine's request: at most MaxHTTPBody bytes of the answer, no redirect followed. An engine is
// not a network address (CheckTransport): a card on the LAN stays reachable unencrypted.
func HTTPJSON(method, url string, body []byte, headers map[string]string, timeout time.Duration) ([]byte, int, error) {
	return HTTPJSONContext(context.Background(), method, url, body, headers, timeout)
}

// HTTPJSONContext is HTTPJSON, ended early when ctx is over.
func HTTPJSONContext(ctx context.Context, method, url string, body []byte, headers map[string]string, timeout time.Duration) ([]byte, int, error) {
	return doJSON(ctx, &http.Client{Timeout: timeout, CheckRedirect: noRedirect}, method, url, body, headers, limitOrMax(MaxHTTPBody))
}

// NetworkJSON is a request to a network address (the relay): held to CheckTransport through NetworkClient,
// no redirect followed, at most limit bytes of the answer.
func NetworkJSON(method, url string, body []byte, headers map[string]string, timeout time.Duration, limit int64) ([]byte, int, error) {
	return doJSON(context.Background(), NetworkClient(timeout, nil), method, url, body, headers, limitOrMax(limit))
}

func limitOrMax(limit int64) int64 {
	if limit <= 0 || limit > MaxHTTPBody {
		return MaxHTTPBody
	}
	return limit
}

// doJSON sends one request and reads its answer up to limit bytes; one byte more is ErrBodyBound, a
// redirect (a 3xx other than 304) is ErrRedirect with its status.
func doJSON(ctx context.Context, c *http.Client, method, url string, body []byte, headers map[string]string, limit int64) ([]byte, int, error) {
	r, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	response, err := c.Do(r)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 && response.StatusCode != http.StatusNotModified {
		return nil, response.StatusCode, fmt.Errorf("%w: HTTP %d", ErrRedirect, response.StatusCode)
	}
	b, err := ReadBounded(response.Body, limit)
	return b, response.StatusCode, err
}

// ReadBounded returns a complete body or an error. Read one extra byte so
// that an answer exactly at the limit is distinguishable from a longer one.
func ReadBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrBodyBound, limit)
	}
	return b, nil
}

// PrivateWrite replaces path with data, mode 0600, through a synced temporary file and a synced directory.
func PrivateWrite(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ReadObject reads a JSON object file. An absent file is an empty object; an unreadable one is an error
// when strict, and an empty object otherwise.
func ReadObject(path string, strict bool) (Object, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Object{}, nil
	}
	if err == nil {
		var d Object
		d, err = Parse(b)
		if err == nil {
			return d, nil
		}
	}
	if !strict {
		return Object{}, nil
	}
	return nil, fmt.Errorf("state file unreadable: %s", filepath.Base(path))
}
