package hwsend

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

func TestSignedReport(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	dir := writeDetail(t, `{
 "at":2000000000,"machine":"0123456789abcdef0123456789abcdef",
 "host":{"kind":"physical","cores_total":32,"cores_allocated":8,"ram_total_mb":9007199254740993,
 "cpu_model":"A <B> & C, \"D\"\\\b\f\n\r\t\u0000\u001f\u007fá中\ud834\udd1e\u2028\u2029","cpu_used_pct":12.50,
 "ram_allocated_mb":16384,"ram_used_mb":256,"disk_free_mb":0,"host_kind":"server","owner":"private"},
 "cards_state":"read","cards":[{"uuid":"private","fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
 "name":"GPU","pci_device_id":"1","pci_subsystem_id":"2","vbios":"3","driver":"4","driver_model":"5",
 "memory_total_mb":4096,"memory_used_mb":2048,"power_limit_w":450.0,"power_enforced_w":125,
 "power_default_w":110,"power_max_w":220,"clock_max_graphics_mhz":1400,"clock_max_memory_mhz":7500,
 "pcie_gen_current":3,"pcie_gen_max":4,"pcie_width_current":8,"pcie_width_max":16}]}`)
	for file, data := range map[string]string{
		"result.json": `{"at":2000000000,"kit_version":17,"results":{
   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":{
    "tested_at":1999999999,"state":"passed","bytes_tested":123,"read_mb_s":23,
    "write_mb_s":12,"wddm":false,"overclock":true,"index":4}}}`,
		"progress": `{"at":2000000000,"lag_blocks":"0","age_seconds":"?","eta_seconds":"21"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{ReportURLEnv: testReport, DetailDirEnv: dir, "DENDRA_MEMTEST_DIR": dir,
		"DENDRA_NODE_ENABLED": "true", "DENDRA_NODE_PROGRESS": filepath.Join(dir, "progress")}
	f := fake{status: status(`18446744073709551615`, "false"), postCode: 200}
	d := f.deps(now)
	d.WorkPolicy = func() (string, string) { return "text-12gb", "different" }
	d.Speeds = func() Speeds { return Speeds{Values: map[string]float64{"r.test/m": 12}} }
	d.Get = func(u string, _ time.Duration) (int, string, int) {
		if u == HealthOf(testReport) {
			return 200, mark, 7
		}
		return 200, `{"models":[{"name":"r.test/m","size":2097151,"size_vram":1048576},{"name":"x&y"}]}`, 0
	}
	const id = "dm1example"
	const want = `{"schema":1,"kit_version":17,"machine":"0123456789abcdef0123456789abcdef",` +
		`"host":{"cpu_model":"A <B> & C, \"D\"\\\b\f\n\r\t\u0000\u001f\u007f\u00e1\u4e2d\ud834\udd1e\u2028\u2029",` +
		`"cores_total":32,"cores_allocated":8,"ram_total_mb":9007199254740993,"ram_allocated_mb":16384,"ram_used_mb":256,` +
		`"cpu_used_pct":12.5,"disk_free_mb":0,"kind":"physical","host_kind":"server"},"cards_state":"read","cards_reason":"",` +
		`"cards":[{"fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"GPU",` +
		`"pci_device_id":"1","pci_subsystem_id":"2","vbios":"3","driver":"4","driver_model":"5","memory_total_mb":4096,` +
		`"memory_used_mb":2048,"power_limit_w":450.0,"power_enforced_w":125,"power_default_w":110,"power_max_w":220,` +
		`"clock_max_graphics_mhz":1400,"clock_max_memory_mhz":7500,"pcie_gen_current":3,"pcie_gen_max":4,"pcie_width_current":8,` +
		`"pcie_width_max":16}],"engine":{"models":[{"name":"m","size_mb":1,"size_vram_mb":1,"words_per_s":12.0},{"name":"x&y",` +
		`"size_mb":null,"size_vram_mb":null,"words_per_s":null}]},"network":{"latency_ms":7,"node_lag_blocks":0,` +
		`"node_age_seconds":"?","node_eta_seconds":21},` +
		`"memtest":[{"fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tested_at":1999999999,` +
		`"state":"passed","bytes_tested":123,"write_mb_s":12,"read_mb_s":23,"wddm":false,"overclock":true}],` +
		`"work_model":"text-12gb","work_model_verdict":"different","node_enabled":true}`
	var signed string
	d.Sign = func(body []byte, ident, kind string, height uint64, _ string) (map[string]string, error) {
		memo, err := relay.CanonicalDigestAt(kind, ident, ident, body, height)
		signed = string(body)
		if err != nil || memo != "7a3eb5f3bfd33110b40d67b016fb589114e2a936585724aac20e24c2eabc91c4" {
			t.Errorf("signing memo %q, error %v", memo, err)
		}
		return map[string]string{"signature": "s"}, nil
	}
	r := OneRound(id, dir, env, d)
	if r.Outcome() != Sent || signed != want || len(f.posted) != 1 || string(f.posted[0]) != want {
		t.Fatalf("round %v, signed %s, posted %s", r, signed, f.posted)
	}
}

func TestAttestationBody(t *testing.T) {
	dir := writeDetail(t, `{"at":2000000000,"cards_state":"not_read","cards_reason":"no_toolkit"}`)
	b, n := BuildBody(ReadDetail(dir, time.Unix(2_000_000_000, 0)), []any{}, nil, nil)
	const want = `{"schema":1,"kit_version":null,"machine":"","host":{"cpu_model":null,"cores_total":null,"cores_allocated":null,` +
		`"ram_total_mb":null,"ram_allocated_mb":null,"ram_used_mb":null,"cpu_used_pct":null,"disk_free_mb":null,"kind":null,` +
		`"host_kind":null},"cards_state":"not_read","cards_reason":"no_toolkit","cards":[],"engine":{"models":[]},` +
		`"network":{"latency_ms":null},"memtest":[]}`
	if n != 0 || string(b) != want {
		t.Fatalf("attestation with %d cards: %s", n, b)
	}
}

func TestReportNumbers(t *testing.T) {
	dir := writeDetail(t, `{"at":2000000000,"cards_state":"read","host":{
  "cores_total":18446744073709551616,"cores_allocated":-0,"ram_total_mb":1e16,"ram_used_mb":1e15,
  "ram_allocated_mb":-0.0,"cpu_used_pct":1e-4,"disk_free_mb":1e-5}}`)
	b, _ := BuildBody(ReadDetail(dir, time.Unix(2_000_000_000, 0)), []any{}, nil, nil)
	const want = `{"schema":1,"kit_version":null,"machine":"","host":{"cpu_model":null,"cores_total":18446744073709551616,` +
		`"cores_allocated":0,"ram_total_mb":1e+16,"ram_allocated_mb":-0.0,"ram_used_mb":1000000000000000.0,"cpu_used_pct":0.0001,` +
		`"disk_free_mb":1e-05,"kind":null,"host_kind":null},"cards_state":"read","cards_reason":"","cards":[],` +
		`"engine":{"models":[]},"network":{"latency_ms":null},"memtest":[]}`
	if string(b) != want {
		t.Fatalf("report %s", b)
	}
}

func TestInvalidDetail(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	const valid = `{"at":2000000000,"cards_state":"read"}`
	for _, s := range []string{
		"\ufeff" + valid, valid + " {}", `{"at":2000000000,}`, `{"at":2000000000,"x":NaN}`,
		`{"at":2000000000,"x":Infinity}`, `{"at":2000000000,"machine":"\ud800"}`,
		`{"at":2000000000,"machine":"\udc00\udfff"}`, `{"at":2000000000,"x":` + strings.Repeat("[", 900) + strings.Repeat("]", 900) + "}",
	} {
		if d := ReadDetail(writeDetail(t, s), now); d.CardsReason != "no_reader" || d.Host != nil || len(d.Cards) != 0 {
			t.Errorf("accepted %.80q", s)
		}
	}
}

func TestSigningInputs(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	dir := t.TempDir()
	env := map[string]string{ReportURLEnv: testReport, DetailDirEnv: dir}
	for _, tc := range []struct{ health, height string }{
		{mark + " true", "42"}, {`{"Service":"dendra-hwreg","status":"ok"}`, "42"},
		{mark, "1e2"}, {mark, `" 42"`}, {mark, "18446744073709551616"},
	} {
		f := fake{healthCode: 200, health: tc.health, status: status(tc.height, "false")}
		OneRound("dm1example", dir, env, f.deps(now))
		if len(f.signed) != 0 || len(f.posted) != 0 {
			t.Errorf("signed or posted for %+v", tc)
		}
	}
}

func TestPrivateFileBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	WriteStatus(path, Result{"identity": "dm1a", "at": int64(9), "outcome": Refused, "why": "ö,\":<&>\\", "http_code": 403, "extra": "private"})
	const want = `{"identity": "dm1a", "at": 9, "outcome": "refused", "why": "\u00f6,\":<&>\\", "cards": null, "http_code": 403}`
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Fatalf("status %s, error %v", b, err)
	}
	const speed = `{"z": 2, "a": 0, "m,\":\u00f6&": {"words_per_s": 0.12, "samples": 1, "at": 1800000123}}`
	got := goSpeedFile(t, `{"z":1,"a":0,"z":2}`, [][2]string{{`m,":ö&`, `{"response":"x","eval_duration":8000000000}`}})
	if got != speed {
		t.Fatalf("speed %s", got)
	}
}

func TestEngineText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{\"models\":[{\"name\":\"a\xe2\x82b\xff\xfe\"}]}"))
	}))
	defer server.Close()
	models := EngineModels(map[string]string{"OLLAMA_ENDPOINT": "\x1c" + server.URL + "\u0085"}, Get, nil)
	const want = `[{"name":"a\ufffdb\ufffd\ufffd","size_mb":null,"size_vram_mb":null,"words_per_s":null}]`
	if b := encode(models, false); string(b) != want {
		t.Fatalf("engine models %s", b)
	}
}

