package selftest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// -- The integer readers, each with the Python rule it follows ---------------------------------------------

func pySpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// pyIntText is Python's int() of a string: surrounding whitespace ignored, an optional sign, ASCII digits
// with single underscores between them. Python also reads the other Unicode decimal digits; this does not.
func pyIntText(s string) (int64, bool) {
	s = strings.TrimFunc(s, pySpace)
	body := strings.TrimLeft(s, "+-")
	if len(s)-len(body) > 1 || body == "" || body[0] == '_' || body[len(body)-1] == '_' || strings.Contains(body, "__") {
		return 0, false
	}
	for _, r := range body {
		if (r < '0' || r > '9') && r != '_' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s[:len(s)-len(body)]+strings.ReplaceAll(body, "_", ""), 10, 64)
	return n, err == nil
}

// whole is Python's `isinstance(v, int) and not isinstance(v, bool)` on a decoded JSON value: an integer
// literal, never a float literal, a string or a boolean.
func whole(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := strconv.ParseInt(string(n), 10, 64)
	return i, err == nil
}

// count is miner_selftest.py::_count: a whole number of at least zero, or not read.
func count(v any) (int64, bool) {
	n, ok := whole(v)
	if !ok || n < 0 {
		return 0, false
	}
	return n, true
}

// pyInt is Python's int(v) on a decoded JSON value: a boolean is 0 or 1, a float literal is truncated, a
// string is read as int() reads it, null and anything else are refused.
func pyInt(v any) (int64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		if n, ok := whole(x); ok {
			return n, nil
		}
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 1<<63 {
			return 0, fmt.Errorf("invalid literal for int(): %s", x)
		}
		return int64(math.Trunc(f)), nil
	case string:
		if n, ok := pyIntText(x); ok {
			return n, nil
		}
		return 0, fmt.Errorf("invalid literal for int(): %q", x)
	}
	return 0, fmt.Errorf("int() argument is %T", v)
}

// truthy is Python's truth value of a decoded JSON value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err != nil || f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// paramInt is final_season_chain.py::param_int: proto3 omits a zero field, so absent is 0; a present value
// that int() refuses is a reading that failed.
func paramInt(p wire.Object, key string) (int64, error) {
	v, ok := p[key]
	if !ok {
		return 0, nil
	}
	n, err := pyInt(v)
	if err != nil {
		return 0, fmt.Errorf("param %s=%v is not an integer", key, v)
	}
	return n, nil
}

// -- The documents, each with its zero policy ------------------------------------------------------------

// statusFields is miner_selftest.py::status_fields: (height, catching_up) of a CometBFT /status result,
// each nil when absent or not of its type. Not proto3: CometBFT writes both on every answer.
func statusFields(res any) (*int64, *bool) {
	si := wire.Obj(wire.Obj(res)["sync_info"])
	if si == nil {
		return nil, nil
	}
	var height *int64
	switch h := si["latest_block_height"].(type) {
	case string:
		if n, ok := pyIntText(h); ok {
			height = &n
		}
	case json.Number:
		if n, ok := whole(h); ok {
			height = &n
		}
	}
	var cu *bool
	if b, ok := si["catching_up"].(bool); ok {
		cu = &b
	}
	return height, cu
}

// minerRecord is the record of `dendrad query jobs get-miner --output json` (miner_selftest.py::miner_fields).
type minerRecord struct {
	Operator, VRFPubkey, EncPubkey string
	Stake                          int64
}

