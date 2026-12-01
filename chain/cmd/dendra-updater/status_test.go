package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// TestStatusDocument: the record of a pass reads back as the fixed schema, times in UTC.
func TestStatusDocument(t *testing.T) {
	dir := t.TempDir()
	k := &kit{Dir: dir}
	os.WriteFile(k.env(), []byte("DENDRA_AUTO_UPDATE=1\n"), 0o644)
	at := mustTime(t, "2026-11-08T12:00:00Z")
	r := &runner{k: k, now: func() time.Time { return at }, st: newState(), doc: &statusDoc{}, head: "abc", tagNow: "v1.0.0", kitNow: 1, epochNow: 16}
	r.refused = []refusedTag{{Tag: "v9.0.0", Key: "sig-format", Why: "the tag v9.0.0 carries no signature block"}}
	r.doc.Candidate = &candidateDoc{Tag: "v1.1.0", Signatures: []string{"SHA256:a", "SHA256:b"}, ApplyAt: at.Add(time.Hour)}
	r.finish(&outcome{codeOK, "pending", "v1.1.0 passes"})
	var buf bytes.Buffer
	if err := printStatusJSON(&buf, r.st.Status); err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schema", "switch", "state", "current", "candidate", "refused_higher", "signers_needed", "models"} {
		if _, ok := back[key]; !ok {
			t.Errorf("the status lacks %q", key)
		}
	}
	if back["state"] != "pending" || back["switch"] != "on" || back["models"] != nil {
		t.Errorf("state %v switch %v models %v", back["state"], back["switch"], back["models"])
	}
	var lines bytes.Buffer
	printStatusLines(&lines, r.st.Status)
	s := lines.String()
	for _, want := range []string{"v1.1.0 verified (2 signatures): applies at 2026-11-08 13:00 UTC.", "A higher tag, v9.0.0, is refused", "names 0 key(s)"} {
		if !strings.Contains(s, want) {
			t.Errorf("the lines lack %q:\n%s", want, s)
		}
	}
}

// TestStatusSignersNeeded: status --json says the threshold the code applies (trust.go::minSigners) and the
// keys the kit's file names; the line under the status names the gap only when there is one.
func TestStatusSignersNeeded(t *testing.T) {
	dir := t.TempDir()
	a := newTestKey(t, dir, "a")
	one, err := parseSigners([]byte(signersLine("releases@dendranetwork.com", "git,dendra-release", a) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	at := mustTime(t, "2026-11-08T12:00:00Z")
	for _, c := range []struct {
		name string
		set  *signerSet
		keys float64
		note string
	}{
		{"the launch's one key", one, 1, ""},
		{"an empty file", &signerSet{}, 0, "This kit's signers file names 0 key(s): no release applies by itself until it names 1."},
	} {
		k := &kit{Dir: t.TempDir()}
		os.WriteFile(k.env(), []byte("DENDRA_AUTO_UPDATE=1\n"), 0o644)
		r := &runner{k: k, now: func() time.Time { return at }, st: newState(), doc: &statusDoc{}, head: "abc", tagNow: "v1.0.0", kitNow: 1, epochNow: 16, signers: c.set}
		r.finish(&outcome{codeOK, "up_to_date", "nothing newer"})
		var buf bytes.Buffer
		if err := printStatusJSON(&buf, r.st.Status); err != nil {
			t.Fatal(err)
		}
		var back map[string]any
		if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
			t.Fatal(err)
		}
		if back["signers_needed"] != float64(minSigners) || back["signer_keys"] != c.keys {
			t.Errorf("%s: signers_needed %v signer_keys %v, want 1 and %v", c.name, back["signers_needed"], back["signer_keys"], c.keys)
		}
		var lines bytes.Buffer
		printStatusLines(&lines, r.st.Status)
		got := strings.Contains(lines.String(), "signers file names")
		if got != (c.note != "") || (c.note != "" && !strings.Contains(lines.String(), c.note)) {
			t.Errorf("%s: the lines say %q, want the note %q", c.name, lines.String(), c.note)
		}
	}
}
