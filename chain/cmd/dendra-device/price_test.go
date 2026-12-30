package main

import (
	"strings"
	"testing"
)

func TestFormatAndParseDNDR(t *testing.T) {
	for u, want := range map[uint64]string{1: "0.000001 DNDR", 1000: "0.001 DNDR", 1_000_000: "1 DNDR", 1_500_000: "1.5 DNDR", 12_345_678: "12.345678 DNDR"} {
		if got := formatDNDR(u); got != want {
			t.Errorf("format %d = %q, want %q", u, got, want)
		}
		back, err := parseDNDR(strings.TrimSuffix(want, " DNDR"))
		if err != nil || back != u {
			t.Errorf("parse %q = %d, %v, want %d", want, back, err, u)
		}
	}
	for _, bad := range []string{"", "0", "0.0", "-1", "1e3", "1.0000001", "abc", ".", "1,5", "99999999999999999999"} {
		if _, err := parseDNDR(bad); err == nil {
			t.Errorf("parseDNDR(%q) was accepted", bad)
		}
	}
}

var oneModel = []workModel{{ID: "m1", MinFee: 1000, PriceIn: 100_000, PriceOut: 200_000}}

func TestPriceIsTheLargerOfTheRegistryAndTheRelay(t *testing.T) {
	enforced := jobsParams{Enforced: true}
	// 4000 characters in (1000 tokens) and 100000 out: 100 + 20000 udndr by the registry's formula.
	prompt := strings.Repeat("a", 4000)
	q, err := priceQuestion(prompt, 100_000, enforced, oneModel, "", 1000, 0, 0)
	if err != nil || q.RegistryFee != 20_100 || q.Escrow != 20_100 || q.Model != "m1" {
		t.Fatalf("registry larger: %+v %v", q, err)
	}
	// The floor of the registry applies to a small question, the relay's price above it wins.
	q, err = priceQuestion("a", 10, enforced, oneModel, "m1", 1000, 0, 0)
	if err != nil || q.Escrow != 1000 {
		t.Fatalf("floor: %+v %v", q, err)
	}
	q, err = priceQuestion("a", 10, enforced, oneModel, "m1", 5000, 0, 0)
	if err != nil || q.Escrow != 5000 {
		t.Fatalf("relay larger: %+v %v", q, err)
	}
	// The network-info file's price counts too, when above the relay's.
	q, err = priceQuestion("a", 10, enforced, oneModel, "m1", 1000, 7000, 0)
	if err != nil || q.Escrow != 7000 {
		t.Fatalf("network-info larger: %+v %v", q, err)
	}
}

func TestPriceRefusesWhatItCannotPrice(t *testing.T) {
	enforced := jobsParams{Enforced: true}
	cases := []struct {
		name  string
		call  func() (*quote, error)
		fault string
	}{
		{"no relay price", func() (*quote, error) { return priceQuestion("a", 10, enforced, oneModel, "", 0, 0, 0) }, "request price"},
		{"no model", func() (*quote, error) { return priceQuestion("a", 10, enforced, nil, "", 1000, 0, 0) }, "no priced"},
		{"unknown model", func() (*quote, error) { return priceQuestion("a", 10, enforced, oneModel, "zz", 1000, 0, 0) }, "zz"},
		{"two models, none named", func() (*quote, error) {
			return priceQuestion("a", 10, enforced, append(oneModel, workModel{"m2", 1, 1, 1}), "", 1000, 0, 0)
		}, "--model"},
		{"zero output cap", func() (*quote, error) { return priceQuestion("a", 0, enforced, oneModel, "", 1000, 0, 0) }, "output cap"},
		{"no registry, no fee", func() (*quote, error) { return priceQuestion("a", 10, jobsParams{}, nil, "", 1000, 0, 0) }, "--fee-dndr"},
		{"no registry, a model named", func() (*quote, error) { return priceQuestion("a", 10, jobsParams{}, nil, "m1", 1000, 0, 5000) }, "drop --model"},
		{"no registry, fee under the relay's", func() (*quote, error) { return priceQuestion("a", 10, jobsParams{}, nil, "", 1000, 0, 500) }, "below"},
	}
	for _, c := range cases {
		if q, err := c.call(); err == nil || !strings.Contains(err.Error(), c.fault) {
			t.Errorf("%s: %+v, %v (want an error naming %q)", c.name, q, err, c.fault)
		}
	}
	if q, err := priceQuestion("a", 10, jobsParams{}, nil, "", 1000, 0, 5000); err != nil || q.Escrow != 5000 || q.Model != "" {
		t.Errorf("explicit fee: %+v %v", q, err)
	}
}

func TestSafeTextStripsTheTerminalControls(t *testing.T) {
	got := safeText("ok\x1b[2J\x07line\nnext\ttab\u202e")
	if strings.ContainsRune(got, 0x1b) || strings.ContainsRune(got, 7) || !strings.Contains(got, "line\nnext\ttab") {
		t.Fatalf("got %q", got)
	}
	if clipText(strings.Repeat(string(rune(0xe9)), 500), 10) != strings.Repeat(string(rune(0xe9)), 10)+"..." {
		t.Fatal("clip counts bytes, not characters")
	}
}

func TestChooseModelNeedsANameAmongSeveral(t *testing.T) {
	two := []workModel{{ID: "text-a"}, {ID: "text-b"}}
	if m, err := chooseModel("", two[:1]); err != nil || m.ID != "text-a" {
		t.Errorf("one model in force: %q, %v", m.ID, err)
	}
	if m, err := chooseModel("text-b", two); err != nil || m.ID != "text-b" {
		t.Errorf("the model named: %q, %v", m.ID, err)
	}
	for _, c := range []struct {
		named, says string
		models      []workModel
	}{
		{"", "name one with --model", two},
		{"text-c", "not a priced text model in force", two},
		{"", "no priced text model", nil},
	} {
		if _, err := chooseModel(c.named, c.models); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%q among %d: %v, want a refusal that says %q", c.named, len(c.models), err, c.says)
		}
	}
}
