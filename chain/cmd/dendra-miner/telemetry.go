package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

var processVersion, processCommit string

type inferenceSamples = telemetry.Samples

func telemetryTarget(n *config.Network) (telemetry.Scope, string, bool) {
	if n == nil {
		return telemetry.Scope{}, "", false
	}
	scope := telemetry.Scope{Network: n.ChainID, Genesis: n.GenesisSHA256}
	return scope, n.HWReportURL, scope.Valid() && telemetry.Destination(n.HWReportURL)
}

func hasLocalTelemetryNode(local, ref string) bool { return telemetry.LocalNode(local, ref) }

func writeTelemetryJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return wire.PrivateWrite(path, raw)
}

func hostMetrics(h hw.Host) []telemetry.Metric {
	values := []struct {
		name  string
		value *int64
	}{
		{"cpu_load", h.CPUUsedPct}, {"ram_used", h.RAMUsed}, {"disk_free", h.DiskFree},
		{"cpu_allocated", h.CoresAllocated}, {"ram_allocated", h.RAMAllocated},
	}
	out := make([]telemetry.Metric, 0, len(values))
	for _, entry := range values {
		m := telemetry.Unavailable(entry.name)
		if entry.value != nil {
			m = telemetry.Measured(entry.name, float64(*entry.value))
		}
		out = append(out, m)
	}
	return out
}

func writeTelemetryProbe(dir, root string, d hw.Detail, sensors map[string]map[string]*int64) error {
	h := telemetry.Hardware{CPU: telemetry.SafeLabel(d.Host.CPUModel), Cores: d.Host.CoresTotal, RAM: d.Host.RAMTotal, CardsState: "unavailable"}
	telemetry.System(root, &h)
	if h.Platform == "" {
		h.Platform = d.Host.HostKind
	}
	h.Details = telemetry.MachineReadings(root, dir, h)
	h.Details.Count("disk_total_mib", hw.DiskTotalMiB(dir))
	metrics := hostMetrics(d.Host)
	var buses []string
	if d.CardsState == "read" {
		h.CardsState = "measured"
		if len(d.Cards) > 64 {
			h.CardsState = "partial"
		}
		for _, c := range d.Cards[:min(len(d.Cards), 64)] {
			buses = append(buses, c.PCIBus)
			label := func(k string) string {
				if s := c.Text[k]; s != nil {
					return telemetry.SafeLabel(*s)
				}
				return ""
			}
			model := label("name")
			if model == "" {
				model = "?"
			}
			i := len(h.Cards)
			details := telemetry.UnknownReadings("card")
			if fingerprint := telemetry.SafeDigest(c.Fingerprint); fingerprint != "" {
				details["fingerprint"] = fingerprint
			}
			details.Label("cuda_driver", d.CUDA)
			details.Label("driver_name", "NVIDIA")
			for key, v := range c.Text {
				if _, ok := details[key]; ok && v != nil {
					details.Label(key, *v)
				}
			}
			for key, v := range c.Numbers {
				if _, ok := details[key]; ok {
					details.Count(key, v)
				}
			}
			for field, key := range map[string]string{"clocks.gr": "clock_graphics_mhz", "clocks.mem": "clock_memory_mhz", "power.draw": "power_draw_w", "temperature.gpu": "temperature_c"} {
				details.Count(key, sensors[c.Fingerprint][field])
			}
			h.Cards = append(h.Cards, telemetry.Card{Details: details, Model: model, Driver: label("driver"), VBIOS: label("vbios"), Memory: c.Numbers["memory_total_mb"]})
			for _, entry := range []struct {
				name  string
				value *int64
			}{
				{"vram_used", c.Numbers["memory_used_mb"]},
				{"gpu_clock", sensors[c.Fingerprint]["clocks.gr"]},
				{"gpu_load", sensors[c.Fingerprint]["utilization.gpu"]},
				{"gpu_temperature", sensors[c.Fingerprint]["temperature.gpu"]},
				{"gpu_power", sensors[c.Fingerprint]["power.draw"]},
			} {
				m := telemetry.Unavailable(entry.name)
				if v := entry.value; v != nil {
					m = telemetry.Measured(entry.name, float64(*v))
				}
				m.Card = &i
				metrics = append(metrics, m)
			}
		}
	}
	telemetry.PCIModels(root, &h, buses)
	if h.CardsState == "measured" {
		h.Details["gpu_count"] = fmt.Sprint(len(h.Cards))
	}
	return writeTelemetryJSON(filepath.Join(dir, telemetry.SnapshotFile), telemetry.Payload{Inventory: &h, Metrics: metrics})
}

