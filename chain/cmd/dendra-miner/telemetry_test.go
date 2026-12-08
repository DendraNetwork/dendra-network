package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func TestTelemetryHardwareAndCapacity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "telemetry-hardware.json")
	h := telemetry.Hardware{CPU: "Bench processor", CardsState: "measured", Cards: []telemetry.Card{{Model: "First card"}, {Model: "Second card"}}}
	b, _ := json.Marshal(telemetry.Payload{Inventory: &h})
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	p := readTelemetryProbe(dir, time.Now())
	if p.Inventory == nil || len(p.Inventory.Cards) != 2 {
		t.Fatalf("the miner lost a visible card: %+v", p)
	}
	writeCapacityInventory(dir, "machine", "text-12gb", p.Inventory)
	file := filepath.Join(dir, capacity.InventoryName)
	raw, err := os.ReadFile(file)
	var c struct {
		GPUs int    `json:"gpu_count"`
		Node string `json:"node_id"`
	}
	if err != nil || json.Unmarshal(raw, &c) != nil || c.GPUs != 2 || c.Node == "" {
		t.Fatalf("capacity inventory: %s (%v)", raw, err)
	}
	cpu := *p.Inventory
	cpu.CardsState, cpu.Cards = "unavailable", nil
	writeCapacityInventory(dir, "machine", "text-12gb", &cpu)
	after, _ := os.ReadFile(file)
	if !strings.Contains(string(after), `"gpu_count":"?"`) {
		t.Fatal("unreadable cards reused an old count")
	}
	if err := os.Chtimes(path, time.Now().Add(-20*time.Minute), time.Now().Add(-20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := readTelemetryProbe(dir, time.Now()); got.Inventory == nil || got.Inventory.CardsState != "stale" || len(got.Inventory.Cards) != 0 {
		t.Fatalf("stale cards read as current: %+v", got)
	}
}

func TestTelemetryTrustAndLocalNode(t *testing.T) {
	n := &config.Network{ChainID: "dendra", GenesisSHA256: strings.Repeat("a", 64), HWReportURL: "https://private.invalid/hw-report"}
	scope, target, ok := telemetryTarget(n)
	if !ok || scope.Genesis != n.GenesisSHA256 || target != n.HWReportURL {
		t.Fatalf("signed destination: %+v %q %v", scope, target, ok)
	}
	n.GenesisSHA256 = ""
	if _, _, ok := telemetryTarget(n); ok {
		t.Fatal("unsigned genesis enabled telemetry")
	}
	if hasLocalTelemetryNode("http://remote.invalid/rpc", "https://reference.invalid/rpc") ||
		hasLocalTelemetryNode("http://127.0.0.1:26657", "http://127.0.0.1:26657") ||
		!hasLocalTelemetryNode("tcp://127.0.0.1:26657", "https://reference.invalid/rpc") {
		t.Fatal("remote RPC or self-reference treated as a local node")
	}
}

func TestTelemetryEngineTokenUnits(t *testing.T) {
	var stats telemetry.Samples
	sample := object{"eval_count": json.Number("20"), "eval_duration": json.Number("2000000000"),
		"response": "this answer has five words"}
	noteEngineSample(&stats, sample, 3*time.Second)
	got := stats.Window()
	if got[2].Value == nil || *got[2].Value != 10 || got[0].Value == nil || *got[0].Value != 3000 {
		t.Fatalf("engine count and duration were not used: %+v", got)
	}
	delete(sample, "eval_duration")
	noteEngineSample(&stats, sample, 3*time.Second)
	if got := stats.Window()[2]; got.State != "unavailable" {
		t.Fatal("an engine response without decode duration supplied a token rate")
	}
}

func TestProcessInventoryTracksEngineVersionAndDigest(t *testing.T) {
	t.Setenv("DENDRA_HW_DIR", t.TempDir())
	model, version, digest := "model-one:latest", "1.2.3", strings.Repeat("a", 64)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			fmt.Fprintf(w, `{"version":%q}`, version)
		case "/api/show":
			var request struct{ Model string }
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != model {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"modelfile":%q}`, "FROM /models/blobs/sha256-"+digest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer engine.Close()
	prevVersion, prevCommit := processVersion, processCommit
	processVersion, processCommit = "v1.0.1", "abc123"
	defer func() { processVersion, processCommit = prevVersion, prevCommit }()
	q := processProbe{endpoint: engine.URL, model: model, source: "network"}
	got := q.collect(context.Background(), telemetry.Inventory).Inventory
	if got == nil || got.Model != model || got.ModelSource != "network" || got.Digest != digest || got.Engine != version ||
		got.Process != "v1.0.1" || got.Commit != "abc123" {
		t.Fatalf("role inventory missed its process or engine model: %+v", got)
	}
	version, digest = "1.2.4", strings.Repeat("b", 64)
	got = q.collect(context.Background(), telemetry.Inventory).Inventory
	if got.Engine != version || got.Digest != digest {
		t.Fatalf("engine change was lost: %+v", got)
	}
}

func TestProbeAllSupportedCards(t *testing.T) {
	dir := t.TempDir()
	detail := hw.Detail{CardsState: "read"}
	model := "Bench GPU"
	vram := int64(12288)
	sensors := make(map[string]map[string]*int64)
	freq, utilization, temperature, power := int64(2000), int64(95), int64(85), int64(180)
	for i := range 64 {
		card := hw.Card{Fingerprint: fmt.Sprintf("%064x", i), Text: map[string]*string{"name": &model},
			Numbers: map[string]*int64{"memory_total_mb": &vram, "memory_used_mb": &vram}}
		detail.Cards = append(detail.Cards, card)
		sensors[card.Fingerprint] = map[string]*int64{"clocks.gr": &freq, "utilization.gpu": &utilization, "temperature.gpu": &temperature, "power.draw": &power}
	}
	if err := writeTelemetryProbe(dir, dir, detail, sensors); err != nil {
		t.Fatal(err)
	}
	got := readTelemetryProbe(dir, time.Now())
	if got.Inventory == nil || len(got.Inventory.Cards) != 64 || len(got.Metrics) != 64*5+5 {
		t.Fatalf("all supported cards must fit a hardware snapshot, metrics=%d", len(got.Metrics))
	}
	scope := telemetry.Scope{Network: "bench", Genesis: strings.Repeat("a", 64)}
	queue, err := telemetry.OpenQueue(dir, telemetry.Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()
	_, err = queue.Append(scope, telemetry.Measurements, time.Now(), 5*time.Minute, telemetry.Payload{Metrics: got.Metrics})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWorkInventoryFromResidentEngine(t *testing.T) {
	t.Setenv("DENDRA_HW_DIR", t.TempDir())
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			fmt.Fprint(w, `{"models":[{"name":"judge:1"},{"name":"idle:1"}]}`)
		case "/api/version":
			fmt.Fprint(w, `{"version":"0.9.4"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer engine.Close()
	kit := uint64(5)
	q := processProbe{model: "judge:1", endpoint: engine.URL, samples: new(telemetry.Samples), judge: true, version: &kit}
	q.samples.NoteRate("judge:1", 18, time.Second, time.Now())
	h := q.collect(context.Background(), telemetry.Inventory).Inventory
	if h.Kit != "5" || h.Model != "judge:1" || h.Engine != "0.9.4" || h.LoadedModels == nil || len(*h.LoadedModels) != 2 || h.Rates["judge:1"] != 18 || len(h.Rates) != 1 {
		t.Fatalf("work inventory: %+v", h)
	}
	engine.Close()
	q.version = nil
	q.model = ""
	h = q.collect(context.Background(), telemetry.Inventory).Inventory
	raw, _ := json.Marshal(telemetry.Payload{Inventory: h})
	view, err := telemetry.InventoryView(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kit", "model", "engine", "loaded_models", "tokens_per_second"} {
		if view[k] != "?" {
			t.Fatalf("unread %s: %v", k, view[k])
		}
	}
}

func TestOtherVRAMReading(t *testing.T) {
	tests := []struct {
		name, listing, want                                   string
		noUsage, multiple, partial, extraPCI, unpaired, stale bool
		checkSpeed                                            bool
	}{
		{name: "sum in bytes", listing: `{"models":[{"name":"work:1","size_vram":1572864},{"name":"embed:1","size_vram":524288}],"processes":["private process"]}`, want: "6", checkSpeed: true},
		{name: "round the remainder", listing: `{"models":[{"name":"work:1","size_vram":1572864}]}`, want: "6"},
		{name: "clamp inconsistent readings", listing: `{"models":[{"name":"work:1","size_vram":9437184}]}`, want: "0"},
		{name: "idle engine", listing: `{"models":[]}`, want: "8"},
		{name: "cpu resident model", listing: `{"models":[{"name":"work:1","size_vram":0}]}`, want: "8"},
		{name: "missing model size", listing: `{"models":[{"name":"work:1","size_vram":524288},{"name":"embed:1"}]}`, want: "?"},
		{name: "unread model size", listing: `{"models":[{"name":"work:1","size_vram":"0"}]}`, want: "?"},
		{name: "negative model size", listing: `{"models":[{"name":"work:1","size_vram":-1}]}`, want: "?"},
		{name: "oversized sum", listing: `{"models":[{"name":"work:1","size_vram":1152921504606846976},{"name":"embed:1","size_vram":1}]}`, want: "?"},
		{name: "unread model list", listing: `{"models":null}`, want: "?"},
		{name: "unreachable engine", want: "?"},
		{name: "unread card usage", listing: `{"models":[]}`, noUsage: true, want: "?"},
		{name: "multiple cards", listing: `{"models":[]}`, multiple: true, want: "?"},
		{name: "partial inventory", listing: `{"models":[]}`, partial: true, want: "?"},
		{name: "unpaired PCI controller", listing: `{"models":[]}`, extraPCI: true, want: "8"},
		{name: "unpaired engine", listing: `{"models":[]}`, unpaired: true, want: "?"},
		{name: "stale card usage", listing: `{"models":[]}`, stale: true, want: "?"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(hwsend.DetailDirEnv, dir)
			model, used := "Bench GPU", int64(8)
			card := hw.Card{Fingerprint: strings.Repeat("a", 64), Text: map[string]*string{"name": &model}, Numbers: map[string]*int64{}}
			if !tt.noUsage {
				card.Numbers["memory_used_mb"] = &used
			}
			detail := hw.Detail{CardsState: "read", Cards: []hw.Card{card}}
			if tt.multiple {
				card.Fingerprint = strings.Repeat("b", 64)
				detail.Cards = append(detail.Cards, card)
			}
			if tt.partial {
				detail.Cards = make([]hw.Card, 65)
			}
			if tt.extraPCI {
				pci := filepath.Join(dir, "sys/bus/pci/devices/0000:01:00.0")
				if err := os.MkdirAll(pci, 0700); err != nil {
					t.Fatal(err)
				}
				for name, value := range map[string]string{"class": "0x030000", "vendor": "0x8086", "device": "0x1234"} {
					if err := os.WriteFile(filepath.Join(pci, name), []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := writeTelemetryProbe(dir, dir, detail, nil); err != nil {
				t.Fatal(err)
			}
			if tt.stale {
				old := time.Now().Add(-20 * time.Minute)
				if err := os.Chtimes(filepath.Join(dir, telemetry.SnapshotFile), old, old); err != nil {
					t.Fatal(err)
				}
			}
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			http.DefaultTransport = healthTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				if r.URL.Path != "/api/ps" || tt.listing == "" {
					http.NotFound(w, r)
				} else {
					fmt.Fprint(w, tt.listing)
				}
				return w.Result(), nil
			})
			var samples telemetry.Samples
			samples.NoteRate("work:1", 16, time.Second, time.Now())
			q := processProbe{endpoint: "http://ollama:11434", cardEngine: !tt.unpaired, samples: &samples}
			p := q.collect(context.Background(), telemetry.Inventory)
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := telemetry.DecodePayload(raw); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "private process") {
				t.Fatal("the report included unrelated engine data")
			}
			if tt.checkSpeed && p.Inventory.Rates["work:1"] != 16 {
				t.Fatalf("the inventory lost the measured model speed: %v", p.Inventory.Rates)
			}
			view, err := telemetry.InventoryView(raw)
			if err != nil {
				t.Fatal(err)
			}
			cards, _ := view["cards"].([]any)
			if len(cards) == 0 && !tt.stale {
				t.Fatal("card inventory was lost")
			}
			for i, card := range cards {
				want := tt.want
				if tt.extraPCI && i > 0 {
					want = "?"
				}
				if got := fmt.Sprint(card.(map[string]any)["other_vram_mib"]); got != want {
					t.Fatalf("other VRAM = %s, want %s", got, want)
				}
			}
		})
	}
}