func pyStr(v any) string {
	if !truthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// minerFields is miner_selftest.py::miner_fields, or nil when the answer is not a miner record. proto3: an
// absent string is "", an absent number 0.
func minerFields(doc any) *minerRecord {
	rec := wire.Obj(wire.Obj(doc)["miner"])
	if rec == nil {
		return nil
	}
	var stake int64
	if v := rec["stake"]; truthy(v) {
		n, err := pyInt(v)
		if err != nil {
			return nil
		}
		stake = n
	}
	return &minerRecord{Operator: pyStr(rec["operator"]), VRFPubkey: pyStr(rec["vrf_pubkey"]),
		EncPubkey: pyStr(rec["enc_pubkey"]), Stake: stake}
}

// capacityFlags is miner_selftest.py::capacity_flags: (registered_onchain, stale) of a registry row, each
// nil when absent or not a boolean (the registry writes both on every row).
func capacityFlags(row any) (*bool, *bool) {
	r := wire.Obj(row)
	if r == nil {
		return nil, nil
	}
	var reg, stale *bool
	if b, ok := r["registered_onchain"].(bool); ok {
		reg = &b
	}
	if b, ok := r["stale"].(bool); ok {
		stale = &b
	}
	return reg, stale
}

// decode is json.loads of a str: one JSON value of any kind, numbers kept as json.Number; trailing data is an
// error. As json.loads, it reads the literals NaN, Infinity and -Infinity, each a json.Number of that text, a
// number that no integer reader takes (Python reads them as floats). A leading byte order mark is refused, as
// json.loads refuses it in a str ("Unexpected UTF-8 BOM"); bytes that are not UTF-8 inside a string are read
// as U+FFFD, as final_season_chain.py::_get decodes with "replace".
func decode(b []byte) (any, error) {
	b, marks := nonFinite(b)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	if len(marks) > 0 {
		v = restoreNonFinite(v, marks)
	}
	return v, nil
}

// decodeText is json.load of a file opened with encoding="utf-8", or json.loads of a CLI's text output:
// bytes that are not UTF-8 fail the reading (UnicodeDecodeError), and so does a byte order mark.
func decodeText(b []byte) (any, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("not UTF-8 (UnicodeDecodeError)")
	}
	return decode(b)
}

// decodeBody is json.loads of bytes, an HTTP body (miner_selftest.py::http_get): a UTF-8 byte order mark at
// the start is dropped (json.detect_encoding reads it as utf-8-sig), and bytes that are not UTF-8 fail the
// reading. json.loads also reads UTF-16 and UTF-32 bodies; this does not (a named difference).
func decodeBody(b []byte) (any, error) {
	return decodeText(bytes.TrimPrefix(b, utf8BOM))
}

// utf8BOM is the UTF-8 byte order mark.
var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// The literals json.loads reads beyond JSON (json.scanner: parse_constant).
var nonFiniteWords = []string{"-Infinity", "Infinity", "NaN"}

// nonFinite replaces each NaN, Infinity and -Infinity that stands as a value, outside every string, by a number
// literal the input does not contain, and returns the replacements. A literal elsewhere (inside a word, after a
// sign, before a digit) is left as it is, and the decoder refuses it, as json.loads does.
func nonFinite(b []byte) ([]byte, map[string]string) {
	var out []byte
	marks := map[string]string{}
	stand := map[string]string{}
	inString, escaped, copied := false, false, 0
	prev := byte(0) // the last byte outside a string that is not white space
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
				prev = c
			}
			continue
		}
		if c == '"' {
			inString = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		for _, w := range nonFiniteWords {
			end := i + len(w)
			if !bytes.HasPrefix(b[i:], []byte(w)) || !(prev == 0 || prev == '[' || prev == ',' || prev == ':') ||
				(end < len(b) && !bytes.ContainsRune([]byte(" \t\n\r,]}"), rune(b[end]))) {
				continue
			}
			if stand[w] == "" {
				stand[w] = unusedNumber(b, len(stand))
				marks[stand[w]] = w
			}
			out = append(append(out, b[copied:i]...), stand[w]...)
			copied, i = end, end-1
			break
		}
		prev = b[i]
	}
	if len(marks) == 0 {
		return b, nil
	}
	return append(out, b[copied:]...), marks
}

// unusedNumber is a number literal that b does not contain, so a json.Number of that exact text can only
// come from a replacement.
func unusedNumber(b []byte, k int) string {
	for digits := 12; ; digits++ {
		n := fmt.Sprintf("0.%0*de-1", digits, k+1)
		if !bytes.Contains(b, []byte(n)) {
			return n
		}
	}
}

func restoreNonFinite(v any, marks map[string]string) any {
	switch x := v.(type) {
	case json.Number:
		if w, ok := marks[string(x)]; ok {
			return json.Number(w)
		}
	case []any:
		for i := range x {
			x[i] = restoreNonFinite(x[i], marks)
		}
	case map[string]any:
		for k := range x {
			x[k] = restoreNonFinite(x[k], marks)
		}
	}
	return v
}

// -- HTTP: no redirect followed, the answer bounded --------------------------------------------------------

