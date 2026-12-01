package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
)

type pythonNumber string

func (n pythonNumber) MarshalJSON() ([]byte, error) { return []byte(n), nil }

func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		raw := string(x)
		if !strings.ContainsAny(raw, ".eE") {
			return x
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return x
		}
		var s string
		if f == 0 || (math.Abs(f) >= 1e-4 && math.Abs(f) < 1e16) {
			s = strconv.FormatFloat(f, 'f', -1, 64)
			if !strings.Contains(s, ".") {
				s += ".0"
			}
		} else {
			s = strconv.FormatFloat(f, 'e', -1, 64)
		}
		return pythonNumber(s)
	case []any:
		for i := range x {
			x[i] = normalizeNumbers(x[i])
		}
		return x
	case map[string]any:
		for k, item := range x {
			x[k] = normalizeNumbers(item)
		}
		return x
	}
	return v
}

func pythonJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalizeNumbers(v)); err != nil {
		return nil, err
	}
	var out strings.Builder
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		if r < 128 {
			out.WriteRune(r)
		} else if r <= 0xffff {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			a, c := utf16.EncodeRune(r)
			fmt.Fprintf(&out, "\\u%04x\\u%04x", a, c)
		}
	}
	return []byte(out.String()), nil
}

// attestOK verifies the deposited measurement and its Ed25519 signature.
func (s *relay) attestOK(mid string) bool {
	if len(s.cfg.attestAllow) == 0 {
		return false
	}
	var att map[string]any
	raw := s.get("attest", mid)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&att) != nil || att == nil {
		return false
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return false
	}
	if att["miner_id"] != mid || att["schema"] != "dendra-modea-attest-1" {
		return false
	}
	h, ok := att["measured_hash"].(string)
	if !ok || !s.cfg.attestAllow[h] {
		return false
	}
	p, ok := att["attest_pubkey"].(string)
	if !ok {
		return false
	}
	sig, ok := att["signature"].(string)
	if !ok {
		return false
	}
	decodeHex := func(v string) ([]byte, error) { return hex.DecodeString(strings.Join(strings.Fields(v), "")) }
	hash, e1 := decodeHex(h)
	pub, e2 := decodeHex(p)
	signature, e3 := decodeHex(sig)
	if e1 != nil || e2 != nil || e3 != nil || len(pub) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize || !ed25519.Verify(pub, hash, signature) {
		return false
	}
	if measure, present := att["measure"]; present {
		b, err := pythonJSON(measure)
		if err != nil {
			return false
		}
		digest := sha256.Sum256(b)
		if hex.EncodeToString(digest[:]) != h {
			return false
		}
	}
	return true
}
