package hwsend

import (
	"strings"
	"testing"
)

// e writes a backslash for each "~": the expected texts below are Python's own answers
// (python3 json.dumps, repr, str and bytes.decode on the same inputs), escapes included.
func e(s string) string { return strings.ReplaceAll(s, "~", string(rune(92))) }

func TestFloatReprIsPythons(t *testing.T) {
	cases := map[float64]string{450.0: "450.0", 1e16: "1e+16", 1e15: "1000000000000000.0", 1.5e16: "1.5e+16",
		1e-05: "1e-05", 0.0001: "0.0001", 123456789.123: "123456789.123", 1e100: "1e+100", 2.5e-7: "2.5e-07",
		0.1: "0.1", 1e22: "1e+22", 5e-324: "5e-324", 12.34: "12.34"}
	for f, want := range cases {
		if got := FloatRepr(f); got != want {
			t.Errorf("FloatRepr(%v) = %q, Python writes %q", f, got, want)
		}
	}
	if got := FloatRepr(-1 * 0.0 * -1 * -1); got != "-0.0" && got != "0.0" {
		t.Errorf("zero: %q", got)
	}
}

func TestLoadsAndDumpsLikePython(t *testing.T) {
	cases := []struct{ in, out string }{
		{`{"b": 1, "a": 2, "b": 3}`, `{"b":3,"a":2}`},
		{`[1e3, -0, 1.5, 1E400, -1e400, NaN, Infinity, -Infinity, 10000000000000000000000]`,
			`[1000.0,0,1.5,Infinity,-Infinity,NaN,Infinity,-Infinity,10000000000000000000000]`},
		{e(`"~ud800x~ud83d~ude00~u00e9`) + string(rune(0x7f)) + `"`, e(`"~ud800x~ud83d~ude00~u00e9~u007f"`)},
		{`{"k": [true, false, null, {"x": "y"}]}`, `{"k":[true,false,null,{"x":"y"}]}`},
		{e(`"~/~b~f"`), e(`"/~b~f"`)},
	}
	for _, c := range cases {
		v, err := Loads(c.in)
		if err != nil {
			t.Fatalf("Loads(%q): %v", c.in, err)
		}
		if got := Dumps(v, ",", ":"); got != c.out {
			t.Errorf("Dumps(Loads(%q)) = %q, Python writes %q", c.in, got, c.out)
		}
	}
	for _, bad := range []string{"1.", "01", "[1,]", `{"a":1,}`, "\"a\x01\"", string(rune(0xfeff)) + "1", "-", `{"a" 1}`,
		"nul", "1 2", "--1", "-Inf", "\"\xff\""} {
		if _, err := Loads(bad); err == nil {
			t.Errorf("Loads(%q) accepted a text Python refuses", bad)
		}
	}
	if got := Dumps(NewObject("identity", "dm1x", "at", int64(5), "outcome", "sent", "why", "a"+string(rune(0xe9)), "cards", 1, "http_code", nil), ", ", ": "); got != e(`{"identity": "dm1x", "at": 5, "outcome": "sent", "why": "a~u00e9", "cards": 1, "http_code": null}`) {
		t.Errorf("json.dump form: %s", got)
	}
}

func TestPyStrIsPythons(t *testing.T) {
	list, _ := Loads(e(`["a", "it's", "say ~"x~"", "both ' ~"", "~u007f~u00e9~u200b~ud83d~ude00~udc00"]`))
	obj, _ := Loads(e(`{"k": null, "t": "~n~t~~"}`))
	five, _ := Loads("5")
	inf, _ := Loads("1e999")
	cases := []struct {
		v    any
		want string
	}{
		{five, "5"}, {2.5, "2.5"}, {true, "True"}, {inf, "inf"},
		{list, e(`['a', "it's", 'say "x"', 'both ~' "', '~x7f`) + string(rune(0xe9)) + e(`~u200b`) + string(rune(0x1f600)) + e(`~udc00']`)},
		{obj, e(`{'k': None, 't': '~n~t~~'}`)},
	}
	for _, c := range cases {
		if got := PyStr(c.v); got != c.want {
			t.Errorf("PyStr = %q, Python's str gives %q", got, c.want)
		}
	}
}

func TestDecodeReplaceIsPythons(t *testing.T) {
	r := string(rune(0xfffd))
	cases := map[string]string{"a\xe2\x82b": "a" + r + "b", "\xff\xfe": r + r, "\xed\xa0\x80": r + r + r,
		"\xf0\x9f\x98": r, "ok\xc3\xa9": "ok" + string(rune(0xe9)), "\xe0\x80\x80": r + r + r, "\xf4\x90\x80\x80": r + r + r + r}
	for in, want := range cases {
		if got := decodeReplace([]byte(in)); got != want {
			t.Errorf("decodeReplace(%x) = %q, Python gives %q", in, got, want)
		}
	}
	if got := pyStrip("\x1c x " + string(rune(0xa0)) + string(rune(0x85))); got != "x" {
		t.Errorf("pyStrip: %q", got)
	}
}