func readTelemetryProbe(dir string, now time.Time) telemetry.Payload {
	if dir == "" {
		dir = hwsend.DetailDirDefault
	}
	return telemetry.ReadSnapshot(dir, now)
}

func writeCapacityInventory(dir, machine, model string, h *telemetry.Hardware) error {
	if machine == "" {
		return fmt.Errorf("machine identity is unavailable")
	}
	inventory := map[string]any{"source": "go_hardware_probe", "node_id": machine, "gpu_count": "?", "cpu_model": nil, "cpu_cores": nil, "ram_mb": nil, "model": model, "measured_at": time.Now().Unix()}
	if h != nil {
		inventory["cards_state"] = h.CardsState
		if h.CardsState == "measured" {
			inventory["gpu_count"] = len(h.Cards)
		}
		if h.CPU != "" {
			inventory["cpu_model"] = h.CPU
		}
		inventory["cpu_cores"], inventory["ram_mb"] = h.Cores, h.RAM
		if len(h.Cards) > 0 {
			inventory["gpu_model"], inventory["gpu"], inventory["vram_mb"] = h.Cards[0].Model, h.Cards[0].Model, h.Cards[0].Memory
		}
	} else {
		inventory["cards_state"] = "unavailable"
	}
	inventory["judge_backend"] = judgeBackend(h)
	return writeTelemetryJSON(filepath.Join(dir, capacity.InventoryName), inventory)
}

func judgeBackend(h *telemetry.Hardware) string {
	var ram *int64
	if h != nil {
		ram = h.RAM
	}
	if gate, _ := judgerole.ReadGate(ram, os.Getenv); gate == judgerole.GateTrue {
		return "cpu"
	}
	return "none"
}

func operatorProof(c *chaincli.Chain, address, dir string) telemetry.OperatorProof {
	return func(kind string, body []byte) (map[string]string, error) {
		signingAddress := address
		if signingAddress == "" {
			raw, _, err := command(c.Input(), append([]string{"keys", "show", c.ID, "-a"}, c.KeyFlags()...)...)
			if err != nil {
				return nil, err
			}
			signingAddress = strings.TrimSpace(raw)
		}
		signer := &relay.Signer{Chain: c, Address: signingAddress, Dir: dir}
		return signer.Sign(kind, c.ID, body)
	}
}

type processProbe struct {
	cloud                   bool
	cardEngine              bool
	endpoint, model, source string
	version                 *uint64
	samples                 *telemetry.Samples
	chainRPC, chainID       string
	healthFile              string
	judge                   bool
	stages                  func() telemetry.JudgeOutcomes
}

type residentModel struct {
	Name string
	VRAM json.RawMessage `json:"size_vram"`
}

// PCI-only entries can describe controllers outside the engine container.
func engineCard(cards []telemetry.Card) *telemetry.Card {
	var card *telemetry.Card
	for i := range cards {
		if telemetry.SafeDigest(cards[i].Details["fingerprint"]) == "" {
			continue
		}
		if card != nil {
			return nil
		}
		card = &cards[i]
	}
	return card
}

func otherVRAM(card telemetry.Card, models []residentModel) *int64 {
	const bytesPerMiB = 1 << 20
	const maxMiB = 1 << 40
	used, err := strconv.ParseInt(card.Details["memory_used_mb"], 10, 64)
	if err != nil || used < 0 || used > maxMiB {
		return nil
	}
	var engineBytes int64
	for _, model := range models {
		size, err := strconv.ParseInt(string(model.VRAM), 10, 64)
		if err != nil || size < 0 || size > maxMiB*bytesPerMiB-engineBytes {
			return nil
		}
		engineBytes += size
	}
	other := max(0, used*bytesPerMiB-engineBytes) / bytesPerMiB
	return &other
}

