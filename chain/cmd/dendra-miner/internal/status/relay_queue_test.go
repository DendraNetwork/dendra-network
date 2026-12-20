package status

import (
	"errors"
	"testing"
	"time"
)

func relayWarned(b *Board) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	reading, _ := b.fields["jobs"]["relay_poll"].(map[string]any)
	_, ok := reading["warning"]
	return ok
}

func TestRelayPollWarnsAfterSlowFailedPasses(t *testing.T) {
	b := NewBoard()
	start := time.Unix(100000, 0)
	b.NotePresenceProof(0, 7)
	b.NotePresenceWindow(8, 720)
	unavailable := errors.New("relay transport failed")
	for i := 0; i < 30; i++ {
		b.NoteRelayPoll(0, unavailable, start.Add(time.Duration(i)*95*time.Second))
		if got, want := relayWarned(b), i >= 2; got != want {
			t.Errorf("poll %d, 95 s apart: warning = %v, want %v", i+1, got, want)
		}
	}
	b.NoteRelayPoll(0, nil, start.Add(30*95*time.Second))
	b.NoteRelayPoll(0, unavailable, start.Add(31*95*time.Second))
	if relayWarned(b) {
		t.Fatal("a successful empty queue did not reset the outage")
	}
}

func TestRelayPollFollowsTheChainPresenceWindow(t *testing.T) {
	b := NewBoard()
	start := time.Unix(100000, 0)
	const blocks = 720
	b.NotePresenceProof(0, 7)
	unavailable := errors.New("relay returned HTTP 503")
	for after := 61 * time.Minute; after <= 80*time.Minute; after += 5 * time.Second {
		b.NotePresenceWindow(7+uint64(after/(5*time.Second)), blocks)
		b.NoteRelayPoll(0, unavailable, start.Add(after))
	}
	if !relayWarned(b) {
		t.Fatal("no warning after failed reads from 61 to 80 minutes after an eligible proof")
	}
	now := start.Add(2 * time.Hour)
	for _, step := range []struct {
		height, blocks uint64
		warn           bool
	}{
		{2*blocks - 1, blocks, true},
		{2 * blocks, blocks, false},
		{2 * blocks, blocks + 1, true},
		{2 * blocks, 0, false},
		{0, blocks, false},
	} {
		b.NotePresenceWindow(step.height, step.blocks)
		b.NoteRelayPoll(0, unavailable, now)
		if got := relayWarned(b); got != step.warn {
			t.Errorf("height %d with windows of %d blocks: warning = %v, want %v", step.height, step.blocks, got, step.warn)
		}
		now = now.Add(time.Second)
	}
}
