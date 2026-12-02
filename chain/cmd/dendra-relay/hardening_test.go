package main

// Translated from tests/test_relay_hardening.py: token authentication, per-IP rate limiting, the
// public-exposure verdict, the attestation verdict, the counted previous token, the silent access
// log, and observability without the paths. Every HTTP case runs a real relay over an ephemeral
// loopback port.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const hardeningStrong = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// hardeningServer boots a relay with a config the test sets and serves it on loopback.
func hardeningServer(t *testing.T, mutate func(*config)) (*relay, *httptest.Server) {
	t.Helper()
	r := newTestRelay(t, mutate)
	return r, testServer(t, r)
}

func TestHardeningTokenAuthRequiredWhenConfigured(t *testing.T) {
	// tests/test_relay_hardening.py::test_token_auth_required_when_configured.
	r, srv := hardeningServer(t, func(c *config) { c.token = "s3cret" })
	_ = r
	code, _, _ := postBody(t, srv.URL, "pub/m1", []byte(`{"pub":"ab"}`), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("POST /pub without a token: %d, want 401", code)
	}
	code, _, _ = postBody(t, srv.URL, "pub/m1", []byte(`{"pub":"ab"}`),
		map[string]string{"X-Dendra-Token": "s3cret"})
	if code != http.StatusOK {
		t.Fatalf("POST /pub with the token: %d, want 200", code)
	}
	// GET /list is the work queue: a token there would leave a joined miner waiting forever with
	// no error, and the chain already publishes the same assignment.
	code, _, _ = getBody(t, srv.URL, "list", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /list without a token: %d, want 200 (the work queue is open)", code)
	}
	// The other half, which is what a token still buys: writing to that queue stays shut.
	code, _, _ = postBody(t, srv.URL, "list", []byte("{}"), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("POST /list without a token: %d, want 401", code)
	}
	// /stats is not on the path to receiving work, so it stays on the token.
	code, _, _ = getBody(t, srv.URL, "stats", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("GET /stats without a token: %d, want 401", code)
	}
}

func TestHardeningNoTokenBackwardCompatible(t *testing.T) {
	// tests/test_relay_hardening.py::test_no_token_backward_compatible.
	_, srv := hardeningServer(t, func(c *config) { c.token = "" })
	code, _, _ := getBody(t, srv.URL, "list", nil)
	if code != http.StatusOK {
		t.Fatalf("local mode: %d, want 200", code)
	}
}

func TestHardeningRateLimitBlocksFlood(t *testing.T) {
	// tests/test_relay_hardening.py::test_rate_limit_blocks_flood.
	_, srv := hardeningServer(t, func(c *config) { c.token = ""; c.rateMax = 5; c.rateWindow = 100 })
	var codes []int
	for i := 0; i < 12; i++ {
		code, _, _ := getBody(t, srv.URL, "list", nil)
		codes = append(codes, code)
	}
	flooded := false
	for _, c := range codes {
		if c == http.StatusTooManyRequests {
			flooded = true
		}
	}
	if !flooded {
		t.Fatalf("no 429 under the flood: %v", codes)
	}
	for i, c := range codes[:5] {
		if c != http.StatusOK {
			t.Fatalf("request %d answered %d, want 200: %v", i, c, codes)
		}
	}
}