func (q processProbe) collect(ctx context.Context, kind telemetry.Kind) telemetry.Payload {
	probe := readTelemetryProbe(os.Getenv(hwsend.DetailDirEnv), time.Now())
	switch kind {
	case telemetry.Inventory:
		h := probe.Inventory
		if h == nil {
			fallback := telemetry.BasicHardware("/")
			h = &fallback
		}
		if rig := os.Getenv("DENDRA_RIG_ID"); telemetry.InstanceID(rig) {
			h.Rig = rig
		}
		if slot, ok := strings.CutPrefix(os.Getenv("DENDRA_CARD_LABEL"), "g"); ok && telemetry.ValidSlot(slot) {
			h.Slot = slot
		}
		h.Process, h.Commit = telemetry.SafeLabel(processVersion), telemetry.SafeLabel(processCommit)
		if h.Process == "dev" {
			h.Process = ""
		}
		if h.Commit == "unknown" {
			h.Commit = ""
		}
		if q.cloud {
			raw, _ := os.ReadFile("/app/built-for/MINER_VERSION")
			h.Process = telemetry.SafeLabel(strings.TrimSpace(string(raw)))
			if h.Process == "dev" {
				h.Process = ""
			}
		}
		if q.version != nil {
			h.Kit = fmt.Sprint(*q.version)
		}
		q.readResidents(ctx, h)
		h.Model, h.ModelSource = telemetry.SafeLabel(q.model), telemetry.SafeLabel(q.source)
		var v struct{ Version string }
		if telemetry.ReadJSON(ctx, q.endpoint, "/api/version", &v) == nil {
			h.Engine = telemetry.SafeLabel(v.Version)
		}
		if state, digest, _ := enginepkg.ReadWeights(q.endpoint, q.model); state == enginepkg.WeightsFound {
			h.Digest = telemetry.SafeDigest(strings.TrimPrefix(digest, "sha256:"))
		}
		return telemetry.Payload{Inventory: h}
	case telemetry.Measurements:
		// Read the quotas in the process's own cgroup. The sidecar has independent limits.
		process := hostMetrics(hw.ReadHost(nil, "/", 0))
		var metrics []telemetry.Metric
		for _, m := range probe.Metrics {
			if m.Name != "cpu_allocated" && m.Name != "ram_allocated" {
				metrics = append(metrics, m)
			}
		}
		if q.judge {
			metrics = append(metrics, telemetry.JudgeResources("/judge-models/.engine-usage", time.Now())...)
		}
		metrics = append(metrics, process[3:]...)
		return telemetry.Payload{Metrics: append(metrics, q.samples.Window()...)}
	case telemetry.Health:
		ready := telemetry.Unavailable("engine_ready")
		if q.endpoint != "" {
			var v struct{ Version string }
			if telemetry.ReadJSON(ctx, q.endpoint, "/api/version", &v) == nil && v.Version != "" {
				ready = telemetry.Measured("engine_ready", 1)
			}
		}
		resident := telemetry.Unavailable("model_ready")
		if ready.Value != nil && q.model != "" {
			if models, ok := q.residents(ctx); ok {
				resident = telemetry.Measured("model_ready", 0)
				for _, m := range models {
					if enginepkg.ModelRef(m.Name) == enginepkg.ModelRef(q.model) {
						resident = telemetry.Measured("model_ready", 1)
						break
					}
				}
			}
		}
		metrics := []telemetry.Metric{ready, resident, q.samples.LastSuccess()}
		metrics = append(metrics, telemetry.RPCHealth(ctx, q.chainRPC, q.chainID)...)
		if q.healthFile != "" {
			metrics = append(metrics, healthCounts(q.healthFile, time.Now())...)
		}
		return telemetry.Payload{Metrics: metrics}
	case telemetry.JudgeStages:
		if q.stages == nil {
			return telemetry.Payload{}
		}
		counts := q.stages()
		return telemetry.Payload{Judging: &counts}
	case telemetry.KitUpdate:
		// The kit writes this file for the app's folder. A miner started another way has none, and reports nothing.
		raw, err := os.ReadFile(filepath.Join(appPublicDir, kitUpdateFile))
		if err != nil {
			return telemetry.Payload{}
		}
		visits, ok := telemetry.ReadUpdateVisits(raw, time.Now())
		if !ok {
			return telemetry.Payload{}
		}
		return telemetry.Payload{Updates: &visits}
	default:
		return telemetry.Payload{}
	}
}

func (q processProbe) residents(ctx context.Context) ([]residentModel, bool) {
	var listing struct{ Models *[]residentModel }
	if telemetry.ReadJSON(ctx, q.endpoint, "/api/ps", &listing) != nil || listing.Models == nil ||
		len(*listing.Models) > 64 {
		return nil, false
	}
	return *listing.Models, true
}

