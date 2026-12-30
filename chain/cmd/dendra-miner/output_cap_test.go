package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// A client pays before the miner reads its cap: a number written another way must not lose the job.
func TestOutputCapOfAPaidJob(t *testing.T) {
	for raw, want := range map[string]int{
		`{}`: 0, `{"max_out":null}`: 0, `{"max_out":200}`: 200, `{"max_out":"200"}`: 200,
		`{"max_out":200.0}`: 200, `{"max_out":2e2}`: 200, `{"max_out":200.7}`: 200, `{"max_out":-1}`: -1,
	} {
		d, err := wire.Parse([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := wire.OutputCap(d); err != nil || got != want {
			t.Errorf("%s: %d, %v", raw, got, err)
		}
	}
	for _, v := range []any{"many", true, object{}, json.Number("1e300")} {
		if got, err := wire.OutputCap(object{"max_out": v}); err == nil {
			t.Errorf("%v was read as %d", v, got)
		}
	}
}

// A damaged counter starts again at zero: the job still reaches its limit of attempts.
func TestDamagedAttemptCounter(t *testing.T) {
	for _, bad := range []any{json.Number("-1"), nil, json.Number("2.7"), "x"} {
		m := &miner{dir: t.TempDir()}
		d := object{"job": object{"kind": "serve", "why": "engine", "counted": bad, "failures": bad}}
		for range 3 {
			if err := m.fail(d, "job", "serve", "engine", true, nil); err != nil {
				t.Fatalf("%v: %v", bad, err)
			}
			d = m.failures()
		}
		e := obj(d["job"])
		if e["abandoned"] != true || failureDue(object{"next_at": float64(time.Now().Unix() + 60)}) {
			t.Errorf("%v: the job never stops: %v", bad, e)
		}
	}
}
