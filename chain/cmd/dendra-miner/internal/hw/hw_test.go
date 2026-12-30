package hw

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCardNumbersRoundTiesToEvenAndRejectInvalidInput(t *testing.T) {
	s := func(v string) *string { return &v }
	for raw, want := range map[string]int64{"450.5": 450, "451.5": 452, "1e3": 1000, " 12 ": 12, "0": 0, "24564": 24564} {
		got := number(s(raw))
		if got == nil || *got != want {
			t.Fatalf("%q: %v", raw, got)
		}
	}
	for _, raw := range []string{"-5", "inf", "nan", "0x10", "abc", ""} {
		if got := number(s(raw)); got != nil {
			t.Fatalf("%q read as %d", raw, *got)
		}
	}
	if number(nil) != nil || value(" [N/A] ") != nil || value("[Not Supported]") != nil || *value(" x ") != "x" {
		t.Fatal("unread values")
	}
}

const u1 = "GPU-1f2e3d4c-5b6a-7980-a1b2-c3d4e5f60718"

func row(uuid string, fields []string) string {
	var parts []string
	for _, f := range fields {
		switch f {
		case "uuid":
			parts = append(parts, uuid)
		case "name":
			parts = append(parts, "NVIDIA GeForce RTX 4090, rev 2")
		case "memory.total":
			parts = append(parts, "24564")
		default:
			parts = append(parts, "[N/A]")
		}
	}
	return strings.Join(parts, ", ") + "\n"
}

func TestReadCardsFallsBackFieldByField(t *testing.T) {
	calls := 0
	run := func(argv []string, _ time.Duration) (int, string, string, error) {
		calls++
		fields := strings.Split(strings.TrimPrefix(argv[1], "--query-gpu="), ",")
		if len(fields) > 2 {
			return 2, "", `Field "pcie.link.width.max" is not a valid field to query.`, nil
		}
		if fields[1] == "vbios_version" {
			return 2, "", `Field "vbios_version" is not a valid field to query.`, nil
		}
		return 0, row(u1, fields), "", nil
	}
	state, reason, cards := ReadCards(map[string]string{}, run, t.TempDir())
	if state != "read" || reason != "" || len(cards) != 1 || calls != len(CardQuery) {
		t.Fatal(state, reason, len(cards), calls)
	}
	c := cards[0]
	if c.Text["vbios"] != nil || *c.Text["name"] != "NVIDIA GeForce RTX 4090, rev 2" || *c.Numbers["memory_total_mb"] != 24564 || c.Fingerprint != Fingerprint(u1) {
		t.Fatal(c)
	}
}

const v100UUID = "GPU-7c3a91e2-04d5-8b6f-2a1c-9e5d3f7b6a40"

// v100Values is what a Tesla V100-SXM2-32GB (driver 580.196.07) prints for CardQuery with
// --format=csv,noheader,nounits. driver_model.current is "[N/A]" on Linux; the SXM2 module has no
// separate display output, so the sub-device id is the module's.
var v100Values = map[string]string{
	"uuid": v100UUID, "pci.device_id": "0x1DB510DE", "pci.sub_device_id": "0x124910DE", "vbios_version": "88.00.4F.00.01",
	"driver_version": "580.196.07", "driver_model.current": "[N/A]", "memory.total": "32768", "memory.used": "0",
	"power.limit": "300.00", "enforced.power.limit": "300.00", "power.default_limit": "300.00", "power.max_limit": "300.00",
	"clocks.max.graphics": "1530", "clocks.max.memory": "877", "pcie.link.gen.current": "3", "pcie.link.gen.max": "3",
	"pcie.link.width.current": "16", "pcie.link.width.max": "16", "pci.bus_id": "00000000:1A:00.0", "name": "Tesla V100-SXM2-32GB",
}

func v100Row(fields []string) string {
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = v100Values[f]
	}
	return strings.Join(parts, ", ") + "\n"
}

func v100Fields(argv []string) []string {
	return strings.Split(strings.TrimPrefix(argv[1], "--query-gpu="), ",")
}

func requireV100Card(t *testing.T, cards []Card, unread ...string) {
	t.Helper()
	if len(cards) != 1 {
		t.Fatalf("%d cards", len(cards))
	}
	c := cards[0]
	skip := map[string]bool{}
	for _, k := range unread {
		skip[k] = true
	}
	for _, f := range numberFields {
		got := c.Numbers[f.key]
		if skip[f.key] {
			if got != nil {
				t.Fatalf("%s read as %d though the card cannot give it", f.key, *got)
			}
			continue
		}
		want := number(value(v100Values[f.field]))
		if got == nil || *got != *want {
			t.Fatalf("%s = %v, want %d", f.key, got, *want)
		}
	}
	if c.Text["name"] == nil || *c.Text["name"] != "Tesla V100-SXM2-32GB" || c.Text["vbios"] == nil || *c.Text["vbios"] != "88.00.4F.00.01" ||
		c.Text["driver"] == nil || *c.Text["driver"] != "580.196.07" || c.Text["driver_model"] != nil || c.PCIBus != "00000000:1a:00.0" {
		t.Fatalf("text fields: %+v", c)
	}
}

