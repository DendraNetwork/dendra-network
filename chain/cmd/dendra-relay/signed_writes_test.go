package main

// Translated from tests/test_relay_signed_writes.py: the relay's signed-write policy through real
// HTTP in all three regimes. off changes nothing, observe measures without refusing, enforce
// actually refuses — and every regime is watched doing the others' job nothing.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const swAcct, swSeq = "10", "160"

// swHeaders is the header set of one signed deposit over HTTP.
func swHeaders(t *testing.T, k testKey, kind, key string, body []byte, miner string, height uint64) map[string]string {
	t.Helper()
	sig := k.signMessage(t, kind, key, body, miner, height, swAcct, swSeq)
	return map[string]string{
		headerMiner:  miner,
		headerHeight: strconv.FormatUint(height, 10),
		headerPubkey: base64.StdEncoding.EncodeToString(k.pub),
		headerSig:    base64.StdEncoding.EncodeToString(sig),
		headerAcct:   swAcct,
		headerSeq:    swSeq,
	}
}

func TestSignedWritesOffChangesNothing(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_off_changes_nothing: an unsigned deposit passes
	// exactly as before.
	r := newTestRelay(t, func(c *config) { c.signMode = "off" })
	srv := testServer(t, r)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`), nil)
	if code != http.StatusOK {
		t.Fatalf("an unsigned deposit under off: %d", code)
	}
	if st := signatureStatsOf(t, r); st["mode"] != "off" {
		t.Fatalf("the mode is not published: %v", st["mode"])
	}
}

func TestSignedWritesObserveMeasuresWithoutRefusing(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_observe_measures_without_refusing.
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) {
		c.signMode = "observe"
	})
	r.registry = newFakeRegistry(map[string]string{"dm1abc": k.address})
	srv := testServer(t, r)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`), nil)
	if code != http.StatusOK {
		t.Fatalf("an unsigned deposit must still pass in observe: %d", code)
	}
	code, _, _ = postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`),
		swHeaders(t, k, "res", "j1__dm1abc", []byte(`{"result":"ok"}`), "dm1abc", 77))
	if code != http.StatusOK {
		t.Fatalf("a signed deposit in observe: %d", code)
	}
	st := signatureStatsOf(t, r)
	if st["unsigned"] != float64(1) || st["signed_ok"] != float64(1) {
		t.Fatalf("counters: %v", st)
	}
}

func TestSignedWritesEnforceRefusesUnsigned(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_enforce_refuses_an_unsigned_deposit: the refusal
	// names the missing headers, so a client that is merely too old is not sent looking at its key
	// material.
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	srv := testServer(t, r)
	code, body, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("an unsigned deposit under enforce: %d", code)
	}
	if !strings.Contains(string(body), "missing") || !strings.Contains(string(body), headerSig) {
		t.Fatalf("the refusal does not name the missing fields: %s", body)
	}
}

func TestSignedWritesEnforceAcceptsHonest(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_enforce_accepts_an_honest_write: a guard that
	// refuses everything is not a guard; the witness matters as much as the case.
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r.registry = newFakeRegistry(map[string]string{"dm1abc": k.address})
	srv := testServer(t, r)
	body := []byte(`{"result":"ok"}`)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", body,
		swHeaders(t, k, "res", "j1__dm1abc", body, "dm1abc", 77))
	if code != http.StatusOK {
		t.Fatalf("the honest write: %d", code)
	}
	if st := signatureStatsOf(t, r); st["signed_ok"] != float64(1) {
		t.Fatalf("signed_ok: %v", st)
	}
}

func TestSignedWritesEnforceRefusesUnattributable(t *testing.T) {
	// The case of tests/test_relay_signed_writes.py where a signature attributes to no miner: the key is
	// valid and the signature verifies, but the registry does not say this address may write for this
	// miner. With no readable registry at all, the answer is the same.
	k := newTestKey(t)
	other := newTestKey(t)
	r := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r.registry = newFakeRegistry(map[string]string{"dm1abc": other.address})
	srv := testServer(t, r)
	body := []byte(`{"result":"ok"}`)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", body,
		swHeaders(t, k, "res", "j1__dm1abc", body, "dm1abc", 77))
	if code != http.StatusUnauthorized {
		t.Fatalf("a signature attributed to another operator: %d", code)
	}
	r2 := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	srv2 := testServer(t, r2)
	code, _, _ = postBody(t, srv2.URL, "res/j1__dm1abc", body,
		swHeaders(t, k, "res", "j1__dm1abc", body, "dm1abc", 77))
	if code != http.StatusUnauthorized {
		t.Fatalf("a signature with no registry at all: %d", code)
	}
}

func TestSignedWritesEnforceRefusesAnotherWrite(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_enforce_refuses_a_signature_made_for_ANOTHER_write:
	// the signature travels with its write and authorises no other. This is the impersonation the
	// shared token allows: writing under someone else's key.
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	srv := testServer(t, r)
	headers := swHeaders(t, k, "res", "j1__dm1abc", []byte(`{"result":"ok"}`), "dm1abc", 77)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"cheat"}`), headers)
	if code != http.StatusUnauthorized {
		t.Fatalf("another body: %d", code)
	}
	code, _, _ = postBody(t, srv.URL, "res/j1__dm1victim", []byte(`{"result":"ok"}`), headers)
	if code != http.StatusUnauthorized {
		t.Fatalf("another key: %d", code)
	}
	if st := signatureStatsOf(t, r); st["signed_ko"] != float64(2) {
		t.Fatalf("signed_ko: %v", st)
	}
}

