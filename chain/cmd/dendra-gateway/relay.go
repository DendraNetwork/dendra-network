package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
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
