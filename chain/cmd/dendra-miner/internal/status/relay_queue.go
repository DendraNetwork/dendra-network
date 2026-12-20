package status

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const relayOutageDelay = 2 * time.Minute

// NotePresenceProof remembers an accepted proof independently of the last attempt.
func (b *Board) NotePresenceProof(epoch, height uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if height > 0 && (b.proofHeight == 0 || epoch > b.proofEpoch) {
		b.proofHeight, b.proofEpoch = height, epoch
	}
}

// NotePresenceWindow records the last chain reading. Zero clears an unread or disabled window.
func (b *Board) NotePresenceWindow(height, blocks uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.presenceHeight, b.presenceBlocks = height, blocks
}

// proofCoversWindow follows chain/x/jobs/keeper/presence.go::minerPresentAt for an accepted proof.
func (b *Board) proofCoversWindow() bool {
	if b.proofHeight == 0 || b.presenceHeight < b.proofHeight || b.presenceBlocks == 0 {
		return false
	}
	window := b.presenceHeight / b.presenceBlocks
	return window == 0 || b.proofEpoch >= window-1
}

// NoteRelayPoll records the result of reading the miner's queue. A successful poll ends an outage, even with no jobs.
func (b *Board) NoteRelayPoll(requests int, err error, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	reading := map[string]any{"at": now.Unix()}
	if err == nil {
		b.relayFailedSince = time.Time{}
		reading["requests"] = requests
	} else {
		reading["error"] = err.Error()
		if b.relayFailedSince.IsZero() {
			b.relayFailedSince = now
		}
		if b.proofCoversWindow() && now.Sub(b.relayFailedSince) >= relayOutageDelay {
			reading["warning"] = RelayQueueWarning(err.Error())
		}
	}
	if b.fields["jobs"] == nil {
		b.fields["jobs"] = map[string]any{}
	}
	b.fields["jobs"]["relay_poll"] = reading
}

// RelayQueueWarning turns the listing failure into advice suitable for status, the app and webhooks.
func RelayQueueWarning(cause string) string {
	const risk = "This miner has a recent on-chain presence proof and can still be assigned jobs while its relay queue is unreadable. "
	switch cause {
	case "relay transport failed":
		return risk + "The relay connection failed. Check this machine's internet connection, DNS and access to the configured relay, then wait for the next queue poll."
	case "invalid relay JSON object", "missing request queue", "missing response queue", "invalid relay queue":
		return risk + "The relay returned an invalid queue. Check that the configured address points to a Dendra relay, then wait for the next queue poll."
	}
	if raw, ok := strings.CutPrefix(cause, "relay returned HTTP "); ok {
		if code, err := strconv.Atoi(raw); err == nil && code >= 100 && code <= 599 {
			if code == 401 || code == 403 {
				return risk + fmt.Sprintf("The relay returned HTTP %d. Check the relay address and the kit's relay access settings, then wait for the next queue poll.", code)
			}
			return risk + fmt.Sprintf("The relay returned HTTP %d. Check the configured relay and try again after it recovers.", code)
		}
	}
	return risk + "The queue read failed. Check the configured relay and wait for the next queue poll."
}
