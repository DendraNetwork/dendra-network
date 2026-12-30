package modelname

import (
	"strings"
	"testing"
)

func TestRegistryID(t *testing.T) {
	for id, want := range map[string]bool{
		"": false, "-start": false, "bad name": false, "id\n": false, "qwen3.8-27b-q6": true,
		"a" + strings.Repeat("x", 127): true, strings.Repeat("x", 129): false, "Org/X.1:q4_K-M": true,
	} {
		if ValidID(id) != want {
			t.Errorf("%q: want valid=%t", id, want)
		}
	}
}