func TestCardLimit(t *testing.T) {
	const detail = `{"at":2000000000,"cards_state":"read","cards":[
 {"name":"one","fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
 {"name":"two","fingerprint":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`
	d := ReadDetail(writeDetail(t, detail), time.Unix(2000000000, 0))
	d.memory = memoryReport{Kit: 7, Unread: "no_toolkit", fresh: true}
	k := uint64(7)

	// The first extra byte removes the second card and its memory result together.
	for _, tc := range []struct {
		cpu         string
		size, cards int
		end         string
	}{
		{strings.Repeat("ö", 2303) + "x", 15360, 2, `{"fingerprint":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","state":"not_read","reason":"no_toolkit"}]}`},
		{strings.Repeat("ö", 2303) + "xy", 14767, 1, `"memtest":[{"fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","state":"not_read","reason":"no_toolkit"}]}`},
		{strings.Repeat("ö", 2499), 15349, 0, `"memtest":[]}`},
	} {
		d.Host.CPUModel = tc.cpu
		b, n := BuildBody(d, nil, nil, &k)
		if len(b) != tc.size || n != tc.cards || !strings.HasSuffix(string(b), tc.end) {
			t.Errorf("got %d bytes and %d cards, want %d and %d with suffix %s", len(b), n, tc.size, tc.cards, tc.end)
		}
	}
}

func TestUnreadMeasurements(t *testing.T) {
	dir := writeDetail(t, `{"at":2000000000,"cards_state":"read","host":{"cpu_model":{"secret":1},"ram_used_mb":1e999},
 "cards":[{"name":["private"],"NAME":"wrong","vbios":"ok"}]}`)
	b, n := BuildBody(ReadDetail(dir, time.Unix(2_000_000_000, 0)), nil, nil, nil)
	for _, field := range []string{`"cpu_model":null`, `"ram_used_mb":null`, `"name":null`, `"vbios":"ok"`} {
		if n != 1 || !strings.Contains(string(b), field) {
			t.Fatalf("missing %s in %s", field, b)
		}
	}
}
