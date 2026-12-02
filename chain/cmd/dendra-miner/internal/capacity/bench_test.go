package capacity

import "testing"

// --post-to reaches 127.0.0.1 itself and nothing else: user information, another host, https, no port.
func TestBenchTarget(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://127.0.0.1:8080/capacity":                 true,
		"http://127.0.0.1:9/capacity":                    true,
		"http://127.0.0.1:@elsewhere.example/capacity":   false,
		"http://127.0.0.1:8080@example.com/":             false,
		"http://user@127.0.0.1:8080/":                    false,
		"https://127.0.0.1:8080/":                        false,
		"http://127.0.0.1/":                              false,
		"http://127.0.0.1:0/":                            false,
		"http://127.0.0.10:80/":                          false,
		"http://localhost:80/":                           false,
		"http://[::1]:80/":                               false,
		"http://127.0.0.1:80.elsewhere.example/capacity": false,
		"": false,
	} {
		if got := BenchTarget(raw); got != want {
			t.Errorf("BenchTarget(%q) = %v, want %v", raw, got, want)
		}
	}
}

// json.dumps with ensure_ascii escapes `DEL` (U+007F), in a string written here and in the inventory copied.
func TestQuoteAndASCIIEscapeDEL(t *testing.T) {
	bs := string(rune(92))
	del := string(rune(0x7f))
	if got, want := Quote("a"+del+"b~"), `"a`+bs+`u007fb~"`; got != want {
		t.Fatalf("Quote %q, want %q", got, want)
	}
	if got, want := string(ASCII([]byte(`{"cpu":"a`+del+`b~"}`))), `{"cpu":"a`+bs+`u007fb~"}`; got != want {
		t.Fatalf("ASCII %q, want %q", got, want)
	}
}
