package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Minimal client for the relay. Keys are strings: "<jid>__<mid>" for req and res, "<mid>" for
// pub. Only ciphertext (req, res) or public keys (pub) travel, never plaintext.
//
// Every call that does not answer returns nil or "refused" on purpose: the relay is best
// effort and an outage must fail a job the same way a missing miner does, never crash it.
type relayClient struct {
	base   string
	token  string // sent as X-Dendra-Token when set
	kitVer *int64 // added to every deposit body that has no kit_version of its own
	http   *http.Client
}

func newRelayClient(base, token string, kitVer *int64) *relayClient {
	return &relayClient{
		base:   base,
		token:  token,
		kitVer: kitVer,
		http:   &http.Client{Timeout: 10 * time.Second, Transport: directTransport()},
	}
}

// directTransport is the transport of the calls to the relay and to the node: a connection straight to the address the
// operator named, never through a proxy. The default transport follows HTTP_PROXY and HTTPS_PROXY, which a container
// inherits from the Docker client's configuration; the relay call carries the shared token, so a proxy there would hand
// it to whoever the proxy is.
func directTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

func (rc *relayClient) url(kind, key string) string {
	return rc.base + "/" + kind + "/" + key
}

func (rc *relayClient) headers(h map[string]string) {
	if rc.token != "" {
		h["X-Dendra-Token"] = rc.token
	}
}

// get reads one stored object, or nil when the relay does not answer or answers something
// that is not a JSON object. retries sleeps 300 ms between attempts.
func (rc *relayClient) get(kind, key string, retries int) map[string]any {
	if retries < 1 {
		retries = 1
	}
	for i := 0; i < retries; i++ {
		if i > 0 {
			time.Sleep(300 * time.Millisecond)
		}
		req, err := http.NewRequest("GET", rc.url(kind, key), nil)
		if err != nil {
			continue
		}
		h := map[string]string{}
		rc.headers(h)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := rc.http.Do(req)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
			continue
		}
		return doc
	}
	return nil
}

// The reads the relay may hold (RFC 7240, `Prefer: wait=N`; cmd/dendra-relay/wait.go). It answers when the thing comes, or
// after N seconds without it, and says in Preference-Applied that it did wait. A relay that did not is read again at the
// pace of an older one.
const (
	relayWait  = 8 // seconds, under the ten of the client
	relayPace  = 3 * time.Second
	relayFloor = 250 * time.Millisecond // between two reads, whatever the relay says
)

// waitUntil is the wait to ask for so that a read ends by a deadline, 0 once it has passed.
func waitUntil(deadline time.Time) int {
	left := time.Until(deadline)
	if left <= 0 {
		return 0
	}
	return int(min(relayWait, (left+time.Second-1)/time.Second))
}

// relayPause is how long to wait before the read that follows one started then.
func relayPause(started time.Time, held bool) time.Duration {
	if !held {
		return relayPace
	}
	return max(0, relayFloor-time.Since(started))
}

// read is one read that the relay may hold for that many seconds. The status is 0 when the relay did not answer.
func (rc *relayClient) read(ctx context.Context, path string, header map[string]string, seconds, limit int) (body []byte, status int, held bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rc.base+path, nil)
	if err != nil {
		return nil, 0, false
	}
	if seconds > 0 {
		header[live.WaitHeader] = live.Wait(seconds)
	}
	rc.headers(header)
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := rc.http.Do(req)
	if err != nil {
		return nil, 0, false
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
	if err != nil {
		return nil, 0, false
	}
	return body, resp.StatusCode, live.WaitSeconds(resp.Header.Values(live.AppliedHeader)) > 0
}

// result reads one sealed answer, nil when it is not there. held says that the relay waited for it in vain: an answer
// that is there and does not open is no reason to read it again at once. The proof is read apart: a map would keep the last of
// two fields and hide the first.
func (rc *relayClient) result(key string, seconds int) (doc map[string]any, proof seal.ProofField, held bool) {
	body, status, held := rc.read(context.Background(), "/res/"+key, map[string]string{}, seconds, 64<<20)
	if status != http.StatusOK {
		return nil, proof, held && status == http.StatusNotFound
	}
	var with struct {
		Proof seal.ProofField `json:"proof"`
	}
	if json.Unmarshal(body, &doc) != nil || json.Unmarshal(body, &with) != nil {
		return nil, proof, false
	}
	return doc, with.Proof, false
}

// pieces reads the pieces of an answer that follow a position (live.Opener.Position). The answer is empty when it cannot
// be read, and the status is then 0.
func (rc *relayClient) pieces(ctx context.Context, name, token, run string, from uint32) (got live.Reading, status int, held bool) {
	path := "/" + live.Route + "/" + name
	if run != "" {
		path += "?from=" + strconv.FormatUint(uint64(from), 10) + "&run=" + run
	}
	body, status, held := rc.read(ctx, path, map[string]string{live.TokenHeader: token}, relayWait, 2*live.MaxReadBytes)
	if status == http.StatusOK && json.Unmarshal(body, &got) != nil {
		return live.Reading{}, 0, false
	}
	return got, status, held
}

// putStatus deposits one object with the one distinction a boolean cannot carry:
// "ok" on a fresh deposit, "exists" when the relay already holds different bytes under this
// key (the normal answer on a retry, since every seal draws a fresh ephemeral key),
// "refused" otherwise. The signature covers the exact bytes that are sent, and the height is
// the anti-replay bound the signed message carries.
func (rc *relayClient) putStatus(kind, key string, obj map[string]any, minerID string, height uint64, signer *relaySigner) string {
	if obj == nil {
		obj = map[string]any{}
	}
	if rc.kitVer != nil {
		if _, has := obj["kit_version"]; !has {
			obj["kit_version"] = *rc.kitVer
		}
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return "refused"
	}
	h := map[string]string{"Content-Type": "application/json"}
	rc.headers(h)
	if signer != nil {
		for k, v := range signer.headers(kind, key, body, minerID, height) {
			h[k] = v
		}
	}
	req, err := http.NewRequest("POST", rc.url(kind, key), bytes.NewReader(body))
	if err != nil {
		return "refused"
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := rc.http.Do(req)
	if err != nil {
		return "refused"
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode == 409 {
		return "exists"
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return "ok"
	}
	return "refused"
}

// strField reads a string field, "" when it is absent or of another type.
func strField(doc map[string]any, name string) string {
	if doc == nil {
		return ""
	}
	s, _ := doc[name].(string)
	return s
}

// intField reads an integer field, 0 when absent, and ok=false when present but not a number.
func intField(doc map[string]any, name string) (int64, bool) {
	if doc == nil {
		return 0, false
	}
	v, has := doc[name]
	if !has || v == nil {
		return 0, true
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case string:
		out, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			return 0, false
		}
		return out, true
	default:
		return 0, false
	}
}
