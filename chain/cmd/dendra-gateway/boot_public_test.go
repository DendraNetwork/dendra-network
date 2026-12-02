package main

import (
	"strings"
	"testing"
)

// Start-up refusals under public exposure. The prototype measures them on the real process,
// because its guards live in main() and end in sys.exit; here the same guards live in
// checkBoot, which main() turns into the exit code and the message, so the same two things
// are asserted: the code, and a message that names what must be set. A silent refusal gets
// worked around by disarming the guard, which is why the message is part of the check.

func refusalOf(t *testing.T, values map[string]string) (int, string) {
	t.Helper()
	cfg, err := loadConfig(envReader(values))
	if err != nil {
		t.Fatalf("loadConfig refused before the guards: %v", err)
	}
	return checkBoot(cfg)
}

func Test_gateway_refuses_an_unexpected_public_flag_value(t *testing.T) {
	// Unification witness: the same DENDRA_PUBLIC must produce the same verdict on both
	// sides of the stack, and a value outside the closed vocabulary is never interpreted.
	code, msg := refusalOf(t, map[string]string{
		"DENDRA_PUBLIC": "ture", "DENDRA_GW_HOST": "127.0.0.1",
		"DENDRA_API_KEY": strings.Repeat("b", 32), "DENDRA_GW_PORT": "18651",
	})
	if code != 2 {
		t.Errorf("expected a refusal with exit code 2, got %d", code)
	}
	if !strings.Contains(msg, "DENDRA_PUBLIC") {
		t.Errorf("the refusal must name the variable, got: %s", msg)
	}
}

func Test_gateway_refuses_public_without_a_key(t *testing.T) {
	code, msg := refusalOf(t, map[string]string{
		"DENDRA_PUBLIC": "yes", "DENDRA_GW_HOST": "127.0.0.1",
		"DENDRA_API_KEY": "", "DENDRA_GW_PORT": "18652",
	})
	if code != 2 {
		t.Errorf("expected a refusal with exit code 2, got %d", code)
	}
	if !strings.Contains(msg, "DENDRA_API_KEY") {
		t.Errorf("the refusal must name what must be set, got: %s", msg)
	}
}

// The two remaining guards of the same family, which the gateway bench of the prototype
// carries on the relay side and in the configuration: a non-local bind without a key, and a
// free tier reachable from outside with memory-only counters. Same shape: code 2, the
// variable named.
func Test_gateway_refuses_a_non_local_bind_without_a_key(t *testing.T) {
	code, msg := refusalOf(t, map[string]string{
		"DENDRA_GW_HOST": "0.0.0.0", "DENDRA_API_KEY": "",
	})
	if code != 2 {
		t.Errorf("expected a refusal with exit code 2, got %d", code)
	}
	if !strings.Contains(msg, "DENDRA_API_KEY") || !strings.Contains(msg, "127.0.0.1") {
		t.Errorf("the refusal must name the key and the loopback fix, got: %s", msg)
	}
}

func Test_gateway_refuses_a_non_local_free_tier_without_a_quota_file(t *testing.T) {
	code, msg := refusalOf(t, map[string]string{
		"DENDRA_GW_HOST": "0.0.0.0", "DENDRA_API_KEY": strings.Repeat("k", 32),
		"DENDRA_QUOTA_FILE": "",
	})
	if code != 2 {
		t.Errorf("expected a refusal with exit code 2, got %d", code)
	}
	if !strings.Contains(msg, "DENDRA_QUOTA_FILE") {
		t.Errorf("the refusal must name the quota file, got: %s", msg)
	}
}

// Test_a_public_boot_with_a_strong_key_is_refused_by_nothing is the witness of the other
// direction: the same configuration with the file set must pass the guards, so a fix that
// turned every boot into a refusal fails this test.
func Test_a_public_boot_with_a_strong_key_is_refused_by_nothing(t *testing.T) {
	code, msg := refusalOf(t, map[string]string{
		"DENDRA_GW_HOST": "0.0.0.0", "DENDRA_API_KEY": strings.Repeat("k", 32),
		"DENDRA_QUOTA_FILE": "/var/lib/dendra/quota.json", "DENDRA_FREE_TIER": "1",
	})
	if code != 0 {
		t.Errorf("this boot must pass the guards, got code %d: %s", code, msg)
	}
}
