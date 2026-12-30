package hwsend

import (
	"encoding/json"
	"math/big"
	"sort"
	"strconv"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// Field order is part of the signature. Only these readings may leave the miner.
type host struct {
	CPUModel       any `json:"cpu_model"`
	CoresTotal     any `json:"cores_total"`
	CoresAllocated any `json:"cores_allocated"`
	RAMTotal       any `json:"ram_total_mb"`
	RAMAllocated   any `json:"ram_allocated_mb"`
	RAMUsed        any `json:"ram_used_mb"`
	CPUUsed        any `json:"cpu_used_pct"`
	DiskFree       any `json:"disk_free_mb"`
	Kind           any `json:"kind"`
	HostKind       any `json:"host_kind"`
}

type card struct {
	Fingerprint   any `json:"fingerprint"`
	Name          any `json:"name"`
	Device        any `json:"pci_device_id"`
	Subsystem     any `json:"pci_subsystem_id"`
	VBIOS         any `json:"vbios"`
	Driver        any `json:"driver"`
	DriverModel   any `json:"driver_model"`
	MemoryTotal   any `json:"memory_total_mb"`
	MemoryUsed    any `json:"memory_used_mb"`
	PowerLimit    any `json:"power_limit_w"`
	PowerEnforced any `json:"power_enforced_w"`
	PowerDefault  any `json:"power_default_w"`
	PowerMax      any `json:"power_max_w"`
	GraphicsClock any `json:"clock_max_graphics_mhz"`
	MemoryClock   any `json:"clock_max_memory_mhz"`
	Generation    any `json:"pcie_gen_current"`
	MaxGeneration any `json:"pcie_gen_max"`
	Width         any `json:"pcie_width_current"`
	MaxWidth      any `json:"pcie_width_max"`
}

// A reading is a scalar. Never forward a nested object or list of private fields.
func reading(v any) any {
	switch n := v.(type) {
	case string, bool:
		return n
	case json.Number:
		if n == "-0" {
			return 0
		}
		if _, ok := integer(n); ok {
			return n
		}
		if f, err := n.Float64(); err == nil {
			return decimal(f)
		}
	}
	return nil
}

type engineModel struct {
	Name  string   `json:"name"`
	Size  *big.Int `json:"size_mb"`
	VRAM  *big.Int `json:"size_vram_mb"`
	Speed any      `json:"words_per_s"`
}

type networkStats struct {
	Latency any `json:"latency_ms"`
	Lag     any `json:"node_lag_blocks,omitempty"`
	Age     any `json:"node_age_seconds,omitempty"`
	ETA     any `json:"node_eta_seconds,omitempty"`
}

func progress(s string) any {
	n, err := strconv.ParseUint(s, 10, 52)
	if err != nil {
		return "?"
	}
	return n
}

type report struct {
	Schema      int     `json:"schema"`
	Kit         *uint64 `json:"kit_version"`
	Machine     string  `json:"machine"`
	Host        any     `json:"host"`
	CardsState  string  `json:"cards_state"`
	CardsReason string  `json:"cards_reason"`
	Cards       []card  `json:"cards"`
	Engine      struct {
		Models []any `json:"models"`
	} `json:"engine"`
	Network     networkStats `json:"network"`
	Memory      []memoryRow  `json:"memtest"`
	WorkModel   *string      `json:"work_model,omitempty"`
	Verdict     string       `json:"work_model_verdict,omitempty"`
	NodeEnabled *bool        `json:"node_enabled,omitempty"`
	NodeWhy     string       `json:"node_why,omitempty"`
}

// BuildBody returns the exact bytes to sign and the number of cards that survived trimming.
func BuildBody(d Detail, models []any, latency any, kit *uint64) ([]byte, int) {
	r := report{Schema: Schema, Kit: kit, Machine: d.Machine, Host: struct{}{}, CardsState: d.CardsState,
		CardsReason: d.CardsReason, NodeEnabled: d.NodeEnabled, Verdict: d.WorkVerdict}
	if d.Host != nil {
		r.Host = d.Host
	}
	if models == nil {
		models = []any{}
	}
	r.Engine.Models = models
	r.Network.Latency = latency
	if p := d.Progress; p != nil {
		r.Network.Lag, r.Network.Age, r.Network.ETA = progress(p.Lag), progress(p.Age), progress(p.ETA)
	}
	if d.WorkVerdict != "" {
		r.WorkModel = &d.WorkModel
	}
	if d.NodeEnabled != nil && !*d.NodeEnabled {
		r.NodeWhy = telemetry.NodeReason(d.NodeWhy)
	}
	if d.Cards == nil {
		d.Cards = []card{}
	}
	withCards := func(n int) []byte {
		r.Cards = d.Cards[:n]
		r.Memory = d.memory.rows(r.Cards, kit, d.CardsState == "read")
		return encode(r, false)
	}
	n := len(d.Cards)
	body := withCards(n)
	if len(body) > MaxBody && n > 0 {
		// Each additional card increases the body size, even with no memory result.
		n = sort.Search(n, func(i int) bool { return len(withCards(i+1)) > MaxBody })
		body = withCards(n)
	}
	for len(body) > MaxBody && len(r.Memory) > 0 {
		r.Memory = r.Memory[:len(r.Memory)-1]
		body = encode(r, false)
	}
	if len(body) == 0 {
		return nil, 0
	}
	return body, n
}
