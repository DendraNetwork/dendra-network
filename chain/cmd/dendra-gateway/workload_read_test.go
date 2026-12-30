package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrivateInclusionPollLog(t *testing.T) {
	hash := strings.Repeat("A", 64)
	for _, tc := range []struct {
		name, body     string
		private, quiet bool
	}{
		{"not indexed", `{"code":5,"message":"tx not found"}`, true, true},
		{"wrong endpoint", `{"code":12}`, true, false},
		{"truncated", `{"code":5`, true, false},
		{"trailing", `{"code":5}garbage`, true, false},
		{"public", `{"code":5}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			c := newChainClient(&config{workloadGate: tc.private, env: envReader(nil)}, func(f string, a ...any) { fmt.Fprintf(&logs, f, a...) })
			c.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, hash) || strings.HasSuffix(r.URL.Path, "/absent") {
					w.WriteHeader(404)
					fmt.Fprint(w, tc.body)
				} else {
					w.WriteHeader(503)
				}
			}))
			_, err := c.restTxResponse(hash)
			require.Error(t, err)
			require.Equal(t, tc.quiet, logs.Len() == 0, logs.String())
			if tc.quiet {
				c.restJSON("/cosmos/auth/v1beta1/accounts/absent", 1) // the silence is for the search of a transaction only
				require.Contains(t, logs.String(), "HTTP 404")
				c.noteAt = time.Time{}
				c.restJSON(jobsPath+"params", 1)
				require.Contains(t, logs.String(), "HTTP 503")
			}
		})
	}
}