// The whole row answers, one field is "[N/A]": every other field is read from that row.
func TestV100SXM2RowWithNotApplicableField(t *testing.T) {
	calls := 0
	run := func(argv []string, _ time.Duration) (int, string, string, error) {
		calls++
		return 0, v100Row(v100Fields(argv)), "", nil
	}
	state, reason, cards := ReadCards(map[string]string{}, run, t.TempDir())
	if state != "read" || reason != "" || calls != 1 {
		t.Fatal(state, reason, calls)
	}
	requireV100Card(t, cards)
}

// A driver may refuse the grouped query in words that do not name the field. Everything the card does support
// is still read, one field at a time; a field that is refused on its own stays unread.
func TestV100SXM2GroupedQueryRefusedWithoutNamingTheField(t *testing.T) {
	run := func(argv []string, _ time.Duration) (int, string, string, error) {
		fields := v100Fields(argv)
		switch {
		case len(fields) > 2:
			return 2, "", "Unable to complete the query for this device.", nil
		case fields[1] == "power.default_limit":
			return 2, "", "Unable to complete the query for this device.", nil
		}
		return 0, v100Row(fields), "", nil
	}
	state, reason, cards := ReadCards(map[string]string{}, run, t.TempDir())
	if state != "read" || reason != "" {
		t.Fatal(state, reason)
	}
	requireV100Card(t, cards, "power_default_w")
}

// A refused field must not turn the whole card into a memory-only reading, whatever the words of the refusal.
func TestGroupedQueryRefusalNeverKeepsOnlyMemory(t *testing.T) {
	for _, why := range []string{
		`Field "power.default_limit" is not a valid field to query.`,
		"Unable to complete the query for this device.",
		"", // nvidia-smi exits non-zero and says nothing
	} {
		run := func(argv []string, _ time.Duration) (int, string, string, error) {
			fields := v100Fields(argv)
			if len(fields) > 2 {
				return 2, "", why, nil
			}
			return 0, v100Row(fields), "", nil
		}
		_, _, cards := ReadCards(map[string]string{}, run, t.TempDir())
		requireV100Card(t, cards)
	}
}

// Every optional field refused: the card is still listed, with nothing read, never "no card".
func TestCardListedWhenEveryOtherFieldIsRefused(t *testing.T) {
	run := func(argv []string, _ time.Duration) (int, string, string, error) {
		fields := v100Fields(argv)
		if len(fields) != 1 {
			return 2, "", "Unable to complete the query for this device.", nil
		}
		return 0, v100Row(fields), "", nil
	}
	state, reason, cards := ReadCards(map[string]string{}, run, t.TempDir())
	if state != "read" || reason != "" || len(cards) != 1 || cards[0].Fingerprint != Fingerprint(v100UUID) {
		t.Fatal(state, reason, cards)
	}
	for k, v := range cards[0].Numbers {
		if v != nil {
			t.Fatalf("%s invented as %d", k, *v)
		}
	}
}

func TestReadCardsStates(t *testing.T) {
	for _, tc := range []struct {
		err    error
		rc     int
		out    string
		reason string
	}{
		{&exec.Error{Name: "nvidia-smi", Err: exec.ErrNotFound}, 0, "", "no_driver"},
		{context.DeadlineExceeded, 0, "", "timeout"},
		{nil, 9, "nvidia-smi has failed", "unreadable"},
		{nil, 0, "GPU-x, 1\n", "unreadable"},
		{nil, 0, "\n", "unreadable"},
	} {
		run := func([]string, time.Duration) (int, string, string, error) { return tc.rc, tc.out, "", tc.err }
		if state, reason, _ := ReadCards(map[string]string{}, run, t.TempDir()); state != "not_read" || reason != tc.reason {
			t.Fatal(tc, state, reason)
		}
	}
	never := func([]string, time.Duration) (int, string, string, error) {
		t.Fatal("nvidia-smi asked")
		return 0, "", "", nil
	}
	if s, r, c := ReadCards(map[string]string{"DENDRA_HW_CARDS": "none"}, never, t.TempDir()); s != "read" || r != "" || len(c) != 0 {
		t.Fatal(s, r)
	}
	two := func(argv []string, _ time.Duration) (int, string, string, error) {
		return 0, row(u1, CardQuery) + row(strings.ToUpper(u1[:4])+"aabbccdd-0011-2233-4455-66778899aabb", CardQuery), "", nil
	}
	if s, r, _ := ReadCards(map[string]string{"DENDRA_GPU_UUID": "GPU-00000000-0000-0000-0000-000000000000"}, two, t.TempDir()); s != "not_read" || r != "wrong_card" {
		t.Fatal(s, r)
	}
}

