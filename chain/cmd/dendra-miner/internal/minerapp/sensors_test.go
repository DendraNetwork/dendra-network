//go:build linux

package minerapp

import "testing"

func TestSensorText(t *testing.T) {
	for input, want := range map[string]string{"42000": "42", "0": "0", "nan": "", "NaN": "", "-20": "", "N/A": "", "160000": ""} {
		if got := sensorText(input, 1000, 150); got != want {
			t.Fatalf("%s gave %q", input, got)
		}
	}
}
