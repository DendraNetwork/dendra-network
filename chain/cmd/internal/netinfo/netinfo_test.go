package netinfo

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	text := "# WEB_SEARCH=bing:1\n WEB_SEARCH = brave:20,bing:20 \r\nKIT_MIN=3\u2028WEB_SEARCH_OFF=none\nno line\nWEB_SEARCH=has a space\nOTHER=1\n=x\nKIT_MIN="
	want := map[string]string{"WEB_SEARCH": "brave:20,bing:20", "WEB_SEARCH_OFF": "none", "KIT_MIN": "3"}
	if got := Parse(text, WebSearchKey, "WEB_SEARCH_OFF", "KIT_MIN"); !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if got := Parse("KIT_MIN=3\nKIT_MIN=4", "KIT_MIN")["KIT_MIN"]; got != "4" {
		t.Errorf("the later line does not win: %q", got)
	}
	if got := Parse(text); len(got) != 0 {
		t.Errorf("no key was asked for, and %v came back", got)
	}
}

func TestEngines(t *testing.T) {
	known := []string{"brave", "bing", "duckduckgo"}
	for value, want := range map[string][]Engine{
		"brave:20,bing:20,duckduckgo:20":  {{"brave", 20, 0}, {"bing", 20, 0}, {"duckduckgo", 20, 0}},
		"brave:20,bing:20:12":             {{"brave", 20, 0}, {"bing", 20, 12}},
		"none":                            nil,
		"":                                nil,
		"brave,bing:x,duckduckgo:20":      {{"duckduckgo", 20, 0}},
		"brave:20:,bing:20:1:1,bing:-1":   nil,
		"brave:0,google:20,duckduckgo:+1": nil,
		"brave:20,brave:x,,bing:7":        {{"brave", 20, 0}, {"bing", 7, 0}},
		"brave:99999999999,bing:3":        {{"bing", 3, 0}},
		"Brave:20,bing:4":                 {{"bing", 4, 0}},
	} {
		if got := Engines(value, known); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", value, got, want)
		}
	}
}

func TestKitFloorKeepsLastValidValue(t *testing.T) {
	const file = "KIT_MIN=3\r\n#KIT_MIN=5\u0085\u00a0KIT_MIN\x1f=\t17\u2002\u2029KIT_MIN=1 9\nKIT_MIN=\n"
	if got := Parse(file, "KIT_MIN"); len(got) != 1 || got["KIT_MIN"] != "17" {
		t.Errorf("kit floor = %v", got)
	}
}
