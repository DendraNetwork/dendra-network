package telemetry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	bolt "go.etcd.io/bbolt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testScope() Scope {
	return Scope{Network: "dendra", Genesis: strings.Repeat("a", 64)}
}

func testIdentity() Identity {
	return Identity{Machine: strings.Repeat("1", 32), Instance: strings.Repeat("2", 32), Role: Miner, Epoch: 1}
}

func TestSignedReportContract(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	r, err := NewReport(testScope(), testIdentity(), 1, Heartbeat, time.Now(), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	r.Sign(key)
	if !r.Verify(pub) {
		t.Fatal("valid signature refused")
	}
	for name, tamper := range map[string]func(*Report){
		"network":  func(r *Report) { r.Network = "other" },
		"genesis":  func(r *Report) { r.Genesis = strings.Repeat("b", 64) },
		"schema":   func(r *Report) { r.Version++ },
		"role":     func(r *Report) { r.Role = Judge },
		"type":     func(r *Report) { r.Kind = Health },
		"counter":  func(r *Report) { r.Counter++ },
		"epoch":    func(r *Report) { r.Epoch++ },
		"measured": func(r *Report) { r.Measured++ },
		"window":   func(r *Report) { r.Window++ },
		"body":     func(r *Report) { r.Body = json.RawMessage("{} ") },
	} {
		t.Run(name, func(t *testing.T) {
			copy := r
			tamper(&copy)
			if copy.Verify(pub) {
				t.Fatal("changed field still verifies")
			}
		})
	}
}

func TestClosedPayload(t *testing.T) {
	for _, raw := range []string{
		`{"ip":"192.0.2.1"}`,
		`{"hardware":{"cards":[{"serial":"do-not-store"}]}}`,
		`{"metrics":[{"name":"cpu_load","state":"measured","unit":"percent","source":"host","value":2,"value":3}]}`,
		`{"metrics":[{"name":"cpu_load","state":"measured","unit":"bytes","source":"host","value":2}]}`,
		`{"metrics":[{"name":"height","state":"unavailable","source":"rpc","unit":"blocks","value":0}]}`,
	} {
		if _, err := DecodePayload(json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted forbidden payload: %s", raw)
		}
	}
	p := Payload{Metrics: []Metric{Measured("height", 0), Unavailable("peer_in")}}
	b, _ := json.Marshal(p)
	if _, err := DecodePayload(b); err != nil {
		t.Fatalf("zero reading and unavailable reading should coexist: %v", err)
	}
}

func TestOtherVRAMReportContract(t *testing.T) {
	for _, tt := range []struct {
		field string
		want  any
	}{
		{want: "?"},
		{field: `,"other_vram_mib":0`, want: float64(0)},
		{field: `,"other_vram_mib":1099511627776`, want: float64(1 << 40)},
		{field: `,"other_vram_mib":-1`},
		{field: `,"other_vram_mib":1099511627777`},
		{field: `,"other_vram_mib":null`},
		{field: `,"other_vram_mib":"1"`},
		{field: `,"processes":["local process"]`},
	} {
		raw := json.RawMessage(`{"hardware":{"cards_state":"measured","cards":[{"model":"Bench GPU"` + tt.field + `}]}}`)
		_, err := DecodePayload(raw)
		if tt.want == nil {
			if err == nil {
				t.Fatalf("accepted invalid reading: %s", raw)
			}
			continue
		}
		if err != nil {
			t.Fatalf("rejected valid report %s: %v", raw, err)
		}
		h, err := InventoryView(raw)
		if err != nil {
			t.Fatal(err)
		}
		got := h["cards"].([]any)[0].(map[string]any)["other_vram_mib"]
		if got != tt.want {
			t.Fatalf("other VRAM from %s = %v, want %v", raw, got, tt.want)
		}
	}
}

func TestQueueRetryAndRestart(t *testing.T) {
	path := t.TempDir()
	q, err := OpenQueue(path, Miner)
	if err != nil {
		t.Fatal(err)
	}
	a, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	q.Close()
	q, err = OpenQueue(path, Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	b, _ := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{})
	if a.Counter+1 != b.Counter || a.Identity != b.Identity || !a.Verify(q.PublicKey()) {
		t.Fatal("restart changed the enrolled identity or sequence")
	}
	ctx := context.Background()
	fault := errors.New("connection down")
	if err = q.Deliver(ctx, func(context.Context, Report) error { return fault }); !errors.Is(err, fault) {
		t.Fatalf("delivery failure was lost: %v", err)
	}
	var got []uint64
	if err = q.Deliver(ctx, func(_ context.Context, r Report) error {
		got = append(got, r.Counter)
		if r.Counter == a.Counter && !bytes.Equal(r.Signature, a.Signature) {
			t.Fatal("retry changed the signed bytes")
		}
		return nil
	}); err != nil || len(got) != 2 || got[0] != a.Counter || got[1] != b.Counter {
		t.Fatalf("queued counters after retry: %v (%v)", got, err)
	}
}

func TestDeliveryChecksAcknowledgement(t *testing.T) {
	scope := testScope()
	q, err := OpenQueue(t.TempDir(), Node)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err := q.Append(scope, Heartbeat, time.Now(), 0, Payload{}); err != nil {
		t.Fatal(err)
	}
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, `{"ack":"wrong"}`)
	}))
	defer trap.Close()
	a := Agent{Scope: scope, Endpoint: trap.URL, Queue: q}
	if err := a.Deliver(context.Background()); err == nil {
		t.Fatal("foreign acknowledgement dropped a queued report")
	}
	var pending int
	if err := q.Deliver(context.Background(), func(context.Context, Report) error { pending++; return nil }); err != nil || pending != 1 {
		t.Fatalf("reports remaining = %d (%v)", pending, err)
	}
}

