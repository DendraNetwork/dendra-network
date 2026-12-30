package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersistenceBeforePort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	env := mapGetter{"DENDRA_RELAY_STORE": filepath.Join(path, "store")}
	code := run([]string{"bad"}, env.Get, &out, &diag)
	if code != 2 || out.Len() != 0 || !strings.HasPrefix(diag.String(), "[relay] refused: store not writable") {
		t.Fatalf("exit %d, output %q, diagnostic %q", code, out.String(), diag.String())
	}
}

func TestPostRejectionOrder(t *testing.T) {
	s := newTestRelay(t, func(c *config) { c.signMode = "enforce"; c.token = "private" })
	for _, tc := range []struct {
		path, query, length string
		code                int
		message             string
	}{
		{"unknown", "x", "-1", 401, "unauthorized (X-Dendra-Token)"},
		{"req/id__m", "x", "-1", 400, "a write takes no query parameter"},
		{"req/id__m", "", "-1", 413, "body too large"},
		{"req/id__m", "", "1048577", 413, "body too large"},
		{"req/id__m", "", "1048576", 400, "body"},
		{"req/id__m", "", "bad", 401, "unsigned"},
		{"req/id__m", "", "", 401, "unsigned"},
		{"admission/m", "", "0", 403, "unsigned"},
	} {
		r := httptest.NewRequest("POST", "/"+tc.path, nil)
		r.Header.Set("Content-Length", tc.length)
		w := httptest.NewRecorder()
		s.doPost(w, r, strings.Split(tc.path, "/"), tc.query)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.message) {
			t.Errorf("%+v got %d %q", tc, w.Code, w.Body.String())
		}
	}
	if st := s.signStatsSnapshot(); st.unsigned != 3 || st.signedKO != 0 {
		t.Errorf("signature checks %+v", st)
	}
}

func TestSignedHeaderPrecedence(t *testing.T) {
	s := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	r := httptest.NewRequest("POST", "/res/j__m", nil)
	for k, v := range map[string]string{"Miner": "other", "Height": "x", "Pubkey": "!", "Sig": "AA==", "Acct": "0", "Seq": "0"} {
		r.Header.Set("X-Dendra-"+k, v)
	}
	check := func(want string) {
		t.Helper()
		address, why, digest := s.verifyWriteRequest(r, "res", "j__m", nil)
		if address != "" || digest != nil || why != want {
			t.Errorf("got %q %q %x, want %q", address, why, digest, want)
		}
	}
	check("malformed (Error)")
	r.Header.Set("X-Dendra-Pubkey", "AA==")
	check("malformed (ValueError)")
	r.Header.Set("X-Dendra-Height", "0")
	check("KEY_MISMATCH (the key files this deposit under 'm', the header announces 'other')")
	if st := s.signStatsSnapshot(); st.signedKO != 3 || s.signRefusalsSnapshot()["KEY_MISMATCH"] != 1 {
		t.Errorf("counts %+v", st)
	}
}

func TestListenErrorAfterBanner(t *testing.T) {
	env := mapGetter{"DENDRA_RELAY_STORE": t.TempDir(), "DENDRA_RELAY_HOST": "127.0.0.1"}
	var out, diag bytes.Buffer
	code := run([]string{"65536"}, env.Get, &out, &diag)
	if code != 1 || !strings.Contains(out.String(), "listening on http://127.0.0.1:65536") || !strings.Contains(diag.String(), "cannot serve on 127.0.0.1:65536") {
		t.Fatalf("exit %d, output %q, diagnostic %q", code, out.String(), diag.String())
	}
}