// maxAnswer bounds an answer (final_season_chain.py::_MAX_ANSWER).
const maxAnswer = 4 << 20

// errorBody bounds the body of an error answer (miner_selftest.py::http_get reads 4096 bytes of it).
const errorBody = 4096

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// httpGet is miner_selftest.py::http_get: (status, body) of a GET, an error status included, or an error
// when nothing answered. A redirect is returned as its own status, never followed; the body is bounded, and
// the whole answer must arrive within three times the timeout.
func httpGet(ctx context.Context, url string, headers map[string]string, timeout time.Duration) (int, []byte, error) {
	return httpGetWith(ctx, noRedirect, url, headers, timeout)
}

// httpGetWith is httpGet through client: the relay's read, which carries the token, goes through wire.NetworkClient
// (checks_relay.go::c5Queue), which holds the dialled address to the transport rule and never hands a clear request
// to the environment's proxy (second review K2).
func httpGetWith(ctx context.Context, client *http.Client, url string, headers map[string]string, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	response, err := client.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	limit := int64(maxAnswer)
	if response.StatusCode >= 300 {
		limit = errorBody
	}
	b, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return 0, nil, err
	}
	if int64(len(b)) > limit {
		if response.StatusCode >= 300 {
			return response.StatusCode, b[:errorBody], nil
		}
		return 0, nil, errors.New("answer larger than 4 MiB")
	}
	return response.StatusCode, b, nil
}

// chainUnreadable is final_season_chain.py::ChainUnreadable: a reading of the node that failed.
type chainUnreadable struct{ why string }

func (e chainUnreadable) Error() string { return e.why }

// rpcURL is final_season_chain.py::rpc_url: tcp://chain:26657 is http://chain:26657.
func rpcURL(node string) string {
	if strings.HasPrefix(node, "tcp://") {
		return "http://" + node[len("tcp://"):]
	}
	return strings.TrimRight(node, "/")
}

// rpcJSON is final_season_chain.py::_get: any failure, an error status included, is unreadable.
func rpcJSON(ctx context.Context, url string) (any, error) {
	code, body, err := httpGet(ctx, url, nil, 10*time.Second)
	if err != nil {
		return nil, chainUnreadable{url + ": " + err.Error()}
	}
	if code >= 300 {
		return nil, chainUnreadable{fmt.Sprintf("%s: HTTP Error %d", url, code)}
	}
	v, err := decode(body)
	if err != nil {
		return nil, chainUnreadable{url + ": " + err.Error()}
	}
	return v, nil
}

// rpcStatus is final_season_chain.py::status. An answer that is JSON but not an object makes the Python
// reader raise outside its own error (d.get on a list): the check that asked crashes, and so does this one.
func rpcStatus(ctx context.Context, rpc string) (wire.Object, error) {
	v, err := rpcJSON(ctx, rpc+"/status")
	if err != nil {
		return nil, err
	}
	d, ok := v.(map[string]any)
	if !ok {
		panic(crash{"AttributeError: the /status answer is not a JSON object"})
	}
	r := wire.Obj(d["result"])
	if r == nil {
		return nil, chainUnreadable{"status without a result"}
	}
	return r, nil
}

// rpcHeight is final_season_chain.py::height.
func rpcHeight(ctx context.Context, rpc string) (int64, error) {
	st, err := rpcStatus(ctx, rpc)
	if err != nil {
		return 0, err
	}
	si, ok := st["sync_info"].(map[string]any)
	if !ok {
		return 0, chainUnreadable{"status without a height: sync_info"}
	}
	h, present := si["latest_block_height"]
	if !present {
		return 0, chainUnreadable{"status without a height: latest_block_height"}
	}
	n, err := pyInt(h)
	if err != nil {
		return 0, chainUnreadable{"status without a height: " + err.Error()}
	}
	return n, nil
}

// -- The chain CLI ------------------------------------------------------------------------------------------

// dendrad is miner_selftest.py::dendrad: the exit code (nil when the CLI could not run), stdout and stderr.
func dendrad(args ...string) (*int, string, string) {
	out, stderr, err := chaincli.Command("", args...)
	if err == nil {
		zero := 0
		return &zero, out, stderr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitCode()
		return &code, out, stderr
	}
	return nil, "", err.Error()
}

