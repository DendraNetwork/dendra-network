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

type boardWorkloadTransport func(*http.Request) (*http.Response, error)

func (f boardWorkloadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBoardWorkloadMeasurements(t *testing.T) {
	a := newApp(config{readS: 20}, io.Discard)
	a.client.Transport = boardWorkloadTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unavailable in this fixture")
	})
	a.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if got := name + " " + strings.Join(args, " "); got != "/opt/dendra-host/workload_measure.sh board" {
			t.Errorf("unexpected command %q", got)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 15*time.Second {
			t.Error("workload read has no deadline within 15 seconds")
		}
		return []byte(`{"network":{"fairness":{"mean":3.5,"min":0,"max":7,"gini":0.5,"below_half":1},"fees_settled_udndr":{"value":1800000},"gas_spent_udndr":{"value":3200000}},"classes":[{"class":"text-8gb","latest_serving_miners":2,"drawn":8,"answered_drawn":6,"service_seconds":{"p50":12.5},"tokens_per_second":{"p50":14,"p90":28},"fairness":{"mean":3.5}},{"class":"text-32gb","drawn":2},{"class":"[bad](https://bad.invalid)","latest_serving_miners":4,"drawn":2}]}`), nil
	}
	b := a.composeBoard(context.Background(), nil, nil)
	e := liveEmbed(b, time.Unix(1, 0))
	got := fieldValue(t, e, "Client, 24 h")
	for _, want := range []string{"text-8gb  2 serving  75% answered  12.5 s  14 / 28 tok/s  3.5 settled/miner", "text-32gb  ? serving  ? answered", "Gini 0.50", "1.8 DNDR escrow", "3.2 DNDR gas"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "bad.invalid") {
		t.Errorf("untrusted label reached the board: %q", got)
	}
	t.Log("\n" + got)
	a.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("workload database unavailable")
	}
	failed := liveEmbed(a.composeBoard(context.Background(), nil, nil), time.Unix(1, 0))
	if fieldValue(t, failed, "Client, 24 h") != "?" || len(failed.Fields) != len(e.Fields) {
		t.Fatal("an unreadable workload changed the other board fields or was not unknown")
	}
	b.fields = make([]embedField, embedMaxFields)
	for i := range b.fields {
		b.fields[i] = embedField{Name: "Existing", Value: strings.Repeat("a", embedMaxValue)}
	}
	b.workload = got
	baseline := b
	baseline.workload = ""
	full := liveEmbed(b, time.Unix(1, 0))
	old := liveEmbed(baseline, time.Unix(1, 0))
	if len(full.Fields) != len(old.Fields) || embedSize(full) != embedSize(old) || full.Fields[len(full.Fields)-1] != old.Fields[len(old.Fields)-1] {
		t.Fatal("the generator field displaced an existing field")
	}
}

func TestRegistryLabelsOnBoard(t *testing.T) {
	a := newApp(config{readS: 20}, io.Discard)
	for _, id := range []string{"text-24gb", "qwen3.8-27b-q6", "Org/" + strings.Repeat("x", 118) + ":Q4_KM"} {
		a.runCmd = func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"classes":[{"class":"` + id + `","latest_serving_miners":3}]}`), nil
		}
		if got := a.workloadBoard(t.Context()); !strings.Contains(got, id+"  3 serving") {
			t.Errorf("missing %q in %s", id, got)
		}
	}
}

func TestRegistryNamesInServingCount(t *testing.T) {
	a := newApp(config{readS: 20}, io.Discard)
	a.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"classes":[{"class":"text-24gb","serving_model":"qwen3.8-27b-q6","latest_serving_miners":3},{"class":"text-32gb","serving_model":"[link](https://bad.invalid)"}]}`), nil
	}
	if got := a.workloadBoard(t.Context()); !strings.Contains(got, "qwen3.8-27b-q6") || strings.Contains(got, "bad.invalid") {
		t.Fatal(got)
	}
}
