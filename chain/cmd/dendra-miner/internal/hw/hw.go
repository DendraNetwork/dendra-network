// Package hw reads hardware in a container without keys or network access.
// Report missing readings separately from absent cards.
package hw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/asciijson"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/lines"
)

const (
	DetailName = "hw-detail.json"
	Schema     = 1

	SMITimeout = 20 * time.Second
)

// Cards states told by deploy/join.sh (DENDRA_HW_CARDS): cards Docker hands this service, cards it cannot
// hand it, none.
const (
	CardsNoToolkit = "no_toolkit"
	CardsNone      = "none"
)

var (
	uuidPattern    = regexp.MustCompile(`^GPU-[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	machinePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// CardQuery lists the fields requested from nvidia-smi, the name last since it is the only
// value that may hold a comma.
var CardQuery = []string{"uuid", "pci.device_id", "pci.sub_device_id", "vbios_version", "driver_version", "driver_model.current",
	"memory.total", "memory.used", "power.limit", "enforced.power.limit", "power.default_limit",
	"power.max_limit", "clocks.max.graphics", "clocks.max.memory", "pcie.link.gen.current", "pcie.link.gen.max",
	"pcie.link.width.current", "pcie.link.width.max", "pci.bus_id", "name"}

type named struct{ field, key string }

// Keep the text and numeric fields in report order.
var textFields = []named{{"pci.device_id", "pci_device_id"}, {"pci.sub_device_id", "pci_subsystem_id"}, {"vbios_version", "vbios"},
	{"driver_version", "driver"}, {"driver_model.current", "driver_model"}, {"name", "name"}}
var numberFields = []named{{"memory.total", "memory_total_mb"}, {"memory.used", "memory_used_mb"}, {"power.limit", "power_limit_w"},
	{"enforced.power.limit", "power_enforced_w"}, {"power.default_limit", "power_default_w"},
	{"power.max_limit", "power_max_w"}, {"clocks.max.graphics", "clock_max_graphics_mhz"},
	{"clocks.max.memory", "clock_max_memory_mhz"}, {"pcie.link.gen.current", "pcie_gen_current"},
	{"pcie.link.gen.max", "pcie_gen_max"}, {"pcie.link.width.current", "pcie_width_current"},
	{"pcie.link.width.max", "pcie_width_max"}}

var unreadValues = map[string]bool{"": true, "n/a": true, "[n/a]": true, "[not supported]": true, "not supported": true,
	"[unknown error]": true, "[insufficient permissions]": true}

// Fingerprint hashes the card UUID so the raw identifier never reaches files or logs.
func Fingerprint(uuid string) string {
	h := sha256.Sum256(append(append([]byte("dendra-gpu-fingerprint"), 0), []byte(uuid)...))
	return hex.EncodeToString(h[:])
}

// Run runs one command within a bound: its exit code and streams, or an error when it could not start
// (exec.ErrNotFound for a missing binary) or did not end in time (context.DeadlineExceeded).
type Run func(argv []string, timeout time.Duration) (int, string, string, error)

// Exec is Run on this machine, with an empty stdin.
func Exec(argv []string, timeout time.Duration) (int, string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	if ctx.Err() != nil {
		return 0, "", "", context.DeadlineExceeded
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), out.String(), errb.String(), nil
	}
	if err != nil {
		return 0, "", "", err
	}
	return 0, out.String(), errb.String(), nil
}

// value returns the stripped text, nil when it says it was not read.
func value(raw string) *string {
	v := strings.TrimSpace(raw)
	if unreadValues[strings.ToLower(v)] {
		return nil
	}
	return &v
}

// number returns a whole, finite, non-negative number rounded half to even, or nil.
func number(raw *string) *int64 {
	if raw == nil {
		return nil
	}
	s := strings.TrimSpace(*raw)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || strings.ContainsAny(s, "xX") || math.IsNaN(v) || v < 0 || v > 9e18 {
		return nil
	}
	n := int64(math.RoundToEven(v))
	return &n
}

// queryError reports a response that cannot be read as a card table.
type queryError struct{ why string }

func (e *queryError) Error() string { return e.why }

type table struct {
	order []string
	rows  map[string]map[string]*string
}

func (t *table) put(uuid string, vals map[string]*string) {
	if t.rows == nil {
		t.rows = map[string]map[string]*string{}
	}
	if _, seen := t.rows[uuid]; !seen {
		t.order = append(t.order, uuid)
		t.rows[uuid] = vals
		return
	}
	for k, v := range vals {
		t.rows[uuid][k] = v
	}
}

// query returns the cards of one nvidia-smi query, in their order.
func query(run Run, fields []string) (*table, error) {
	rc, out, errText, err := run([]string{"nvidia-smi", "--query-gpu=" + strings.Join(fields, ","), "--format=csv,noheader,nounits"}, SMITimeout)
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		why := errText
		if why == "" {
			why = out
		}
		return nil, &queryError{clip(strings.TrimSpace(why), 200)}
	}
	t := &table{}
	for line := range lines.Nonempty(out) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		vals := strings.SplitN(line, ",", len(fields))
		if len(vals) != len(fields) {
			return nil, &queryError{"a row of another shape"}
		}
		uuid := strings.TrimSpace(vals[0])
		if !uuidPattern.MatchString(uuid) {
			return nil, &queryError{"a row without a card UUID"}
		}
		row := map[string]*string{}
		for i, f := range fields[1:] {
			row[f] = value(vals[i+1])
		}
		t.put(uuid, row)
	}
	return t, nil
}

// Retry fields separately after a driver refusal so unsupported fields do not hide the rest of the card.
func cardRows(run Run) (*table, error) {
	t, err := query(run, CardQuery)
	if err == nil {
		for _, uuid := range t.order {
			mb := number(t.rows[uuid]["memory.total"])
			if mb != nil && *mb > 0 {
				continue
			}
			// Some drivers return a complete row with an unsupported memory field.
			if totals, e := query(run, []string{"uuid", "memory.total"}); e == nil {
				for _, id := range t.order {
					if v := totals.rows[id]["memory.total"]; v != nil {
						t.rows[id]["memory.total"] = v
					}
				}
			}
			break
		}
		return t, nil
	}
	// Split a rejected query only when the driver ran. Retrying cannot restore a missing binary.
	var qe *queryError
	if !errors.As(err, &qe) {
		return nil, err
	}
	all := &table{}
	for _, field := range CardQuery[1:] {
		part, err := query(run, []string{"uuid", field})
		if err != nil {
			if errors.As(err, &qe) {
				continue
			}
			return nil, err
		}
		for _, uuid := range part.order {
			all.put(uuid, part.rows[uuid])
		}
	}
	if len(all.order) == 0 {
		// No field answered; the cards may still be listed.
		if ids, e := query(run, []string{"uuid"}); e == nil && len(ids.order) > 0 {
			return ids, nil
		}
		return nil, &queryError{"no field could be read"}
	}
	return all, nil
}

// ColdBudget reads available memory before the pod starts its own engine.
func ColdBudget(run Run) (string, error) {
	t, err := query(run, []string{"uuid", "memory.total", "memory.free"})
	if err != nil {
		t, err = query(run, []string{"uuid", "memory.total"})
	}
	if err != nil {
		t, err = query(run, []string{"uuid"})
	}
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, uuid := range t.order {
		total := t.rows[uuid]["memory.total"]
		if total == nil {
			fmt.Fprintln(&b, uuid, "? ?")
			continue
		}
		free := "?"
		if v := t.rows[uuid]["memory.free"]; v != nil {
			free = *v
		}
		fmt.Fprintln(&b, uuid, *total, free)
	}
	return b.String(), nil
}

// Card keeps the field order of the hardware detail file.
type Card struct {
	PCIBus      string // Local reconciliation only.
	Fingerprint string
	Text        map[string]*string
	Numbers     map[string]*int64
}

func readFile(root, rel string) string {
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		return ""
	}
	return strings.ToValidUTF8(string(b), string(utf8.RuneError))
}

func IsWSL(root string) bool {
	return strings.Contains(strings.ToLower(readFile(root, "proc/version")), "microsoft")
}

// ReadCards reports the state and reason alongside the cards.
func ReadCards(env map[string]string, run Run, root string) (string, string, []Card) {
	told := strings.TrimSpace(env["DENDRA_HW_CARDS"])
	if told == CardsNone {
		return "read", "", []Card{}
	}
	if told == CardsNoToolkit {
		return "not_read", "no_toolkit", []Card{}
	}
	t, err := cardRows(run)
	if err != nil {
		var qe *queryError
		switch {
		case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
			return "not_read", "no_driver", []Card{}
		case errors.Is(err, context.DeadlineExceeded):
			return "not_read", "timeout", []Card{}
		case errors.As(err, &qe):
			return "not_read", "unreadable", []Card{}
		}
		return "not_read", "unreadable", []Card{}
	}
	if len(t.order) == 0 {
		return "not_read", "unreadable", []Card{}
	}
	order := t.order
	if pinned := strings.TrimSpace(env["DENDRA_GPU_UUID"]); pinned != "" {
		var kept []string
		for _, u := range order {
			if strings.EqualFold(u, pinned) {
				kept = append(kept, u)
			}
		}
		if len(kept) == 0 {
			return "not_read", "wrong_card", []Card{}
		}
		order = kept
	}
	cards := []Card{}
	for _, uuid := range order {
		vals := t.rows[uuid]
		c := Card{Fingerprint: Fingerprint(uuid), Text: map[string]*string{}, Numbers: map[string]*int64{}}
		if bus := vals["pci.bus_id"]; bus != nil {
			c.PCIBus = strings.ToLower(*bus)
		}
		for _, f := range textFields {
			c.Text[f.key] = vals[f.field]
		}
		for _, f := range numberFields {
			c.Numbers[f.key] = number(vals[f.field])
		}
		cards = append(cards, c)
	}
	return "read", "", cards
}

type Host struct {
	CPUModel                        string
	CoresTotal, CoresAllocated      *int64
	RAMTotal, RAMAllocated, RAMUsed *int64
	CPUUsedPct, DiskFree            *int64
	Kind, HostKind                  string
}

var (
	modelName   = regexp.MustCompile(`(?m)^model name\s*:\s*(.+)$`)
	processor   = regexp.MustCompile(`(?m)^processor\s*:`)
	hypervisor  = regexp.MustCompile(`(?m)^flags\s*:.*\bhypervisor\b`)
	cpuLine     = regexp.MustCompile(`^cpu\s+([0-9 ]+)`)
	asciiDigits = regexp.MustCompile(`^[0-9]+$`)
)

func meminfoMB(text, key string) *int64 {
	m := regexp.MustCompile(`(?m)^` + key + `:\s+([0-9]+) kB`).FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return nil
	}
	n /= 1024
	return &n
}

func cpuTimes(root string) (int64, int64, bool) {
	m := cpuLine.FindStringSubmatch(readFile(root, "proc/stat"))
	if m == nil {
		return 0, 0, false
	}
	var v []int64
	for _, f := range strings.Fields(m[1]) {
		n, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		v = append(v, n)
	}
	if len(v) < 4 {
		return 0, 0, false
	}
	idle := v[3]
	if len(v) > 4 {
		idle += v[4]
	}
	var total int64
	for _, n := range v {
		total += n
	}
	return idle, total, true
}

func ptr(n int64) *int64 { return &n }

func ReadHost(env map[string]string, root string, sample time.Duration) Host {
	cpuinfo, meminfo := readFile(root, "proc/cpuinfo"), readFile(root, "proc/meminfo")
	h := Host{}
	if m := modelName.FindStringSubmatch(cpuinfo); m != nil {
		h.CPUModel = strings.TrimSpace(m[1])
	}
	if n := len(processor.FindAllString(cpuinfo, -1)); n > 0 {
		h.CoresTotal = ptr(int64(n))
	}
	h.CoresAllocated = h.CoresTotal
	quota := strings.Fields(readFile(root, "sys/fs/cgroup/cpu.max"))
	if h.CoresTotal != nil && len(quota) == 2 && asciiDigits.MatchString(quota[0]) && asciiDigits.MatchString(quota[1]) {
		q, _ := strconv.ParseInt(quota[0], 10, 64)
		p, _ := strconv.ParseInt(quota[1], 10, 64)
		if p > 0 {
			h.CoresAllocated = ptr(min(*h.CoresTotal, max(1, int64(math.Ceil(float64(q)/float64(p))))))
		}
	}
	h.RAMTotal = meminfoMB(meminfo, "MemTotal")
	avail := meminfoMB(meminfo, "MemAvailable")
	h.RAMAllocated = h.RAMTotal
	limit := strings.TrimSpace(readFile(root, "sys/fs/cgroup/memory.max"))
	if limit == "" {
		limit = strings.TrimSpace(readFile(root, "sys/fs/cgroup/memory/memory.limit_in_bytes"))
	}
	if h.RAMTotal != nil && *h.RAMTotal != 0 && asciiDigits.MatchString(limit) {
		if l, err := strconv.ParseInt(limit, 10, 64); err == nil {
			h.RAMAllocated = ptr(min(*h.RAMTotal, l/1048576))
		} else {
			h.RAMAllocated = ptr(*h.RAMTotal)
		}
	}
	if h.RAMTotal != nil && avail != nil {
		h.RAMUsed = ptr(*h.RAMTotal - *avail)
	}
	if idle1, total1, ok := cpuTimes(root); ok && sample > 0 {
		time.Sleep(sample)
		if idle2, total2, ok := cpuTimes(root); ok && total2 > total1 {
			pct := math.RoundToEven(100 * (1 - float64(idle2-idle1)/float64(total2-total1)))
			h.CPUUsedPct = ptr(int64(max(0, min(100, pct))))
		}
	}
	dir := env["DENDRA_HW_DIR"]
	if dir == "" {
		dir = root
	}
	h.DiskFree = diskFreeMB(dir)
	switch {
	case env["DENDRA_HW_HOST_CONTAINER"] == "1":
		h.Kind = "container"
	case cpuinfo == "":
		h.Kind = ""
	case hypervisor.MatchString(cpuinfo):
		h.Kind = "virtual"
	default:
		h.Kind = "physical"
	}
	if IsWSL(root) {
		h.HostKind = "wsl"
	} else {
		h.HostKind = strings.TrimSpace(env["DENDRA_JUDGE_HOST_KIND"])
	}
	if h.HostKind != "wsl" && h.HostKind != "desktop" && h.HostKind != "server" {
		h.HostKind = ""
	}
	return h
}

type Detail struct {
	CUDA                    string
	At                      int64
	Machine                 string
	Host                    Host
	CardsState, CardsReason string
	Cards                   []Card
}

// Read returns the cards, the machine key deploy/join.sh computed, and the host.
func Read(env map[string]string, run Run, root string, now time.Time, sample time.Duration) Detail {
	state, reason, cards := ReadCards(env, run, root)
	machine := strings.TrimSpace(env["DENDRA_HW_MACHINE"])
	if !machinePattern.MatchString(machine) {
		machine = ""
	}
	return Detail{At: now.Unix(), Machine: machine, Host: ReadHost(env, root, sample), CardsState: state, CardsReason: reason, Cards: cards}
}

// JSON preserves field order and uses compact separators and ASCII escapes.
func (d Detail) JSON() []byte {
	var b bytes.Buffer
	w := func(parts ...string) {
		for _, p := range parts {
			b.WriteString(p)
		}
	}
	w(`{"schema":`, strconv.Itoa(Schema), `,"at":`, strconv.FormatInt(d.At, 10), `,"machine":`, asciijson.Quote(d.Machine), `,"host":{`)
	h := d.Host
	w(`"cpu_model":`, asciijson.Quote(h.CPUModel), `,"cores_total":`, num(h.CoresTotal), `,"cores_allocated":`, num(h.CoresAllocated),
		`,"ram_total_mb":`, num(h.RAMTotal), `,"ram_allocated_mb":`, num(h.RAMAllocated), `,"ram_used_mb":`, num(h.RAMUsed),
		`,"cpu_used_pct":`, num(h.CPUUsedPct), `,"disk_free_mb":`, num(h.DiskFree), `,"kind":`, asciijson.Quote(h.Kind),
		`,"host_kind":`, asciijson.Quote(h.HostKind), `},"cards_state":`, asciijson.Quote(d.CardsState), `,"cards_reason":`, asciijson.Quote(d.CardsReason), `,"cards":[`)
	for i, c := range d.Cards {
		if i > 0 {
			w(",")
		}
		w(`{"fingerprint":`, asciijson.Quote(c.Fingerprint))
		for _, f := range textFields {
			w(",", asciijson.Quote(f.key), ":", text(c.Text[f.key]))
		}
		for _, f := range numberFields {
			w(",", asciijson.Quote(f.key), ":", num(c.Numbers[f.key]))
		}
		w("}")
	}
	w("]}")
	return b.Bytes()
}

func num(v *int64) string {
	if v == nil {
		return "null"
	}
	return strconv.FormatInt(*v, 10)
}

func text(v *string) string {
	if v == nil {
		return "null"
	}
	return asciijson.Quote(*v)
}

// Write replaces the detail file with mode 0644 so a separate miner user can read it.
func Write(dir string, d Detail) error {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".hw-detail.*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(d.JSON()); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, DetailName))
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}