func (q processProbe) readResidents(ctx context.Context, h *telemetry.Hardware) {
	models, ok := q.residents(ctx)
	if !ok {
		return
	}
	if q.cardEngine {
		if card := engineCard(h.Cards); card != nil {
			card.OtherVRAM = otherVRAM(*card, models)
		}
	}
	names := make([]string, 0, len(models))
	for _, model := range models {
		if name := telemetry.SafeLabel(model.Name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == len(models) {
		h.LoadedModels = &names
		h.Rates = q.samples.ResidentRates(names, time.Now())
		if q.cloud {
			h.Rates = podRates("/tmp/dendra-pod-decode.json", names, time.Now())
		}
	}
}

func healthCounts(path string, now time.Time) []telemetry.Metric {
	names := []string{"selftest_passed", "selftest_failed", "selftest_unmeasured"}
	keys := []string{selftest.OK, selftest.KO, selftest.Unmeasured}
	var b struct {
		At      int64             `json:"generated_epoch"`
		Checks  []selftest.Result `json:"checks"`
		Summary map[string]int    `json:"summary"`
	}
	raw, err := os.ReadFile(path)
	readable := err == nil && json.Unmarshal(raw, &b) == nil && b.At > 0
	age := now.Sub(time.Unix(b.At, 0))
	metrics := make([]telemetry.Metric, len(names))
	for i, name := range names {
		metrics[i] = telemetry.Unavailable(name)
		if readable {
			if age > 70*time.Minute || age < -telemetry.ClockSkew {
				metrics[i] = telemetry.State(name, "stale")
			} else if count, ok := b.Summary[keys[i]]; ok && count >= 0 && count <= 100 {
				metrics[i] = telemetry.Measured(name, float64(count))
			}
		}
	}
	// Include the date only for a complete, internally consistent hourly run.
	seen := map[string]int{}
	for _, check := range b.Checks {
		seen[check.ID]++
	}
	complete := len(b.Checks) == b.Summary["checks"]
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("C%d", i)
		if i <= 9 || seen["C10"]+seen["C11"]+seen["C12"] > 0 {
			complete = complete && seen[id] == 1
		}
	}
	for key, n := range selftest.Counts(b.Checks) {
		v, ok := b.Summary[key]
		complete = complete && ok && v == n
	}
	if readable && complete && age >= 0 && age <= 70*time.Minute {
		metrics = append(metrics, telemetry.Measured("selftest_at", float64(b.At)))
	}
	return metrics
}

const machineLink = "/data/telemetry-link"

// kitUpdateFile is written by deploy/mainnet-miner/update-schedule.sh::publish_visits.
const kitUpdateFile = "kit-update.json"

func kitUpdateLine(dir string, now time.Time) string {
	raw, err := os.ReadFile(filepath.Join(dir, kitUpdateFile))
	if err != nil {
		return "no record. The next installation or update writes one."
	}
	v, ok := telemetry.ReadUpdateVisits(raw, now)
	if !ok {
		return "the record could not be read. Run " + hostcmd.Update("--verify-schedule")
	}
	last := "no visit yet"
	if v.Visit > 0 {
		last = "last visit " + time.Unix(v.Visit, 0).UTC().Format("2006-01-02 15:04 UTC") + ", result " + v.Result
	}
	switch {
	case v.Overdue(now):
		return last + ". No visit has come for two days. To see why: " + hostcmd.Update("--verify-schedule")
	case v.Failed():
		return last + ". The last update did not install, and the kit tries it again later. The end of kit-update.log says why."
	case v.Stuck():
		return last + " (" + v.Reason + "). The visits come, but none ends well. The end of kit-update.log says why."
	}
	return last + "."
}

func telemetryMachineDir(scope telemetry.Scope, keys string) string {
	if linked := os.Getenv("DENDRA_TELEMETRY_MACHINE_DIR"); linked != "" {
		return scope.StateDir(linked)
	}
	return scope.StateDir(filepath.Join(keys, "telemetry"))
}

func enrollLocalObserver(ctx context.Context, n *config.Network, dir string, proof telemetry.OperatorProof) {
	scope, target, ok := telemetryTarget(n)
	if !ok {
		return
	}
	file := filepath.Join(telemetryMachineDir(scope, dir), "node-enrollment.json")
	var enrolled telemetry.Identity
	var renewed time.Time
	for ctx.Err() == nil {
		if raw, err := os.ReadFile(file); err == nil {
			if e, err := telemetry.DecodeEnrollment(raw); err == nil && e.Scope == scope && e.Role == telemetry.Node && (e.Identity != enrolled || time.Since(renewed) > 15*time.Minute) {
				if machine, err := telemetry.MachineID(telemetryMachineDir(scope, dir)); err == nil && e.Machine == machine {
					if telemetry.Enroll(ctx, target, e, proof) == nil {
						enrolled, renewed = e.Identity, time.Now()
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func runTelemetry(ctx context.Context, n *config.Network, dir, instance string, role telemetry.Role, proof telemetry.OperatorProof,
	collect func(context.Context, telemetry.Kind) telemetry.Payload, log func(string)) {
	scope, target, ok := telemetryTarget(n)
	if !ok {
		return
	}
	for ctx.Err() == nil {
		q, err := telemetry.OpenSharedQueue(scope.StateDir(filepath.Join(dir, "telemetry")), telemetryMachineDir(scope, dir), instance, role)
		if err == nil {
			defer q.Close()
			agent := &telemetry.Agent{Scope: scope, Endpoint: target, Queue: q, Authorize: proof, Collect: collect, Log: log, DeliveryStatus: telemetry.DeliveryStatus(env("DENDRA_TELEMETRY_STATUS_DIR", os.Getenv("DENDRA_TELEMETRY_MACHINE_DIR")))}
			if reason := os.Getenv("DENDRA_NODE_WHY"); role == telemetry.Miner && reason != "" {
				agent.NodeStatus = func() telemetry.Payload {
					return telemetry.Payload{Inventory: &telemetry.Hardware{NodeWhy: telemetry.NodeReason(reason), CardsState: "unavailable"}}
				}
			}
			agent.Run(ctx)
			return
		}
		log("telemetry queue is unavailable")
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func telemetryTask(n *config.Network, dir string, role telemetry.Role, proof telemetry.OperatorProof,
	collect func(context.Context, telemetry.Kind) telemetry.Payload, log func(string)) supervise.Task {
	return supervise.Task{Name: "telemetry-" + string(role), Run: func(ctx context.Context, beat func()) error {
		beat()
		runTelemetry(ctx, n, dir, string(role), role, proof, collect, log)
		return nil
	}}
}

func startJudgeTelemetry(parent context.Context, n *config.Network, w *judgeWorker, log func(string)) func() {
	if _, _, ok := telemetryTarget(n); !ok || w.chain.ChainID != n.ChainID {
		return func() {}
	}
	w.engine.telemetry = new(inferenceSamples)
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	probe := processProbe{judge: true, endpoint: w.engine.endpoint, model: w.model, source: w.source,
		chainID: n.ChainID, version: w.kit, samples: w.engine.telemetry, chainRPC: w.chain.Node, stages: w.ledger.tally.snapshot}
	go func() {
		defer close(done)
		tag := sha256.Sum256([]byte(w.chain.ID))
		runTelemetry(ctx, n, w.dir, fmt.Sprintf("judge-%x", tag[:12]), telemetry.Judge, operatorProof(&w.chain.Chain, "", w.dir), probe.collect, log)
	}()
	return func() { cancel(); <-done }
}

func noteEngineSample(samples *telemetry.Samples, d object, elapsed time.Duration) {
	tokens, a := wire.UintValue(d["eval_count"])
	nanos, b := wire.UintValue(d["eval_duration"])
	if !a || !b || tokens > 1<<31 || nanos > uint64((24*time.Hour).Nanoseconds()) {
		tokens, nanos = 0, 0
	}
	model, _ := d["model"].(string)
	samples.NoteRate(model, tokens, time.Duration(nanos), time.Now())
	samples.Add("generation", elapsed, int(tokens), time.Duration(nanos))
}

// The Python pod engine publishes the model and the counters from its last actual decode.
func podRates(path string, names []string, now time.Time) map[string]float64 {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	var values map[string]struct {
		Tokens uint64
		Nanos  int64
		At     int64
	}
	if err := json.NewDecoder(io.LimitReader(file, 64<<10)).Decode(&values); err != nil {
		return nil
	}
	var samples telemetry.Samples
	for _, name := range names {
		if v, ok := values[name]; ok {
			samples.NoteRate(name, v.Tokens, time.Duration(v.Nanos), time.Unix(v.At, 0))
		}
	}
	return samples.ResidentRates(names, now)
}