func TestSignedWritesEnforceRefusesSomeoneElsesKey(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_enforce_refuses_someone_elses_key.
	k := newTestKey(t)
	other := newTestKey(t)
	headers := swHeaders(t, k, "res", "j1__dm1abc", []byte(`{"result":"ok"}`), "dm1abc", 77)
	headers[headerPubkey] = base64.StdEncoding.EncodeToString(other.pub)
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	srv := testServer(t, r)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`), headers)
	if code != http.StatusUnauthorized {
		t.Fatalf("a swapped key: %d", code)
	}
}

func TestSignedWritesIncompleteHeaderSet(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_enforce_refuses_an_INCOMPLETE_header_set: each field
	// is load-bearing; dropping any single one must refuse, and say which.
	k := newTestKey(t)
	for _, field := range signedHeaders {
		r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
		srv := testServer(t, r)
		headers := swHeaders(t, k, "res", "j1__dm1abc", []byte(`{"result":"ok"}`), "dm1abc", 77)
		delete(headers, field)
		code, body, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`), headers)
		if code != http.StatusUnauthorized {
			t.Fatalf("dropping %s: %d", field, code)
		}
		if !strings.Contains(string(body), field) {
			t.Fatalf("the refusal must name %s: %s", field, body)
		}
	}
}

func TestSignedWritesUnreadableSignatureKeepsServing(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_an_unreadable_signature_does_not_BRING_DOWN_the_
	// relay: malformed input arrives unauthenticated; it is a verdict, never an outage.
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r.registry = newFakeRegistry(map[string]string{"dm1abc": k.address})
	srv := testServer(t, r)
	headers := swHeaders(t, k, "res", "j1__dm1abc", []byte(`{"result":"ok"}`), "dm1abc", 77)
	headers[headerSig] = "not base64 at all !!"
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", []byte(`{"result":"ok"}`), headers)
	if code != http.StatusUnauthorized {
		t.Fatalf("a malformed signature: %d", code)
	}
	body := []byte(`{"result":"ok2"}`)
	code, _, _ = postBody(t, srv.URL, "res/j1__dm1abc", body,
		swHeaders(t, k, "res", "j1__dm1abc", body, "dm1abc", 78))
	if code != http.StatusOK {
		t.Fatalf("the relay must still serve: %d", code)
	}
}

