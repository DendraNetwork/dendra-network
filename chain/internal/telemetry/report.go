package telemetry

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	Version      = 1
	MaxSnapshot  = 256 << 10 // A local file combines the separately bounded inventory and measurements.
	MaxBody      = 128 << 10
	MaxReportAge = 30 * 24 * time.Hour
	ClockSkew    = 2 * time.Minute
)

type Role string
type Kind string

const (
	Miner Role = "miner"
	Judge Role = "judge"
	Node  Role = "node"

	NodeSync     Kind = "node_sync"
	Inventory    Kind = "inventory"
	Heartbeat    Kind = "heartbeat"
	Measurements Kind = "measurements"
	Health       Kind = "health"
)

var (
	networkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	hexID       = regexp.MustCompile(`^[a-f0-9]{32}$`)
	sha         = regexp.MustCompile(`^[a-f0-9]{64}$`)
	label       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 ._:()+,@/-]{0,119}$`)
)

type Scope struct {
	Network string `json:"network"`
	Genesis string `json:"genesis"`
}

func (s Scope) Valid() bool {
	return networkName.MatchString(s.Network) && sha.MatchString(s.Genesis)
}

func (s Scope) StateDir(dir string) string { return filepath.Join(dir, s.Network, s.Genesis) }

type Identity struct {
	Machine  string `json:"machine"`
	Instance string `json:"instance"`
	Role     Role   `json:"role"`
	Epoch    uint32 `json:"epoch"`
}

func InstanceID(s string) bool { return hexID.MatchString(s) }

func (i Identity) valid() bool {
	return hexID.MatchString(i.Machine) && hexID.MatchString(i.Instance) && i.Role.valid() && i.Epoch > 0
}

func (r Role) valid() bool { return r == Miner || r == Judge || r == Node }

type Envelope struct {
	Scope
	Identity
	Version  int    `json:"version"`
	Counter  uint64 `json:"counter"`
	Kind     Kind   `json:"kind"`
	Measured int64  `json:"measured_at"`
	Window   int64  `json:"window_seconds"`
}

type Report struct {
	Envelope
	Body      json.RawMessage `json:"body"`
	Signature []byte          `json:"signature"`
}

func NewReport(s Scope, i Identity, counter uint64, kind Kind, at time.Time, window time.Duration, p Payload) (Report, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return Report{}, err
	}
	r := Report{Envelope: Envelope{Scope: s, Identity: i, Version: Version, Counter: counter, Kind: kind, Measured: at.Unix(), Window: int64(window / time.Second)}, Body: body}
	_, err = r.Payload()
	return r, err
}

func (r Report) signingBytes() []byte {
	header, _ := json.Marshal(r.Envelope)
	digest := sha256.Sum256(r.Body)
	return append(append([]byte("dendra/telemetry/report/v1:"), header...), digest[:]...)
}

func (r *Report) Sign(key ed25519.PrivateKey) {
	r.Signature = ed25519.Sign(key, r.signingBytes())
}

func (r Report) Verify(key ed25519.PublicKey) bool {
	return len(key) == ed25519.PublicKeySize && ed25519.Verify(key, r.signingBytes(), r.Signature)
}

func (r Report) Fingerprint() [32]byte { return sha256.Sum256(r.signingBytes()) }

func (r Report) Payload() (Payload, error) {
	if !r.Scope.Valid() || !r.Identity.valid() || r.Version != Version || r.Counter == 0 || r.Counter > math.MaxInt64 ||
		r.Measured <= 0 || r.Window < 0 || r.Window > 86400 {
		return Payload{}, errors.New("invalid report envelope")
	}
	p, err := DecodePayload(r.Body)
	if err != nil {
		return p, err
	}
	if r.Kind == JudgeStages {
		if r.Role == Judge && p.Judging != nil && p.Judging.valid(r.Measured) && p.Updates == nil && p.Inventory == nil && len(p.Metrics) == 0 && r.Window == 0 {
			return p, nil
		}
		return p, errors.New("body does not match report kind")
	}
	if r.Kind == KitUpdate {
		if r.Role != Node && p.Updates != nil && p.Updates.valid(r.Measured) && p.Judging == nil && p.Inventory == nil && len(p.Metrics) == 0 && r.Window == 0 {
			return p, nil
		}
		return p, errors.New("body does not match report kind")
	}
	if p.Judging != nil || p.Updates != nil {
		return p, errors.New("body does not match report kind")
	}
	switch r.Kind {
	case NodeSync:
		if r.Window == 0 && p.nodeStatus(r.Role) {
			return p, nil
		}
	case Inventory:
		if p.Inventory != nil && len(p.Metrics) == 0 && r.Window == 0 {
			return p, nil
		}
	case Heartbeat:
		if p.Inventory == nil && r.Window == 0 {
			return p, nil
		}
	case Health:
		if p.Inventory == nil {
			return p, nil
		}
	case Measurements:
		if p.Inventory == nil && r.Window > 0 {
			return p, nil
		}
	}
	return p, errors.New("body does not match report kind")
}

type Enrollment struct {
	Scope
	Identity
	Version   int    `json:"version"`
	Key       []byte `json:"key"`
	Signature []byte `json:"signature,omitempty"`
}

func (e Enrollment) signingBytes() []byte {
	e.Signature = nil
	b, _ := json.Marshal(e)
	return append([]byte("dendra/telemetry/enroll/v1:"), b...)
}

func (e Enrollment) Valid() bool {
	return e.Scope.Valid() && e.Identity.valid() && e.Version == Version &&
		len(e.Key) == ed25519.PublicKeySize && ed25519.Verify(e.Key, e.signingBytes(), e.Signature)
}

func (s Scope) EnrollmentKind() string { return "telemetry-enroll/" + s.Network }

type Payload struct {
	Inventory *Hardware `json:"hardware,omitempty"`
	Metrics   []Metric  `json:"metrics,omitempty"`
	// Judging and Updates each go in a report of their own kind: a collector refuses a whole report that has a field it does
	// not know.
	Judging *JudgeOutcomes `json:"judging,omitempty"`
	Updates *UpdateVisits  `json:"updates,omitempty"`
}

type Hardware struct {
	NodeWhy      string             `json:"node_why,omitempty"`
	Rig          string             `json:"rig_id,omitempty"`
	Slot         string             `json:"slot,omitempty"`
	Rates        map[string]float64 `json:"tokens_per_second,omitempty"`
	Details      Readings           `json:"details,omitempty"`
	LoadedModels *[]string          `json:"loaded_models,omitempty"`
	CPU          string             `json:"cpu,omitempty"`
	Cores        *int64             `json:"cores,omitempty"`
	RAM          *int64             `json:"ram_mib,omitempty"`
	System       string             `json:"system,omitempty"`
	Platform     string             `json:"platform,omitempty"`
	Distribution string             `json:"distribution,omitempty"`
	Release      string             `json:"release,omitempty"`
	Kernel       string             `json:"kernel,omitempty"`
	Architecture string             `json:"architecture,omitempty"`
	Kit          string             `json:"kit,omitempty"`
	Process      string             `json:"process,omitempty"`
	Commit       string             `json:"commit,omitempty"`
	Consensus    string             `json:"consensus,omitempty"`
	Engine       string             `json:"engine,omitempty"`
	Model        string             `json:"model,omitempty"`
	ModelSource  string             `json:"model_source,omitempty"`
	Digest       string             `json:"model_digest,omitempty"`
	CardsState   string             `json:"cards_state"`
	Cards        []Card             `json:"cards,omitempty"`
}

type Card struct {
	Details   Readings `json:"details,omitempty"`
	Model     string   `json:"model"`
	Driver    string   `json:"driver,omitempty"`
	VBIOS     string   `json:"vbios,omitempty"`
	Memory    *int64   `json:"memory_mib,omitempty"`
	OtherVRAM *int64   `json:"other_vram_mib,omitempty"`
}

func SafeDigest(s string) string {
	if sha.MatchString(s) {
		return s
	}
	return ""
}

var personalLabel = regexp.MustCompile(`(?i)([a-z0-9._%+-]+@[a-z0-9.-]+[.][a-z]{2,}|(?:dendra|dm)1[a-z0-9]{20,}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

var addressPart = regexp.MustCompile(`[0-9A-Fa-f:.]+`)

func SafeLabel(s string) string {
	if !label.MatchString(s) {
		return ""
	}
	return withoutIdentifiers(s)
}

var regionName = regexp.MustCompile(`^[\p{L}][\p{L}\p{M}0-9 .’'()-]*$`)

var regionIdentifier = regexp.MustCompile(`(?i)[0-9a-f]{32}|(?:[0-9]{1,3}\.){3}[0-9]{1,3}`)

// SafeRegion accepts bounded geographical names in their local spelling.
func SafeRegion(s string) string {
	if len(s) > 128 || !regionName.MatchString(s) || regionIdentifier.MatchString(s) {
		return ""
	}
	return withoutIdentifiers(s)
}

func withoutIdentifiers(s string) string {
	if personalLabel.MatchString(s) {
		return ""
	}
	for _, part := range addressPart.FindAllString(s, -1) {
		if net.ParseIP(strings.Trim(part, ".")) != nil {
			return ""
		}
		// IPv4 with a port or a label prefix is common in an image reference.
		for _, word := range strings.Split(part, ":") {
			if net.ParseIP(strings.Trim(word, ".")) != nil {
				return ""
			}
		}
	}
	return s
}

func ValidSlot(s string) bool {
	n, err := strconv.ParseUint(s, 10, 6)
	return err == nil && strconv.FormatUint(n, 10) == s
}

func (h Hardware) valid() bool {
	if h.NodeWhy != "" && NodeReason(h.NodeWhy) != h.NodeWhy {
		return false
	}
	if h.Rig != "" && !InstanceID(h.Rig) || h.Slot != "" && !ValidSlot(h.Slot) {
		return false
	}
	for _, s := range []string{h.CPU, h.System, h.Platform, h.Distribution, h.Release, h.Kernel, h.Architecture,
		h.Kit, h.Process, h.Commit, h.Consensus, h.Engine, h.Model, h.ModelSource} {
		if s != "" && SafeLabel(s) == "" {
			return false
		}
	}
	if !h.Details.valid("hardware") {
		return false
	}
	if len(h.Rates) > 0 && h.LoadedModels == nil {
		return false
	}
	resident := map[string]bool{}
	if h.LoadedModels != nil {
		if len(*h.LoadedModels) > 64 {
			return false
		}
		for _, name := range *h.LoadedModels {
			resident[name] = true
			if SafeLabel(name) == "" {
				return false
			}
		}
	}
	for name, rate := range h.Rates {
		if !resident[name] || rate <= 0 || rate > 1<<40 {
			return false
		}
	}
	if h.Digest != "" && !sha.MatchString(h.Digest) {
		return false
	}
	switch h.CardsState {
	case "measured", "partial":
	case "unavailable", "stale", "not_applicable":
		if len(h.Cards) > 0 {
			return false
		}
	default:
		return false
	}
	if len(h.Cards) > 64 || !countOK(h.Cores) || !countOK(h.RAM) {
		return false
	}
	for _, c := range h.Cards {
		if !c.Details.valid("card") || (SafeLabel(c.Model) == "" && c.Model != "?") || (c.Driver != "" && SafeLabel(c.Driver) == "") ||
			(c.VBIOS != "" && SafeLabel(c.VBIOS) == "") || !countOK(c.Memory) || !countOK(c.OtherVRAM) {
			return false
		}
	}
	return true
}

func countOK(v *int64) bool { return v == nil || (*v >= 0 && *v <= 1<<40) }

type Metric struct {
	Name    string   `json:"name"`
	State   string   `json:"state"`
	Unit    string   `json:"unit"`
	Source  string   `json:"source"`
	Value   *float64 `json:"value,omitempty"`
	Samples int64    `json:"samples,omitempty"`
	Card    *int     `json:"card,omitempty"`
}

type metricSpec struct {
	unit, source string
	min, max     float64
}

var metricSpecs = map[string]metricSpec{
	"p2p_reachable":         {"boolean", "inbound_peer", 0, 1},
	"node_disk_used":        {"mib", "chain_volume", 0, 1 << 40},
	"judge_cpu_seconds":     {"seconds", "engine_cgroup", 0, 1 << 52},
	"judge_ram_used":        {"mib", "engine_cgroup", 0, 1 << 40},
	"height":                {"blocks", "rpc", 0, 1 << 52},
	"reference_height":      {"blocks", "reference_rpc", 0, 1 << 52},
	"node_eta":              {"seconds", "rpc_comparison", 0, 1 << 52},
	"node_lag":              {"blocks", "rpc_comparison", 0, 1 << 52},
	"head_age":              {"milliseconds", "rpc", 0, 1 << 40},
	"block_interval":        {"milliseconds", "block_headers", 0, 1 << 40},
	"head_arrival_interval": {"milliseconds", "observer", 0, 1 << 40},
	"catching_up":           {"boolean", "rpc", 0, 1},
	"peer_in":               {"peers", "rpc", 0, 1000000},
	"peer_out":              {"peers", "rpc", 0, 1000000},
	"cpu_load":              {"percent", "host", 0, 100},
	"ram_used":              {"mib", "host", 0, 1 << 40},
	"disk_free":             {"mib", "host", 0, 1 << 40},
	"cpu_allocated":         {"cores", "cgroup", 0, 1 << 20},
	"ram_allocated":         {"mib", "cgroup", 0, 1 << 40},
	"vram_used":             {"mib", "gpu", 0, 1 << 40},
	"gpu_load":              {"percent", "gpu", 0, 100},
	"gpu_clock":             {"megahertz", "gpu", 0, 1000000},
	"gpu_power":             {"watts", "gpu", 0, 100000},
	"gpu_temperature":       {"celsius", "gpu", -50, 250},
	"generation_mean":       {"milliseconds", "engine", 0, 1 << 40},
	"generation_p95":        {"milliseconds", "engine", 0, 1 << 40},
	"tokens_per_second":     {"tokens_per_second", "engine", 0, 1 << 40},
	"first_token":           {"milliseconds", "engine", 0, 1 << 40},
	"embedding_mean":        {"milliseconds", "engine", 0, 1 << 40},
	"embedding_p95":         {"milliseconds", "engine", 0, 1 << 40},
	"audit_mean":            {"milliseconds", "judge", 0, 1 << 40},
	"audit_p95":             {"milliseconds", "judge", 0, 1 << 40},
	"selftest_passed":       {"checks", "selftest", 0, 100},
	"selftest_failed":       {"checks", "selftest", 0, 100},
	"selftest_unmeasured":   {"checks", "selftest", 0, 100},
	"last_success":          {"unix_seconds", "process", 0, 1 << 40},
	"rpc_latency":           {"milliseconds", "rpc", 0, 1 << 40},
	"registry_latency":      {"milliseconds", "collector", 0, 1 << 40},
	"model_ready":           {"boolean", "engine", 0, 1},
	"rpc_null":              {"boolean", "rpc", 0, 1},
	"rpc_wrong":             {"boolean", "rpc", 0, 1},
	"rpc_stale":             {"boolean", "rpc", 0, 1},
	"selftest_at":           {"unix_seconds", "selftest", 0, 1 << 40},
	"engine_ready":          {"boolean", "engine", 0, 1},
	"seat_active":           {"boolean", "chain", 0, 1},
	"last_verdict_height":   {"blocks", "chain", 0, 1 << 52},
	"missed_draws":          {"draws", "chain", 0, 1 << 52},
}

func State(name, state string) Metric {
	s := metricSpecs[name]
	return Metric{Name: name, State: state, Unit: s.unit, Source: s.source}
}

func Unavailable(name string) Metric { return State(name, "unavailable") }

func Measured(name string, value float64) Metric {
	m := State(name, "measured")
	m.Value = &value
	return m
}

func (m Metric) valid() bool {
	spec, ok := metricSpecs[m.Name]
	if !ok || m.Unit != spec.unit || m.Source != spec.source || m.Samples < 0 || m.Samples > 1<<40 {
		return false
	}
	if (spec.source == "gpu") != (m.Card != nil) || (m.Card != nil && (*m.Card < 0 || *m.Card >= 64)) {
		return false
	}
	switch m.State {
	case "measured":
		return m.Value != nil && *m.Value >= spec.min && *m.Value <= spec.max &&
			(spec.unit != "boolean" || *m.Value == 0 || *m.Value == 1)
	case "unavailable", "stale", "not_applicable":
		return m.Value == nil && m.Samples == 0
	default:
		return false
	}
}

func DecodePayload(body json.RawMessage) (Payload, error) {
	if len(body) > MaxBody {
		return Payload{}, errors.New("report payload too large")
	}
	return DecodeSnapshot(body)
}

func DecodeSnapshot(body json.RawMessage) (Payload, error) {
	var p Payload
	if err := decodeLimited(body, &p, MaxSnapshot); err != nil {
		return p, err
	}
	// Canonical bodies have no duplicate fields, alternate field names or nulls.
	b, err := json.Marshal(p)
	if err != nil || !bytes.Equal(b, body) || len(p.Metrics) > 384 || (p.Inventory != nil && !p.Inventory.valid()) {
		return p, errors.New("invalid report payload")
	}
	type series struct {
		name string
		card int
	}
	seen := map[series]bool{}
	for _, m := range p.Metrics {
		s := series{m.Name, -1}
		if m.Card != nil {
			s.card = *m.Card
		}
		if seen[s] || !m.valid() {
			return p, errors.New("invalid report metric")
		}
		seen[s] = true
	}
	return p, nil
}

func DecodeReport(raw []byte) (Report, error) {
	var r Report
	if err := decodeCanonical(raw, &r); err != nil {
		return r, err
	}
	return r, nil
}

func DecodeEnrollment(raw []byte) (Enrollment, error) {
	var e Enrollment
	if err := decodeCanonical(raw, &e); err != nil {
		return e, err
	}
	return e, nil
}

func decodeCanonical(raw []byte, out any) error {
	if err := DecodeStrict(raw, out); err != nil {
		return err
	}
	canonical, err := json.Marshal(out)
	if err != nil || !bytes.Equal(canonical, raw) {
		return errors.New("invalid canonical document")
	}
	return nil
}

func DecodeStrict(raw []byte, out any) error {
	return decodeLimited(raw, out, MaxBody)
}
func decodeLimited(raw []byte, out any, limit int) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > limit || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid JSON document")
	}
	return nil
}
