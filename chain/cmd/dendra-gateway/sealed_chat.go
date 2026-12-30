package main

import (
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The disposable chain supplies one funded draw. The service binary has no provider.
type chatDraw struct {
	Job    string `json:"job"`
	Miner  string `json:"miner"`
	Opened int64  `json:"opened"`
	Until  int64  `json:"until"`
	Public string `json:"-"`
}

type sealedChat struct {
	mu              sync.Mutex
	read            func() (chatDraw, int64)
	until           time.Time
	draw            chatDraw
	head            int64
	used, delivered bool
}

func (c *config) checkSealedChat() string {
	s := c.sealed
	if c.sealedMode != "disposable" || s == nil || s.read == nil {
		return fmt.Sprintf("DENDRA_SEALED_CHAT=%q has no disposable chain. Run the disposable bench or unset DENDRA_SEALED_CHAT.", c.sealedMode)
	}
	left := time.Until(s.until)
	if left <= 0 || left > openJobTimeout*time.Second ||
		c.host != "127.0.0.1" || c.publicEnv != "" || c.freeBudget || c.workloadGate || c.signKey != "" || strings.TrimSpace(c.apiKey) == "" || strings.TrimSpace(c.relayToken) == "" {
		return fmt.Sprintf("DENDRA_SEALED_CHAT=%q requires the local disposable chain, a fresh draw and both access tokens. Run the disposable bench or unset DENDRA_SEALED_CHAT.", c.sealedMode)
	}
	return ""
}

func (g *gateway) handleSealedChat(w http.ResponseWriter, r *http.Request, action string) {
	fail := func(code int, msg string) { g.writeJSON(w, code, map[string]string{"error": msg}) }
	w.Header().Set("Cache-Control", "no-store")
	if !g.authorized(r) {
		fail(401, "Missing or invalid bearer. Use the access token of this run.")
		return
	}
	if !(action == "prompt" && r.Method == "POST" || (action == "draw" || action == "answer") && r.Method == "GET") {
		fail(405, "Unknown route or method. Get the draw, post the prompt and get the answer.")
		return
	}
	// Raw key, nonce and ciphertext. Reserve the full input bound before the draw.
	const limit = 32 + 12 + 16 + 1024
	var body []byte
	if action == "prompt" {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil || len(body) <= 60 || len(body) > limit || r.Header.Get("Content-Type") != "application/octet-stream" {
			fail(400, fmt.Sprintf("Read %d bytes. Send 61 to %d bytes as application/octet-stream.", len(body), limit))
			return
		}
		bodyRead(w)
	}
	s := g.cfg.sealed
	s.mu.Lock()
	defer s.mu.Unlock()
	current := func() bool {
		d, h := s.read()
		pub, err := hex.DecodeString(d.Public)
		if !time.Now().Before(s.until) || r.Context().Err() != nil || d.Opened <= 0 || h < d.Opened || h < s.head || h >= d.Until ||
			!reJID.MatchString(d.Job) || !reJID.MatchString(d.Miner) || strings.Contains(d.Job+d.Miner, "__") || err != nil || len(pub) != 32 ||
			(s.head != 0 && s.draw != d) {
			fail(409, fmt.Sprintf("Read height %d with a stale or incomplete draw. Start a fresh run with the same open job and miner before height %d.", h, d.Until))
			return false
		}
		s.draw, s.head = d, h
		return true
	}
	if s.head == 0 && action != "draw" {
		fail(409, "No draw yet. Get the draw before sending a request.")
		return
	}
	if !current() {
		return
	}
	if action == "draw" {
		g.writeJSON(w, 200, s.draw)
		return
	}
	d := s.draw
	if r.Header.Get("X-Dendra-Job") != d.Job {
		fail(409, "Unknown job. Get the draw and send its job in X-Dendra-Job.")
		return
	}
	relay := g.jobs.(*networkJobs).relay
	key := d.Job + "__" + d.Miner
	if action == "prompt" {
		if s.used {
			fail(409, "Deposit already attempted. Read the answer for this job.")
			return
		}
		s.used = true
		obj := map[string]any{"client_eph_pk": hex.EncodeToString(body[:32]), "nonce": hex.EncodeToString(body[32:44]), "ct": hex.EncodeToString(body[44:]), "max_out": 128}
		if status := relay.putStatus("req", key, obj, d.Miner, 0, nil); status != "ok" {
			fail(502, "Relay returned "+status+". Check the original deposit before trying another job.")
			return
		}
		if !current() {
			return
		}
		s.delivered = true
		g.writeJSON(w, 200, map[string]bool{"accepted": true})
		return
	}
	if !s.delivered {
		fail(409, "No confirmed deposit. Check the original request.")
		return
	}
	doc, _, _ := relay.result(key, 0)
	if !current() {
		return
	}
	if doc == nil {
		fail(404, "No answer within the draw window. Check the job at the relay.")
		return
	}
	g.writeJSON(w, 200, map[string]string{"nonce": strField(doc, "nonce"), "ct": strField(doc, "ct")})
}
