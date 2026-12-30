package main

import (
	"reflect"
	"testing"
)

func TestKitSearchIsolation(t *testing.T) {
	doc := modelInitCompose(t)
	for _, tc := range []struct {
		service, user, limit string
		mounts               []any
	}{
		{"search-door", "65532:65532", "64m", []any{
			"search-open:/data/search/open", "search-lease:/data/search/lease", "search-engines:/data/search/engines",
		}},
		{"searcher", "65532:65532", "64m", []any{
			"search-ask:/data/search/ask", "search-open:/data/search/open:ro", "search-lease:/data/search/lease:ro",
			"search-tool:/data/search/tool:ro", "search-state:/data/search/state",
		}},
		{"search-tool", "65533:65533", "256m", []any{"search-engines:/run/door:ro", "search-tool:/run/ask"}},
	} {
		svc := modelInitService(t, doc, tc.service)
		want := map[string]any{
			"profiles": []any{"search"}, "user": tc.user, "read_only": true, "mem_limit": tc.limit,
			"cap_drop": []any{"ALL"}, "security_opt": []any{"no-new-privileges:true"},
			"volumes": tc.mounts, "network_mode": "none", "networks": nil, "privileged": nil,
		}
		if tc.service == "search-door" {
			want["network_mode"] = nil
			want["networks"] = []any{"search"}
		}
		if tc.service == "search-tool" {
			want["logging"] = map[string]any{"driver": "none"}
		}
		for key, value := range want {
			if !reflect.DeepEqual(svc[key], value) {
				t.Errorf("%s %s is %v, want %v", tc.service, key, svc[key], value)
			}
		}
	}
}
