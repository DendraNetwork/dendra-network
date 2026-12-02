package units

import "testing"

func TestDNDRWritesTheDecimalsItNeeds(t *testing.T) {
	for udndr, want := range map[uint64]string{
		0: "0 DNDR", 1: "0.000001 DNDR", 18000: "0.018 DNDR", 250: "0.00025 DNDR", 1000000: "1 DNDR",
		20000000: "20 DNDR", 19333333: "19.333333 DNDR", 100000: "0.1 DNDR", 10500000: "10.5 DNDR",
		18446744073709551615: "18446744073709.551615 DNDR",
	} {
		if got := DNDR(udndr); got != want {
			t.Errorf("DNDR(%d) = %q, want %q", udndr, got, want)
		}
	}
	if got := Technical(250); got != "0.00025 DNDR (250 udndr)" {
		t.Errorf("Technical(250) = %q", got)
	}
}
