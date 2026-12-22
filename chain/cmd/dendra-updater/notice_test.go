package main

import (
	"encoding/base64"
	"testing"
)

func TestNoticeCannotRevoke(t *testing.T) {
	f := newFixture(t)
	notice := []byte(`{"type":"dendra-notice-v1","network":"dendra","serial":1,"issued":"2026-12-20T00:00:00Z","expires":"2026-12-22T00:00:00Z","severity":"info","text":"Fixes are being deployed."}`)
	sig, err := signSSHSig(f.b.Priv, nsRevocation, notice)
	if err != nil {
		t.Fatal(err)
	}
	st, err := formatRevocation("revoke-1", []string{"tag:v1.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	for want, body := range map[string][]byte{"revocation": notice, "cosign": st} {
		msg := append(body, []byte(cosignPrefix+base64.StdEncoding.EncodeToString(sig)+"\n")...)
		raw, err := fabricatedTag(f.a.Priv, "revoke-1", testCommit, msg)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := parseTagObject(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ref := revocationTrust(obj, "revoke-1", f.set, newRevocationSet()); ref == nil || ref.Key != want {
			t.Errorf("want %s refusal, got %v", want, ref)
		}
	}
}
