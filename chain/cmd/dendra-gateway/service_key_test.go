package main

import (
	"testing"
)

// The gateway signs with the key its tier names: the subsidy account of the Reserve when the
// free tier is on, the paid account when it is off. The deployment reads the same two
// variables to fund that one account, so a divergence here would fund an account that never
// signs, or sign with one that never got funds.

func Test_the_gateway_key_is_the_one_the_gateway_signs_with(t *testing.T) {
	for _, c := range []struct {
		freeTier string // as the environment carries it; "" in the map reads as unset
		want     string
	}{
		{"", "gw"},  // unset: the free tier is on by default
		{"1", "gw"}, // explicit on
		{"0", "paid"},
		{"true", "paid"},
	} {
		cfg, err := loadConfig(envReader(map[string]string{
			"DENDRA_SUBSIDY_CLIENT": "gw", "DENDRA_CLIENT": "paid",
			"DENDRA_FREE_TIER": c.freeTier,
		}))
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		got := cfg.paidClient
		if cfg.freeTier {
			got = cfg.subsidyClient
		}
		if got != c.want {
			t.Errorf("DENDRA_FREE_TIER=%q: the gateway signs with %q, want %q", c.freeTier, got, c.want)
		}
	}
}

// An explicitly empty flag selects paid mode, as in the Python gateway.
func Test_an_empty_free_tier_value_selects_paid(t *testing.T) {
	values := map[string]string{"DENDRA_FREE_TIER": ""}
	cfg, err := loadConfig(envReader(values), func(name string) (string, bool) { v, ok := values[name]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.freeTier {
		t.Error("an empty DENDRA_FREE_TIER must select paid mode")
	}
}