func TestSharedMachineKeepsIndependentSigningKeys(t *testing.T) {
	machine := t.TempDir()
	a, err := OpenSharedQueue(t.TempDir(), machine, "miner", Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenSharedQueue(t.TempDir(), machine, "node", Node)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	j, err := OpenSharedQueue(t.TempDir(), machine, "judge", Judge)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	x, y, z := a.Enrollment(testScope()), b.Enrollment(testScope()), j.Enrollment(testScope())
	if x.Machine != y.Machine || x.Machine != z.Machine || x.Instance == y.Instance || y.Instance == z.Instance ||
		bytes.Equal(x.Key, y.Key) || bytes.Equal(y.Key, z.Key) {
		t.Fatal("co-located roles lost their shared machine or independent signing identities")
	}
}

func TestSignedReportVector(t *testing.T) {
	r, err := NewReport(testScope(), testIdentity(), 7, Heartbeat, time.Unix(1800000000, 0), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	r.Sign(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	got := r.Fingerprint()
	const digest = "dfd11de8ba382563c1a2e0f68224a90a0c7be3a06689fb3285e2d0a0cdf384c6"
	const signature = "540a9da5f6efbdb7d752e66fb0d335d3080bf8c1502a2031e52b500ee5845944016d81b50fe8c6426625ad9b674295bd1e7dd3c0759b80ee1af1f0388b2ec40a"
	if hex.EncodeToString(got[:]) != digest || hex.EncodeToString(r.Signature) != signature {
		t.Fatal("wire signature differs from the OpenSSL vector")
	}
}

func TestRestoredQueueKeepsPendingReports(t *testing.T) {
	state, oldMachine, newMachine := t.TempDir(), t.TempDir(), t.TempDir()
	q, err := OpenSharedQueue(state, oldMachine, "miner", Miner)
	if err != nil {
		t.Fatal(err)
	}
	r, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := MachineID(newMachine); err != nil {
		t.Fatal(err)
	}
	q, err = OpenSharedQueue(state, newMachine, "miner", Miner)
	if err != nil {
		t.Fatalf("restored queue cannot open: %v", err)
	}
	defer q.Close()
	if q.Enrollment(testScope()).Identity != r.Identity {
		t.Fatal("restored queue changed the signed identity")
	}
	var delivered int
	if err := q.Deliver(context.Background(), func(_ context.Context, got Report) error {
		delivered++
		if got.Fingerprint() != r.Fingerprint() {
			t.Fatal("restored queue changed the signed report")
		}
		return nil
	}); err != nil || delivered != 1 {
		t.Fatalf("restored delivery: %d, %v", delivered, err)
	}
}

func TestQueueSaturationPreservesFirstReport(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	first, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.db.Update(func(tx *bolt.Tx) error {
		pending := tx.Bucket(pendingBucket)
		for counter := uint64(2); counter <= maxPending; counter++ {
			if err := pending.Put(binary.BigEndian.AppendUint64(nil, counter), []byte("{}")); err != nil {
				return err
			}
		}
		return tx.Bucket(metaBucket).Put(counterKey, binary.BigEndian.AppendUint64(nil, maxPending))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{}); err == nil {
		t.Error("queue accepted a sample beyond the pending limit")
	}
	refused := errors.New("delivery deferred")
	err = q.Deliver(context.Background(), func(_ context.Context, got Report) error {
		if got.Fingerprint() != first.Fingerprint() {
			t.Errorf("first unread report was lost: counter %d", got.Counter)
		}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("delivery returned %v", err)
	}
}

func TestDeliveryKeepsExpiredReportsAndSendsCurrent(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	expired, err := q.Append(testScope(), Heartbeat, time.Now().Add(-MaxReportAge-time.Hour), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	current, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{})
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		sum := current.Fingerprint()
		fmt.Fprintf(w, `{"ack":"%x"}`, sum)
	}))
	defer upstream.Close()
	a := Agent{Scope: testScope(), Endpoint: upstream.URL, Queue: q}
	if err := a.Deliver(context.Background()); err == nil {
		t.Error("expired report did not raise a delivery error")
	}
	if calls != 1 {
		t.Errorf("expired report blocked current delivery: calls=%d", calls)
	}
	var pending []uint64
	if err := q.Deliver(context.Background(), func(_ context.Context, r Report) error {
		pending = append(pending, r.Counter)
		return nil
	}); err != nil || len(pending) != 1 || pending[0] != expired.Counter {
		t.Fatalf("expired report was removed without a receipt: pending=%v error=%v", pending, err)
	}
}

func TestQueueDiskLimits(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	q.freeDisk = func(string) (uint64, error) { return queueDiskReserve, nil }
	if _, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{}); !errors.Is(err, errQueueDisk) {
		t.Errorf("queue accepted a write below its disk reserve: %v", err)
	}
	q.freeDisk = func(string) (uint64, error) { return queueDiskReserve + queueWriteBudget, nil }
	r, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{})
	if err != nil || r.Counter != 1 {
		t.Fatalf("low disk changed the sequence: %d (%v)", r.Counter, err)
	}
}

func TestQueueFileBudget(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := q.db.Update(func(tx *bolt.Tx) error {
		fixture, err := tx.CreateBucket([]byte("allocated"))
		if err != nil {
			return err
		}
		return fixture.Put([]byte("pages"), make([]byte, maxQueueBytes-queueWriteBudget))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Append(testScope(), Heartbeat, time.Now(), 0, Payload{}); !errors.Is(err, errQueueFull) {
		t.Fatalf("queue ignored its file budget: %v", err)
	}
}