func TestSignedWritesModePublishedNextToCounters(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_the_mode_is_published_NEXT_TO_its_counters: a plain
	// signed_ok: 0 means opposite things under off and under enforce.
	r := newTestRelay(t, func(c *config) { c.signMode = "observe" })
	if st := signatureStatsOf(t, r); st["mode"] != "observe" {
		t.Fatalf("mode: %v", st["mode"])
	}
}

func TestSignedWritesUnknownModeRefusesToStart(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_an_unknown_mode_refuses_to_START: a typo must not
	// silently mean off, which is a disarmed guard nobody can see.
	cfg := loadConfig(mapGetter{"DENDRA_RELAY_SIGN": "enfoce"}.Get, ".")
	if cfg.startErr == "" {
		t.Fatalf("the plausible typo was accepted as a mode")
	}
}

func TestSignedWritesRevealAttribution(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_enforce_ACCEPTS_the_primary_that_writes_its_own_
	// reveal, test_enforce_REFUSES_the_recipient_that_writes_someone_elses_reveal, and
	// test_the_attribution_rule_is_UNIFORM_across_kinds: the last segment of the key names the
	// author, for every kind, with no exception.
	prim := newTestKey(t)
	juror := newTestKey(t)
	registry := map[string]string{"dm1primary": prim.address, "dm1juror": juror.address}
	key := "j1__dm1juror__dm1primary"
	r := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r.registry = newFakeRegistry(registry)
	srv := testServer(t, r)
	code, _, _ := postBody(t, srv.URL, "reveal/"+key, []byte(`{"ct":"aa"}`),
		swHeaders(t, prim, "reveal", key, []byte(`{"ct":"aa"}`), "dm1primary", 9))
	if code != http.StatusOK {
		t.Fatalf("the author of a reveal must deposit it through the signed path: %d", code)
	}
	r2 := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r2.registry = newFakeRegistry(registry)
	srv2 := testServer(t, r2)
	code, _, _ = postBody(t, srv2.URL, "reveal/"+key, []byte(`{"ct":"bb"}`),
		swHeaders(t, juror, "reveal", key, []byte(`{"ct":"bb"}`), "dm1juror", 9))
	if code != http.StatusUnauthorized {
		t.Fatalf("the recipient is not the author: %d", code)
	}
	// The invariant, pinned for every kind: the last segment is the author.
	r3 := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r3.registry = newFakeRegistry(registry)
	srv3 := testServer(t, r3)
	for _, c := range []struct{ kind, key string }{
		{"res", "j1__dm1primary"},
		{"reveal", "j1__dm1juror__dm1primary"},
	} {
		body := []byte(`{"ct":"cc"}`)
		code, _, _ := postBody(t, srv3.URL, c.kind+"/"+c.key, body,
			swHeaders(t, prim, c.kind, c.key, body, "dm1primary", 10))
		if code != http.StatusOK {
			t.Fatalf("%s: the last segment names the author: %d", c.kind, code)
		}
	}
}

func TestSignedWritesControlOnRes(t *testing.T) {
	// tests/test_relay_signed_writes.py::test_the_same_writer_is_accepted_on_a_kind_whose_key_
	// names_it: the control. Identical identity and signing code on res, where the key segment is
	// the writer: accepted. Without it the reveal cases could read as a broken signature path.
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
	})
	r.registry = newFakeRegistry(map[string]string{"dm1abc": k.address})
	srv := testServer(t, r)
	body := []byte(`{"result":"ok"}`)
	code, _, _ := postBody(t, srv.URL, "res/j1__dm1abc", body,
		swHeaders(t, k, "res", "j1__dm1abc", body, "dm1abc", 77))
	if code != http.StatusOK {
		t.Fatalf("the control case: %d", code)
	}
}

// signatureStatsOf reads the signature block of /stats as a plain map.
func signatureStatsOf(t *testing.T, r *relay) map[string]any {
	t.Helper()
	var buf strings.Builder
	r.statsDoc().marshal(&buf)
	var doc struct {
		Signature map[string]any `json:"signature"`
	}
	if err := json.Unmarshal([]byte(buf.String()), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Signature
}
