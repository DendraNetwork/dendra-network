//go:build linux

package minerapp

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// Go error strings start in lower case and carry no closing period; the operator reads sentences.
func TestSentenceCapitalizesAndCloses(t *testing.T) {
	for _, tc := range []struct{ err, want string }{
		{"docker could not stop the miner", "Docker could not stop the miner."},
		{"an action is already running", "An action is already running."},
		{"already closed.", "Already closed."},
		{"Kept as written", "Kept as written."},
		{"λ first", "Λ first."},
		{"", ""},
	} {
		if got := sentence(errors.New(tc.err)); got != tc.want {
			t.Fatalf("sentence(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
	if got := sentence(errUnavailable); got != "The selected container could not be verified. Check Docker and the installed settings." {
		t.Fatal(got)
	}
	// The stake refusal is a Go error string too: the Stake page reads it as this sentence.
	if got := sentence(errStakeUnresolved); got != "The last stake change from this page has no answer yet: it may have been sent. Open the Stake page to read the stake again before you send another change." {
		t.Fatal(got)
	}
}

// The page and the action reply show the sentence, not the raw error string.
func TestRefusalsReachTheOperatorAsSentences(t *testing.T) {
	s := rig(t)
	s.install.run = func(context.Context, ...string) ([]byte, error) { return nil, io.EOF }
	body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	if !strings.Contains(body, `role="alert">The selected container could not be verified. Check Docker and the installed settings.</p>`) {
		t.Fatal(body)
	}
	s = rig(t)
	c, tab := login(t, s)
	root := s.install.root
	for _, path := range []string{root, filepath.Join(root, ".kit-update.lock"), filepath.Join(root, "gpu", "1")} {
		f, err := lock(path, 2)
		if err != nil {
			t.Fatal(err)
		}
		r := exchange(s, "POST", "/action", cmd("restart"), c, tab, nil)
		f.Close()
		text := strings.TrimSpace(r.Body.String())
		if r.Code != 409 || text == "" || text[0] < 'A' || text[0] > 'Z' || !strings.HasSuffix(text, ".") {
			t.Fatalf("lock %s returned %d %q", path, r.Code, text)
		}
	}
}
