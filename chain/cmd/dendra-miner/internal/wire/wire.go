// Package wire holds the byte-level primitives every part of the miner shares: strict JSON objects, the
// integer readers for JSON fields, bounded HTTP and private atomic file writes.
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
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

func Text(v any) string { s, _ := v.(string); return s }

// Clip keeps up to n Unicode code points and replaces malformed input with the replacement character.
func Clip(s string, n int) string {
	r := []rune(s)
	return string(r[:min(len(r), n)])
}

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
		return uint64(x), true
	case uint64:
		return x, true
	default:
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

// Count reads a nonnegative counter or limit. Only an omitted field means zero.
func Count(d Object, key string) (int, error) {
	n, ok := ZeroUint(d, key)
	if !ok || n > math.MaxInt {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return int(n), nil
}

// OutputCap reads the client's limit on an answer. The job is already paid for, so a number written as 200.0 or
// -1 is read as every earlier kit read it; the miner and its jurors must find the same limit.
func OutputCap(d Object) (int, error) {
	if d["max_out"] == nil {
		return 0, nil
	}
	if n, ok := d["max_out"].(json.Number); ok {
		if f, err := n.Float64(); err == nil && math.Abs(f) < 1<<53 {
			return int(f), nil
		}
	}
	return Count(d, "max_out")
}

// Uint63 reads a required unsigned quantity that must fit in an int64.
func Uint63(v any) (int64, bool) {
	n, ok := UintValue(v)
	if !ok || n > math.MaxInt64 {
		return 0, false
	}
	return int64(n), true
}

// ZeroUint63 reads a proto3 quantity stored locally as an int64.
func ZeroUint63(d Object, key string) (int64, bool) {
	v, present := d[key]
	if !present {
		return 0, true
	}
	return Uint63(v)
}

// StatusHeight accepts both spellings of the node status and requires a positive block height.
func StatusHeight(d Object) *int64 {
	si, present := d["sync_info"]
	info := Obj(si)
	if !present || info != nil && len(info) == 0 {
		info = Obj(d["SyncInfo"])
	}
	h, ok := Uint63(info["latest_block_height"])
	if !ok || h == 0 {
		return nil
	}
	return &h
}

// Digest is the hexadecimal SHA-256 of b.
func Digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// MaxHTTPBody bounds engine replies and relay listings.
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
