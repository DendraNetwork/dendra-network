package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// On the mainnet the registry counts the machines that send their hardware, which are fewer than the miners present,
// and no season runs.
func TestMainnetBoardNamesWhatItCounts(t *testing.T) {
	now := time.Date(2026, 10, 24, 8, 5, 0, 0, time.UTC)
	capacity := `{"live_nodes":6,"onchain":{"measured":true,"registered":77,"present":25},
"verified":{"live_nodes":6,"gpus":21,"vram_total_mb":229376,"judge_roles":{"active":3},"kit_versions":{"5":18,"7":6}}}`
	proof := `{` + freshRefresh + `,"jobs":{"total":1722,"settled":1262,"resolved_by_quorum":2,"resolved_by_adjudication":1,
"audit_pending":4,"deferred_no_jury":154},"audit_outcomes":{"audits_opened":255,"verified":null,"in_progress":null},"held":{},"slashes":{}}`
	b := mainnetBoardFixture(capacity, proof)
	summary := summaryEmbed(b, &boardState{}, now, 24)
	for name, want := range map[string]string{
		"Active miners": "25", "Judges present": "3", "Concluded by a jury": "? (3)",
	} {
		if got := fieldValue(t, summary, name); got != want {
			t.Errorf("summary %s: want %q, got %q", name, want, got)
		}
	}
	for _, field := range summary.Fields {
		switch field.Name {
		case "Nodes", "Judges active now", "Season day":
			t.Errorf("the mainnet summary shows %s: %s", field.Name, field.Value)
		}
	}
	live := liveEmbed(b, now)
	for name, want := range map[string]string{
		"Machines reporting": "6", "GPUs reported": "21, 224 GiB VRAM", "Judges": "3 present",
		"Active miners": "25", "Audits": "255 opened, 3 by a jury, 158 in progress",
	} {
		if got := fieldValue(t, live, name); got != want {
			t.Errorf("board %s: want %q, got %q", name, want, got)
		}
	}
}

func TestMainnetBoardPresenceUnreadable(t *testing.T) {
	for name, payload := range map[string]string{
		"unmeasured": `{"measured":false,"registered":77,"present":25}`,
		"missing":    `{"measured":true,"registered":77}`,
		"null":       `{"measured":true,"registered":77,"present":null}`,
		"zero":       `{"measured":true,"registered":77,"present":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			capacity := `{"onchain":` + payload + `,"verified":{"kit_versions":{}}}`
			live := liveEmbed(mainnetBoardFixture(capacity, ""), time.Unix(1, 0))
			want := "?"
			if name == "zero" {
				want = "0"
			}
			if got := fieldValue(t, live, "Active miners"); got != want {
				t.Errorf("active miners: got %q, want %q", got, want)
			}
		})
	}
}

func mainnetBoardFixture(capacity, proof string) boardView {
	const base = "https://fixture.invalid"
	a := newApp(config{mainnet: true, capacity: base + "/capacity", proof: base + "/proof"}, io.Discard)
	a.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("no workload in the fixture")
	}
	a.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
		body := capacity
		if r.URL.Path == "/proof" {
			body = proof
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return a.composeBoard(context.Background(), nil, nil)
}

// A count of the proof feed that is null or absent is not added up as a zero.
func TestAuditCountsAreNotInvented(t *testing.T) {
	one := &count{jint{n: 1}}
	for _, c := range []struct {
		parts []*count
		want  string
	}{{[]*count{one, one}, "2"}, {[]*count{one, nil}, "?"}, {[]*count{one, {jint{null: true}}}, "?"}} {
		if got := added(c.parts...).String(); got != c.want {
			t.Errorf("want %s, got %s", c.want, got)
		}
	}
}