func TestVerdictExposureCases(t *testing.T) {
	// tests/test_relay_hardening.py::test_public_without_a_token_refuses_startup,
	// test_public_token_too_short_refuses, test_public_previous_token_too_short_refuses,
	// test_an_empty_previous_token_stays_inert, test_public_with_two_strong_tokens_starts,
	// test_an_open_bind_without_a_token_refuses_even_without_public,
	// test_an_open_bind_WITH_a_token_starts, test_localhost_without_a_token_stays_ok,
	// test_an_empty_address_is_a_network_listen_not_a_loopback.
	v := verdictExposure("", "", "0.0.0.0", true)
	if v.outcome != "REFUSE" || !strings.Contains(v.message, "without DENDRA_RELAY_TOKEN") {
		t.Fatalf("public without a token: %+v", v)
	}
	v = verdictExposure("short", "", "0.0.0.0", true)
	if v.outcome != "REFUSE" || !strings.Contains(v.message, "too short") {
		t.Fatalf("a short token: %+v", v)
	}
	v = verdictExposure(hardeningStrong, "a", "0.0.0.0", true)
	if v.outcome != "REFUSE" || !strings.Contains(v.message, "TOKEN_PREV") {
		t.Fatalf("a short previous token: %+v", v)
	}
	v = verdictExposure(hardeningStrong, "", "0.0.0.0", true)
	if v.outcome != "OK" {
		t.Fatalf("an empty previous token must stay inert: %+v", v)
	}
	v = verdictExposure(hardeningStrong, "bbbbbbbbbbbbbbbb", "0.0.0.0", true)
	if v.outcome != "OK" {
		t.Fatalf("a correct rotation must start: %+v", v)
	}
	v = verdictExposure("", "", "0.0.0.0", false)
	if v.outcome != "REFUSE" || !strings.Contains(v.message, "DENDRA_RELAY_TOKEN") || !strings.Contains(v.message, "127.0.0.1") {
		t.Fatalf("an open bind without a token: %+v", v)
	}
	v = verdictExposure(hardeningStrong, "", "0.0.0.0", false)
	if v.outcome != "OK" {
		t.Fatalf("an open bind with a token must start: %+v", v)
	}
	v = verdictExposure("", "", "127.0.0.1", false)
	if v.outcome != "OK" {
		t.Fatalf("localhost without a token: %+v", v)
	}
	v = verdictExposure("", "", "", false)
	if v.outcome != "REFUSE" {
		t.Fatalf("an empty address listens on every interface: %+v", v)
	}
}

func TestThePublicTriggerVocabulary(t *testing.T) {
	// tests/test_relay_hardening.py::test_the_public_trigger_is_tested_too.
	for _, armed := range []string{"1", " 1 ", "true", "TRUE", "yes", "Yes", "on"} {
		if pub, err := publicEnabled(armed); !pub || err != "" {
			t.Fatalf("%q must arm public exposure", armed)
		}
	}
	for _, inert := range []string{"", "0", "no", "false", "off", " OFF "} {
		if pub, err := publicEnabled(inert); pub || err != "" {
			t.Fatalf("%q must not arm public exposure", inert)
		}
	}
}

func TestAnUnexpectedPublicFlagRefuses(t *testing.T) {
	// tests/test_relay_hardening.py::test_an_unexpected_flag_value_REFUSES_instead_of_falling_
	// back_to_permissive, and test_an_unexpected_flag_value_is_HELD_for_refusal_at_startup.
	for _, absurd := range []string{"2", "enabled", "ture", "true!", "-1"} {
		pub, err := publicEnabled(absurd)
		if pub || err == "" {
			t.Fatalf("%q must be an error, never not-public", absurd)
		}
		if !strings.Contains(err, "DENDRA_PUBLIC") {
			t.Fatalf("the error does not name the variable: %s", err)
		}
	}
	cfg := loadConfig(mapGetter{"DENDRA_PUBLIC": "ture"}.Get, ".")
	if cfg.public || cfg.publicErr == "" {
		t.Fatalf("the loader must hold the unexpected value for the startup refusal")
	}
}

func TestVerdictAttestationCases(t *testing.T) {
	// tests/test_relay_hardening.py::test_requiring_without_an_allow_list_refuses_startup,
	// test_requiring_without_an_allow_list_refuses_even_outside_public,
	// test_requiring_with_an_allow_list_starts, test_public_without_the_requirement_starts_but_
	// says_so, test_a_closed_stack_with_nothing_stays_silent.
	v := verdictAttestation(true, true, map[string]bool{})
	if v.outcome != "REFUSE" || !strings.Contains(v.message, "DENDRA_ATTEST_ALLOW") {
		t.Fatalf("required without an allow-list: %+v", v)
	}
	v = verdictAttestation(false, true, map[string]bool{})
	if v.outcome != "REFUSE" {
		t.Fatalf("the defect is the empty allow-list, not the exposure: %+v", v)
	}
	v = verdictAttestation(true, true, map[string]bool{strings.Repeat("a", 64): true})
	if v.outcome != "OK" {
		t.Fatalf("an allow-list makes the gate usable: %+v", v)
	}
	v = verdictAttestation(true, false, map[string]bool{})
	if v.outcome != "OK" || v.message == "" || !strings.Contains(v.message, "not enforced") {
		t.Fatalf("serving public without attestation must be stated: %+v", v)
	}
	v = verdictAttestation(false, false, map[string]bool{})
	if v.outcome != "OK" || v.message != "" {
		t.Fatalf("a closed stack that asks for nothing gets no warning: %+v", v)
	}
}

