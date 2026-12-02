package main

// Translated from tests/test_kit_floor.py: the forms of the kit floor, its three states, and the
// comparison at the deadline — one second before it the floor applies to nothing, at the deadline
// and one second after it the floor applies. The mutation harness of the suite (mutated copies of
// the module must each fail a named case) is a bench of the bench and is not translated; the
// properties the mutations protect are the cases themselves, which this file holds directly.

import (
	"strings"
	"testing"
	"time"
)

// kitDeadlineText and kitDeadlineSeconds are the reference instant of the suite.
const kitDeadlineText = "2031-05-06T07:08:09Z"

var kitDeadlineSeconds = float64(time.Date(2031, 5, 6, 7, 8, 9, 0, time.UTC).Unix())

func TestKitMinForms(t *testing.T) {
	// tests/test_kit_floor.py, the MIN_OK and MIN_BAD tables.
	ok := map[string]int64{
		"1": 1, "3": 3, " 3 ": 3, "999999999": 999999999,
	}
	for raw, want := range ok {
		got, err := parseKitMin(raw)
		if err != nil || got != want {
			t.Fatalf("min %q -> %d, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"0", "00", "03", "-1", "+3", "x", "3.0", "3 4", "1000000000",
		"1234567890", "²", "٣", "３", "3.0 "} {
		if got, err := parseKitMin(raw); err == nil {
			t.Fatalf("min %q accepted as %d", raw, got)
		}
	}
	// The values of another type cannot reach the reader: the signatures take strings.
	if _, err := parseKitMin(""); err != nil {
		t.Fatalf("an empty floor reads as unset")
	}
}

func TestKitDeadlineForms(t *testing.T) {
	// tests/test_kit_floor.py, the DEADLINE_OK and DEADLINE_BAD tables.
	if got, err := parseKitDeadline(kitDeadlineText); err != nil || got != kitDeadlineSeconds {
		t.Fatalf("deadline %q -> %v, %v", kitDeadlineText, got, err)
	}
	if got, err := parseKitDeadline(" " + kitDeadlineText + " "); err != nil || got != kitDeadlineSeconds {
		t.Fatalf("a padded deadline must read: %v %v", got, err)
	}
	if got, err := parseKitDeadline("1970-01-01T00:00:10Z"); err != nil || got != 10.0 {
		t.Fatalf("1970 instant -> %v, %v", got, err)
	}
	for _, raw := range []string{
		"2031-05-06 07:08:09", "2031-05-06T07:08:09", "2031-05-06T07:08:09+00:00",
		"2031-05-06T07:08:09z", "2031-5-6T7:8:9Z", "2031-02-30T00:00:00Z", "2031-05-06T24:00:00Z",
		"2031-05-06T23:59:60Z", "2031-05-06T07:08:09ZZ", "x2031-05-06T07:08:09Z",
	} {
		if got, err := parseKitDeadline(raw); err == nil {
			t.Fatalf("deadline %q accepted as %v", raw, got)
		}
	}
}

func TestKitPolicyThreeStates(t *testing.T) {
	// tests/test_kit_floor.py: dormant, half, armed — and every broken half errors.
	if p := kitPolicyFromEnv("", ""); p.floor != 0 || p.deadlineTS != 0 || p.err != "" {
		t.Fatalf("dormant: %+v", p)
	}
	if p := kitPolicyFromEnv("3", ""); p.err == "" || p.floor != 0 {
		t.Fatalf("half floor: %+v", p)
	}
	if p := kitPolicyFromEnv("", kitDeadlineText); p.err == "" || p.floor != 0 {
		t.Fatalf("half deadline: %+v", p)
	}
	p := kitPolicyFromEnv("3", kitDeadlineText)
	if p.floor != 3 || p.deadlineTS != kitDeadlineSeconds || p.err != "" {
		t.Fatalf("armed: %+v", p)
	}
	for _, bad := range []string{"0", "00", "03", "1234567890", "²", "v0.2.2"} {
		if p := kitPolicyFromEnv(bad, kitDeadlineText); p.err == "" {
			t.Fatalf("pair with min %q accepted", bad)
		}
	}
	for _, bad := range []string{"2031-5-6T7:8:9Z", "2031-02-30T00:00:00Z", "2031-05-06 07:08:09"} {
		if p := kitPolicyFromEnv("3", bad); p.err == "" {
			t.Fatalf("pair with deadline %q accepted", bad)
		}
	}
}

func TestKitFloorAtTheDeadline(t *testing.T) {
	// tests/test_kit_floor.py: the comparison at the deadline, included.
	floor, ts := int64(3), kitDeadlineSeconds
	if got, err := floorInForce(floor, ts, ts-1); err != nil || got != 0 {
		t.Fatalf("D-1 applies %d", got)
	}
	if got, err := floorInForce(floor, ts, ts); err != nil || got != 3 {
		t.Fatalf("D applies %d", got)
	}
	if got, err := floorInForce(floor, ts, ts+1); err != nil || got != 3 {
		t.Fatalf("D+1 applies %d", got)
	}
	if got, err := floorInForce(0, 0, ts+1); err != nil || got != 0 {
		t.Fatalf("dormant applies %d", got)
	}
	if _, err := floorInForce(3, 0, ts); err == nil {
		t.Fatalf("a floor without a deadline was read as a policy")
	}
	if _, err := floorInForce(0, ts, ts); err == nil {
		t.Fatalf("a deadline without a floor was read as a policy")
	}
}

func TestVerdictKitPolicy(t *testing.T) {
	// test_relay_access.py (D1): a policy in error refuses to start; a dormant one starts and says
	// so; an armed one is announced as such.
	if v := verdictKitPolicy(kitPolicy{err: "half set"}, 0); v.outcome != "REFUSE" {
		t.Fatalf("a policy in error: %+v", v)
	}
	if v := verdictKitPolicy(kitPolicy{}, 0); v.outcome != "OK" {
		t.Fatalf("a dormant policy: %+v", v)
	}
	past := kitPolicyFromEnv("3", "2020-01-01T00:00:00Z")
	if v := verdictKitPolicy(past, kitDeadlineSeconds); v.outcome != "OK" ||
		!strings.Contains(v.message, "armed") {
		t.Fatalf("an armed policy: %+v", v)
	}
	future := kitPolicyFromEnv("3", "2999-01-01T00:00:00Z")
	if v := verdictKitPolicy(future, kitDeadlineSeconds); v.outcome != "OK" ||
		!strings.Contains(v.message, "announced") {
		t.Fatalf("an announced policy: %+v", v)
	}
}
