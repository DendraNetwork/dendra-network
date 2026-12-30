package selftest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// whole requires an integer literal in a local document.
func whole(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// count returns a whole number of at least zero, or not read.
func count(v any) (int64, bool) {
	n, ok := whole(v)
	if !ok || n < 0 {
		return 0, false
	}
	return n, true
}

// paramInt treats an omitted proto3 field as zero. A malformed field fails the reading.
func paramInt(p wire.Object, key string) (int64, error) {
	n, ok := wire.ZeroUint63(p, key)
	if !ok {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return n, nil
}

// -- The documents, each with its zero policy ------------------------------------------------------------

// A node can report zero before its first block.
func blockHeight(st wire.Object) (int64, bool) {
	raw := wire.Obj(st["sync_info"])["latest_block_height"]
	if s, ok := raw.(string); ok {
		raw = strings.TrimSpace(s)
	}
	return wire.Uint63(raw)
}

// Only a committed block can supply a height to the other checks.
func statusFields(res any) (*int64, *bool) {
	st := wire.Obj(res)
	si := wire.Obj(st["sync_info"])
	var height *int64
	if h, ok := blockHeight(st); ok && h > 0 {
		height = &h
	}
	var cu *bool
	if b, ok := si["catching_up"].(bool); ok {
		cu = &b
	}
	return height, cu
}

type minerRecord = identity.Registration

// capacityFlags returns (registered_onchain, stale) of a registry row, each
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

// decode requires a single JSON value and keeps the original number literals.
func decode(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return v, nil
}

// decodeText requires valid UTF-8 without a byte order mark for files and CLI output.
func decodeText(b []byte) (any, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("invalid UTF-8")
	}
	return decode(b)
}

// decodeBody strips a leading UTF-8 byte order mark and rejects invalid UTF-8 in HTTP responses.
func decodeBody(b []byte) (any, error) {
	return decodeText(bytes.TrimPrefix(b, utf8BOM))
}

// utf8BOM is the UTF-8 byte order mark.
var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// -- HTTP: no redirect followed, the answer bounded --------------------------------------------------------

const maxAnswer = 4 << 20

// errorBody bounds the body of an error answer.
const errorBody = 4096

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Preserve the status code even when a request fails.
func httpGet(ctx context.Context, url string, headers map[string]string, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	response, err := noRedirect.Do(r)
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

type chainUnreadable struct{ why string }

func (e chainUnreadable) Error() string { return e.why }

// rpcURL converts the node's tcp scheme to http for RPC requests.
func rpcURL(node string) string {
	if strings.HasPrefix(node, "tcp://") {
		return "http://" + node[len("tcp://"):]
	}
	return strings.TrimRight(node, "/")
}

// rpcJSON treats a failed request or an error status as an unreadable response.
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

// rpcStatus requires an object. Any other JSON shape fails the check.
func rpcStatus(ctx context.Context, rpc string) (wire.Object, error) {
	v, err := rpcJSON(ctx, rpc+"/status")
	if err != nil {
		return nil, err
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, chainUnreadable{"the /status answer is not a JSON object"}
	}
	r := wire.Obj(d["result"])
	if r == nil {
		return nil, chainUnreadable{"status without a result"}
	}
	return r, nil
}

func rpcHeight(ctx context.Context, rpc string) (int64, error) {
	st, err := rpcStatus(ctx, rpc)
	if err != nil {
		return 0, err
	}
	height, _ := statusFields(st)
	if height == nil {
		return 0, chainUnreadable{"status without a valid block height"}
	}
	return *height, nil
}

// -- The chain CLI ------------------------------------------------------------------------------------------

// dendrad returns the exit code (nil when the CLI could not run), stdout and stderr.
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

// cliJSON returns `dendrad <args> --node <node> --output json`, decoded.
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

// params are the jobs module's params, read once.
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

// Distinguish an absent registration from an unreadable one.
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
			rec := identity.RegistrationOf(wire.Obj(wire.Obj(doc)["miner"]), c.MID)
			if err != nil || rec.State != identity.RegistryPresent {
				r.state, r.why = "unread", "get-miner returned an invalid miner record"
			} else {
				r.state, r.rec = "ok", &rec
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

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// The resolved identity's file names.
var resolvedNames = []string{"resolved-identity", "\x69\x64\x65\x6e\x74\x69\x74\x65\x2d\x72\x65\x73\x6f\x6c\x75\x65"}

// readResolvedIdentity prefers the current filename, falling back only when the older file
// exists alone. Strip spaces and require a dm1 identifier.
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
	v := strings.Join(strings.Fields(string(b)), "")
	return v, strings.HasPrefix(v, "dm1")
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