func TestPublicAloneDoesNotArmAttestation(t *testing.T) {
	// tests/test_relay_hardening.py::test_public_alone_does_NOT_arm_attestation and
	// test_the_variable_arms_the_gate_wherever_we_are and
	// test_a_closed_stack_leaves_the_gate_to_the_operator.
	cfg := loadConfig(mapGetter{"DENDRA_PUBLIC": "1"}.Get, ".")
	if !cfg.public || cfg.publicErr != "" || cfg.attestRequire {
		t.Fatalf("DENDRA_PUBLIC=1 alone must not arm the gate: %+v", cfg)
	}
	cfg = loadConfig(mapGetter{"DENDRA_PUBLIC": "1", "DENDRA_ATTEST_REQUIRE": "1"}.Get, ".")
	if !cfg.public || !cfg.attestRequire {
		t.Fatalf("the variable must arm the gate under public exposure")
	}
	cfg = loadConfig(mapGetter{"DENDRA_ATTEST_REQUIRE": "1"}.Get, ".")
	if cfg.public || !cfg.attestRequire {
		t.Fatalf("the variable must arm the gate on a closed stack too")
	}
	cfg = loadConfig(mapGetter{}.Get, ".")
	if cfg.public || cfg.attestRequire {
		t.Fatalf("a closed stack does not arm the gate by default")
	}
}

func TestThePreviousTokenIsAcceptedAndCounted(t *testing.T) {
	// tests/test_relay_hardening.py::test_the_previous_token_is_really_accepted_and_counted,
	// measured on the real server: the short previous token opens /stats and the counter rises.
	r, srv := hardeningServer(t, func(c *config) {
		c.token = hardeningStrong
		c.tokenPrev = "a"
	})
	r.mu.Lock()
	r.prevHits = 0
	r.mu.Unlock()
	code, _, _ := getBody(t, srv.URL, "stats", map[string]string{"X-Dendra-Token": "a"})
	if code != http.StatusOK {
		t.Fatalf("the short previous token is accepted by the auth check: %d", code)
	}
	if got := r.prevUses(); got != 1 {
		t.Fatalf("every use of the previous token must be counted: %d", got)
	}
	code, _, _ = getBody(t, srv.URL, "stats", map[string]string{"X-Dendra-Token": "z"})
	if code != http.StatusUnauthorized {
		t.Fatalf("an unknown token must stay refused: %d", code)
	}
}

func TestTheAccessLogIsSilent(t *testing.T) {
	// tests/test_relay_hardening.py::test_the_access_log_is_SILENT_and_that_is_a_guard.
	// The property: the relay writes nothing per request, whatever the request carried. A path
	// carrying identifiers goes through the handler, and nothing reaches stdout but the store
	// alarms, which name categories and never keys.
	r := newTestRelay(t, func(c *config) { c.token = hardeningStrong })
	srv := testServer(t, r)
	jid, mid := "job1785333936418", "miner7"
	out := captureStdout(t, func() {
		postBody(t, srv.URL, "pub/"+jid+"__"+mid, []byte(`{"pub":"ab"}`),
			map[string]string{"X-Dendra-Token": hardeningStrong})
		getBody(t, srv.URL, "list", nil)
		getBody(t, srv.URL, "stats", map[string]string{"X-Dendra-Token": hardeningStrong})
	})
	if strings.Contains(out, jid) || strings.Contains(out, mid) {
		t.Fatalf("the relay logged an identifier: %q", out)
	}
}