// cliJSON is final_season_chain.py::_cli: `dendrad <args> --node <node> --output json`, decoded.
func cliJSON(args []string, node string) (any, error) {
	what := strings.Join(args[:min(3, len(args))], " ")
	rc, out, stderr := dendrad(append(append([]string{}, args...), "--node", node, "--output", "json")...)
	if rc == nil {
		return nil, chainUnreadable{what + ": " + stderr}
	}
	if *rc != 0 {
		return nil, chainUnreadable{fmt.Sprintf("%s: rc=%d %s", what, *rc, clip(strings.TrimSpace(stderr), 200))}
	}
	v, err := decodeText([]byte(out))
	if err != nil {
		return nil, chainUnreadable{what + ": answer is not JSON"}
	}
	return v, nil
}

// params are the jobs module's params, read once (miner_selftest.py::Ctx.params).
func (c *Ctx) Params() (wire.Object, string) {
	c.mu.Lock()
	cached := c.params
	c.mu.Unlock()
	if cached != nil {
		return cached.p, cached.why
	}
	r := &reading{}
	d, err := cliJSON([]string{"query", "jobs", "params"}, c.node)
	if err != nil {
		r.why = clip(err.Error(), 240)
	} else if p := wire.Obj(wire.Obj(d)["params"]); p != nil {
		r.p = p
	} else {
		r.why = "the params answer carries no params"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.params == nil {
		c.params = r
	}
	return c.params.p, c.params.why
}

type minerReading struct {
	state string // "ok", "notfound" or "unread"
	rec   *minerRecord
	why   string
}

// minerRecord is ("ok", fields), ("notfound", why) or ("unread", why), read once
// (miner_selftest.py::Ctx.miner_record). NotFound is the chain's own answer that this identity is not in
// the registry; every other failure is a reading that failed.
func (c *Ctx) minerRecord() *minerReading {
	c.mu.Lock()
	cached := c.miner
	c.mu.Unlock()
	if cached != nil {
		return cached
	}
	r := &minerReading{}
	switch {
	case c.MID == "":
		r.state, r.why = "unread", "no miner identity: the daemon has not resolved one, and none was given"
	default:
		args := []string{"query", "jobs", "get-miner", c.MID, "--output", "json"}
		if c.node != "" {
			args = append(args, "--node", c.node)
		}
		rc, out, stderr := dendrad(args...)
		switch {
		case rc == nil:
			r.state, r.why = "unread", clip(stderr, 240)
		case *rc != 0:
			if strings.Contains(stderr+out, "code = NotFound") {
				r.state, r.why = "notfound", "the chain answers NotFound for "+c.MID
			} else if why := clip(strings.TrimSpace(firstNonEmpty(stderr, out)), 240); why != "" {
				r.state, r.why = "unread", why
			} else {
				r.state, r.why = "unread", fmt.Sprintf("dendrad exited %d", *rc)
			}
		default:
			doc, err := decodeText([]byte(out))
			var rec *minerRecord
			if err == nil {
				rec = minerFields(doc)
			}
			if rec == nil {
				r.state, r.why = "unread", "get-miner answered something that is not a miner record"
			} else {
				r.state, r.rec = "ok", rec
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.miner == nil {
		c.miner = r
	}
	return c.miner
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// clip is s[:n] on characters, as the Python slices do.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// oneLine is " ".join(s.split()).
func oneLine(s string) string { return strings.Join(strings.FieldsFunc(s, pySpace), " ") }

// The resolved identity's file names (modea/keyring.py::RESOLVED_IDENTITY and its name before 2026-10-10).
var resolvedNames = []string{"resolved-identity", "\x69\x64\x65\x6e\x74\x69\x74\x65\x2d\x72\x65\x73\x6f\x6c\x75\x65"}

// readResolvedIdentity reads the identity the daemon resolved (modea/keyring.py::resolved_identity_file:
// the current name, else the earlier one when only it exists), with every space removed, when it is a dm1 id.
func readResolvedIdentity(keydir string) (string, bool) {
	path := filepath.Join(keydir, resolvedNames[0])
	if _, err := os.Stat(path); err != nil {
		if old := filepath.Join(keydir, resolvedNames[1]); fileExists(old) {
			path = old
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	v := strings.Join(strings.FieldsFunc(string(b), pySpace), "")
	return v, strings.HasPrefix(v, "dm1")
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