func TestDetailUsesCompactASCIIJSON(t *testing.T) {
	root := t.TempDir()
	for rel, text := range map[string]string{
		"proc/cpuinfo": "processor\t: 0\nmodel name\t: Maker® Xeon \U0001f30d\nflags\t: fpu hypervisor\n",
		"proc/meminfo": "MemTotal: 2048 kB\nMemAvailable: 1024 kB\n",
		"proc/version": "Linux 5.15-microsoft-standard\n",
	} {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func([]string, time.Duration) (int, string, string, error) { return 0, row(u1, CardQuery), "", nil }
	d := Read(map[string]string{"DENDRA_HW_DIR": filepath.Join(root, "absent"), "DENDRA_HW_MACHINE": "0123456789abcdef0123456789abcdef"}, run, root, time.Unix(1234, 0), 0)
	got := string(d.JSON())
	bs := string(rune(92))
	want := `{"schema":1,"at":1234,"machine":"0123456789abcdef0123456789abcdef","host":{"cpu_model":"Maker` + bs + `u00ae Xeon ` + bs + `ud83c` + bs + `udf0d","cores_total":1,"cores_allocated":1,"ram_total_mb":2,"ram_allocated_mb":2,"ram_used_mb":1,"cpu_used_pct":null,"disk_free_mb":null,"kind":"virtual","host_kind":"wsl"},"cards_state":"read","cards_reason":"","cards":[{"fingerprint":"` + Fingerprint(u1) + `","pci_device_id":null,"pci_subsystem_id":null,"vbios":null,"driver":null,"driver_model":null,"name":"NVIDIA GeForce RTX 4090, rev 2","memory_total_mb":24564,"memory_used_mb":null,"power_limit_w":null,"power_enforced_w":null,"power_default_w":null,"power_max_w":null,"clock_max_graphics_mhz":null,"clock_max_memory_mhz":null,"pcie_gen_current":null,"pcie_gen_max":null,"pcie_width_current":null,"pcie_width_max":null}]}`
	if got != want {
		t.Fatalf("\n%s\n%s", got, want)
	}
	if strings.Contains(got, u1) {
		t.Fatal("the card UUID was written")
	}
	out := filepath.Join(root, "hw")
	if err := Write(out, d); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(out, DetailName))
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatal(st, err)
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 1 {
		t.Fatal("a temporary file was left")
	}
}

func TestMemoryRetryByUUID(t *testing.T) {
	run := func(argv []string, _ time.Duration) (int, string, string, error) {
		if argv[1] == "--query-gpu=uuid,memory.total" {
			return 0, u1 + ", 16000", "", nil
		}
		return 0, strings.Replace(row(u1, CardQuery), "24564", "[N/A]", 1), "", nil
	}
	_, _, cards := ReadCards(nil, run, t.TempDir())
	if len(cards) != 1 || cards[0].Numbers["memory_total_mb"] == nil || *cards[0].Numbers["memory_total_mb"] != 16000 {
		t.Fatal(cards)
	}
}

func TestCardNameWithCommasAndWideCharacters(t *testing.T) {
	const row = "GPU-12345678-9abc-4def-8123-456789abcdef, 0x233010DE, 0x16C210DE, 96.00.89.00.01, 550.54.15, [N/A], 81559, 901, 350.00, 350.00, 350.00, 350.00, 1980, 1593, 5, 5, 16, 16, 00000000:41:00.0, NVIDIA H100 PCIe, 80 GB (東京) – A&B\r\n"
	run := func([]string, time.Duration) (int, string, string, error) { return 0, row, "", nil }
	state, why, cards := ReadCards(nil, run, t.TempDir())
	if state != "read" || len(cards) != 1 {
		t.Fatalf("%s, %s, %d cards", state, why, len(cards))
	}
	c := cards[0]
	if name := c.Text["name"]; name == nil || *name != "NVIDIA H100 PCIe, 80 GB (東京) – A&B" {
		t.Fatal("lost part of the card name")
	}
	if mb := c.Numbers["memory_total_mb"]; mb == nil || *mb != 81559 || c.Text["driver_model"] != nil {
		t.Fatal("incorrect memory or driver model")
	}
}