func TestCountersRiseByCode(t *testing.T) {
	// tests/test_relay_hardening.py::test_the_counters_rise_by_CODE_without_being_set_branch_by_
	// branch: the counting lives in send, so a code nobody planned for is counted too.
	r, srv := hardeningServer(t, func(c *config) { c.token = hardeningStrong })
	getBody(t, srv.URL, "stats", nil)                                                              // 401
	getBody(t, srv.URL, "list", map[string]string{"X-Dendra-Token": hardeningStrong})              // 200
	getBody(t, srv.URL, "route/unknown/xxx", map[string]string{"X-Dendra-Token": hardeningStrong}) // 404
	doc := r.statsDoc()
	counters, _ := doc.vals["counters"].(*orderedMap)
	if counters == nil {
		t.Fatalf("no counters in /stats")
	}
	if int64Of(counters.vals["http_401"]) != 1 {
		t.Fatalf("the auth refusal must be counted: %v", counters.vals["http_401"])
	}
	if int64Of(counters.vals["http_404"]) != 1 {
		t.Fatalf("the unknown route must be counted: %v", counters.vals["http_404"])
	}
	if int64Of(counters.vals["http_200"]) < 1 {
		t.Fatalf("the 200 must be counted")
	}
}

func TestStatsExposesTheSignal(t *testing.T) {
	// tests/test_relay_hardening.py::test_stats_exposes_the_F1_signal_occupancy_and_cap and
	// test_stats_is_GUARDED_by_the_token.
	r, srv := hardeningServer(t, func(c *config) { c.token = hardeningStrong })
	code, body, _ := getBody(t, srv.URL, "stats", map[string]string{"X-Dendra-Token": hardeningStrong})
	if code != http.StatusOK {
		t.Fatalf("stats: %d", code)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"occupation", "legacy_entry_cap", "counters", "retention_s", "uptime_s", "prev_token_uses"} {
		if _, ok := doc[k]; !ok {
			t.Fatalf("%s is missing from /stats", k)
		}
	}
	if cap, ok := doc["legacy_entry_cap"].(float64); !ok || cap <= 0 {
		t.Fatalf("legacy_entry_cap=%v", doc["legacy_entry_cap"])
	}
	occupation, _ := doc["occupation"].(map[string]any)
	for _, kind := range []string{"pub", "req", "res"} {
		if _, ok := occupation[kind]; !ok {
			t.Fatalf("occupation is missing %s", kind)
		}
	}
	_ = r
	code, _, _ = getBody(t, srv.URL, "stats", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("stats without a token: %d, want 401", code)
	}
}

func TestNoIdentifierLeaksThroughTheCountersHTTP(t *testing.T) {
	// tests/test_relay_hardening.py::test_NO_identifier_leaks_through_the_counters, over HTTP: a
	// key carrying identifiers is deposited, then no fragment of it may appear in /stats, and the
	// deposit must have been counted for the witness to mean anything.
	_, srv := hardeningServer(t, func(c *config) { c.token = hardeningStrong })
	jid, mid := "job1785333936418", "miner7"
	code, _, _ := postBody(t, srv.URL, "pub/"+jid+"__"+mid, []byte(`{"pub":"ab"}`),
		map[string]string{"X-Dendra-Token": hardeningStrong})
	if code != http.StatusOK {
		t.Fatalf("the deposit: %d", code)
	}
	code, body, _ := getBody(t, srv.URL, "stats", map[string]string{"X-Dendra-Token": hardeningStrong})
	if code != http.StatusOK {
		t.Fatal(code)
	}
	raw := string(body)
	for _, leak := range []string{jid, mid, jid + "__" + mid} {
		if strings.Contains(raw, leak) {
			t.Fatalf("/stats carries an identifier (%s): %.200s", leak, raw)
		}
	}
	var doc struct {
		Occupation map[string]int `json:"occupation"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Occupation["pub"] < 1 {
		t.Fatalf("the deposit was not counted: the witness would prove nothing")
	}
}
