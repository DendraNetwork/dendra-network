package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettleWithLegacyRecoveredSavedAnswer(t *testing.T) {
	c, f, _, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "verified", base)
	path := filepath.Join(c.home, "journal.log")
	var legacy []string
	for _, line := range crashJournal(t, path) {
		if strings.Contains(line, " "+jid+" verified-saved ") {
			continue
		}
		if stamp, _, ok := strings.Cut(line, " "+jid+" verified "); ok {
			line = stamp + " " + jid + " verified saved answer"
		}
		legacy = append(legacy, line)
	}
	if err := os.WriteFile(path, []byte(strings.Join(legacy, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// The user already copied the recovered answer out of the journal directory.
	if err := os.Remove(filepath.Join(c.home, jid+".answer")); err != nil {
		t.Fatal(err)
	}

	serve := settleNetwork(f)
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/relay/") {
			t.Errorf("unexpected relay request: %s %s", r.Method, r.URL.Path)
		}
		serve(w, r)
	})
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	var stdout, stderr bytes.Buffer
	if code := run(args, crashEnv(c, &stdout, &stderr, rt)); code != 0 || f.job(jid).state != "open+paid" ||
		len(f.broadcasts) != 2 || !strings.Contains(stdout.String(), "sent settlement") {
		t.Fatalf("settle from the legacy entry: status %d, state %q, broadcasts %d, stdout %q, stderr %q",
			code, f.job(jid).state, len(f.broadcasts), &stdout, &stderr)
	}
}
