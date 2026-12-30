// Package hwsend signs private hardware reports. Only the isolated reader has access to the cards.
package hwsend

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

const (
	KindPrefix        = "hw-detail/"
	Schema            = 1
	DetailName        = "hw-detail.json" // Same file as internal/hw.DetailName. Keep the reader separate from the signer.
	DetailDirEnv      = "DENDRA_HW_DIR"
	DetailDirDefault  = "/data/hw"
	StatusFileEnv     = "DENDRA_HW_STATUS_FILE"
	StatusFileDefault = "/tmp/dendra-hw-status.json"
	DetailMaxAge      = 3 * 3600 // seconds: the reader writes every hour, three missed readings make it stale
	MaxBody           = 15 * 1024
	MaxModels         = 8
	Period            = time.Hour
	FirstDelay        = 180 * time.Second
	RetryFirst        = 600 * time.Second
	RetryMax          = 3600 * time.Second
	HealthTimeout     = 10 * time.Second
	EngineTimeout     = 5 * time.Second
	PostTimeout       = 15 * time.Second
)

// The outcomes of a round.
const (
	Sent        = "sent"
	NoRegistry  = "no-registry"
	NoChain     = "no-chain"
	CatchingUp  = "catching-up"
	NoKey       = "no-key"
	Unsigned    = "unsigned"
	Refused     = "refused"
	Unreachable = "unreachable"
	Error       = "error"
	// Unconfigured is a round of a machine whose network file names no registry (hw_report_url): nothing is
	// asked or sent.
	Unconfigured = "unconfigured"
)

// ReportURLEnv carries the hardware registry address from the signed network declaration.
const ReportURLEnv = "DENDRA_HW_REPORT_URL"

// ReportURLOf is the registry's address of env, without a trailing slash, or "" when env names none or names
// something that is not an http(s) URL without credentials: a machine with no registry sends nothing.
func ReportURLOf(env map[string]string) string {
	v := strings.TrimRight(strings.TrimSpace(env[ReportURLEnv]), "/")
	u, err := url.Parse(v)
	if v == "" || err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return v
}

// HealthOf returns the registry endpoint to check before signing.
func HealthOf(report string) string { return report + "/health" }

// Answer is one `dendrad` run: its streams, its exit code, and whether it ran to one.
type Answer struct {
	Out, Err string
	Code     int
	Ran      bool
}

// Speeds are the engine's speeds by model name, and why they are not read when Values is empty.
type Speeds struct {
	Values map[string]float64
	Why    string
}

type Deps struct {
	WorkPolicy func() (string, string)
	// Get is an HTTP GET that follows no redirect: the code (0 when nothing answered), the answer of a 2xx
	// (64 KiB at most, invalid UTF-8 replaced) and the milliseconds it took.
	Get func(url string, timeout time.Duration) (code int, text string, ms int)
	// Post sends the report and follows no redirect: the code (0 when nothing answered) and why.
	Post func(url string, body []byte, headers map[string]string) (code int, why string)
	// Status runs `dendrad status --output json [--node <node>]`.
	Status func(node string) Answer
	// Sign returns the signature headers of body under kind at height, for ident.
	Sign   func(body []byte, ident, kind string, height uint64, node string) (map[string]string, error)
	Kit    func() *uint64
	Speeds func() Speeds
	Now    func() time.Time
}

// Result records the outcome of one round.
type Result map[string]any

func (r Result) Outcome() string { s, _ := r["outcome"].(string); return s }

// NextDelay is an hour once sent, and while no registry answers; otherwise sooner,
// growing.
func NextDelay(outcome string, failures int) time.Duration {
	if outcome == Sent || outcome == NoRegistry {
		return Period
	}
	n := min(max(1, failures)-1, 16)
	return min(RetryMax, RetryFirst*time.Duration(1<<n))
}

// legacyIdentity is the pre-rename name of the resolved identity file.
const legacyIdentity = "\x69\x64\x65\x6e\x74\x69\x74\x65\x2d\x72\x65\x73\x6f\x6c\x75\x65"

// Identity returns the resolved dm1 identity,
// else the name asked for.
func Identity(keydir, asked string) string {
	path := filepath.Join(keydir, "resolved-identity")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(keydir, legacyIdentity)); err == nil {
			path = filepath.Join(keydir, legacyIdentity)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return asked
	}
	v := strings.Join(strings.FieldsFunc(string(b), space), "")
	if strings.HasPrefix(v, "dm1") {
		return v
	}
	return asked
}

// Detail is the part of the reader's file the report carries.
type Detail struct {
	WorkModel, WorkVerdict string
	memory                 memoryReport
	NodeEnabled            *bool
	NodeWhy                string
	Progress               *telemetry.NodeProgress
	Machine                string
	Host                   *host
	CardsState             string
	CardsReason            string
	Cards                  []card
}

// fresh accepts a timestamp within the age limit and rejects future readings.
func fresh(at any, now time.Time, age float64) bool {
	text, ok := integer(at)
	if !ok {
		return false
	}
	f, err := strconv.ParseFloat(text, 64)
	d := float64(now.UnixNano())/1e9 - f
	return err == nil && d >= 0 && d <= age
}

// ReadDetail leaves cards and host unread when the file is absent or stale.
func ReadDetail(dir string, now time.Time) Detail {
	d := Detail{CardsState: "not_read", Cards: []card{}, memory: readMemory(filepath.Join(dir, "memory"), now)}
	doc := readJSON(filepath.Join(dir, DetailName))
	if doc == nil {
		d.CardsReason = "no_reader"
		return d
	}
	if !fresh(doc["at"], now, DetailMaxAge) {
		d.CardsReason = "stale"
		return d
	}
	d.Machine = wire.Text(doc["machine"])
	h := wire.Obj(doc["host"])
	d.Host = &host{
		CPUModel:       reading(h["cpu_model"]),
		CoresTotal:     reading(h["cores_total"]),
		CoresAllocated: reading(h["cores_allocated"]),
		RAMTotal:       reading(h["ram_total_mb"]),
		RAMAllocated:   reading(h["ram_allocated_mb"]),
		RAMUsed:        reading(h["ram_used_mb"]),
		CPUUsed:        reading(h["cpu_used_pct"]),
		DiskFree:       reading(h["disk_free_mb"]),
		Kind:           reading(h["kind"]),
		HostKind:       reading(h["host_kind"]),
	}
	if doc["cards_state"] != "read" {
		d.CardsReason = wire.Text(doc["cards_reason"])
		return d
	}
	d.CardsState = "read"
	cards, _ := doc["cards"].([]any)
	for _, v := range cards {
		if c := wire.Obj(v); c != nil {
			d.Cards = append(d.Cards, card{
				Fingerprint:   reading(c["fingerprint"]),
				Name:          reading(c["name"]),
				Device:        reading(c["pci_device_id"]),
				Subsystem:     reading(c["pci_subsystem_id"]),
				VBIOS:         reading(c["vbios"]),
				Driver:        reading(c["driver"]),
				DriverModel:   reading(c["driver_model"]),
				MemoryTotal:   reading(c["memory_total_mb"]),
				MemoryUsed:    reading(c["memory_used_mb"]),
				PowerLimit:    reading(c["power_limit_w"]),
				PowerEnforced: reading(c["power_enforced_w"]),
				PowerDefault:  reading(c["power_default_w"]),
				PowerMax:      reading(c["power_max_w"]),
				GraphicsClock: reading(c["clock_max_graphics_mhz"]),
				MemoryClock:   reading(c["clock_max_memory_mhz"]),
				Generation:    reading(c["pcie_gen_current"]),
				MaxGeneration: reading(c["pcie_gen_max"]),
				Width:         reading(c["pcie_width_current"]),
				MaxWidth:      reading(c["pcie_width_max"]),
			})
		}
	}
	return d
}

// ModelName returns a model's name without the registry host it was pulled from.
func ModelName(name string) string {
	first, rest, sep := strings.Cut(name, "/")
	if sep && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost") {
		return rest
	}
	return name
}

const mib = 1048576

func megabytes(v any) *big.Int {
	text, ok := integer(v)
	if !ok {
		return nil
	}
	n, ok := new(big.Int).SetString(text, 10)
	if !ok || n.Sign() < 0 {
		return nil
	}
	return n.Quo(n, big.NewInt(mib))
}

// EngineModels returns what the engines this miner talks to hold, from their
// `/api/ps`, the card's engine first, then the judge's; eight at most.
func EngineModels(env map[string]string, get func(string, time.Duration) (int, string, int), speeds map[string]float64) []any {
	var ends []string
	first := env["OLLAMA_ENDPOINT"]
	if first == "" {
		first = "http://ollama:11434"
	}
	for _, v := range []string{first, env["DENDRA_JUDGE_ENDPOINT"]} {
		v = strings.TrimRight(strings.TrimFunc(v, space), "/")
		known := false
		for _, e := range ends {
			known = known || e == v
		}
		if v != "" && !known {
			ends = append(ends, v)
		}
	}
	out := []any{}
	for _, end := range ends {
		code, body, _ := get(end+"/api/ps", EngineTimeout)
		if code != http.StatusOK {
			continue
		}
		models, _ := object([]byte(body))["models"].([]any)
		for _, v := range models {
			m := wire.Obj(v)
			name, ok := m["name"].(string)
			if !ok {
				continue
			}
			model := engineModel{Name: ModelName(name), Size: megabytes(m["size"]), VRAM: megabytes(m["size_vram"])}
			if speed, ok := speeds[name]; ok {
				model.Speed = decimal(speed)
			}
			out = append(out, model)
			if len(out) == MaxModels {
				return out
			}
		}
	}
	return out
}

var (
	networkPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	heightPattern  = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// A missing or empty status section can also appear under its Go field name.
func section(d wire.Object, name, alternate string) wire.Object {
	m, ok := d[name].(wire.Object)
	if d[name] == nil || ok && len(m) == 0 {
		return wire.Obj(d[alternate])
	}
	return m
}

// ChainStatus reads the output of dendrad status for the network, the height and
// whether the node is catching up (true only for a JSON true); ok false when they are not read.
func ChainStatus(a Answer) (network string, height *big.Int, catching bool, ok bool) {
	if !a.Ran || a.Code != 0 {
		return "", nil, false, false
	}
	data := []byte(a.Out)
	if !json.Valid(data) {
		data = []byte(a.Err)
	}
	d := object(data)
	info := section(d, "node_info", "NodeInfo")
	sync := section(d, "sync_info", "SyncInfo")
	network = wire.Text(info["network"])
	if !networkPattern.MatchString(network) {
		return "", nil, false, false
	}
	h := sync["latest_block_height"]
	text, ok := h.(string)
	if !ok {
		text, ok = integer(h)
	}
	if !ok || !heightPattern.MatchString(text) {
		return "", nil, false, false
	}
	height, ok = new(big.Int).SetString(text, 10)
	if !ok || height.Sign() <= 0 {
		return "", nil, false, false
	}
	catching, _ = sync["catching_up"].(bool)
	return network, height, catching, true
}

// statusCode reports None when no server answered.
func statusCode(code int) string {
	if code == 0 {
		return "None"
	}
	return fmt.Sprint(code)
}

// healthMark says whether the answer is exactly {"service": "dendra-hwreg", "status": "ok"}.
func healthMark(code int, text string) bool {
	if code != 200 {
		return false
	}
	o := object([]byte(text))
	return len(o) == 2 && o["service"] == "dendra-hwreg" && o["status"] == "ok"
}

// OneRound signs nothing until the registry answers, the identity is resolved
// and the node gives a network and a height while not catching up; nothing is sent unsigned.
func OneRound(asked, keydir string, env map[string]string, d Deps) Result {
	ident := Identity(keydir, asked)
	out := Result{"identity": ident, "at": d.Now().Unix()}
	done := func(outcome, why string, more ...any) Result {
		for i := 0; i+1 < len(more); i += 2 {
			out[more[i].(string)] = more[i+1]
		}
		out["outcome"], out["why"] = outcome, why
		return out
	}
	report := ReportURLOf(env)
	if report == "" {
		return done(Unconfigured, "the network file names no hardware registry (hw_report_url): nothing is sent")
	}
	code, text, latency := d.Get(HealthOf(report), HealthTimeout)
	const unavailable = "the network's hardware registry is unavailable (HTTP 404)"
	if code == http.StatusNotFound {
		return done(NoRegistry, unavailable, "http_code", code)
	}
	if code == 0 && text != "" {
		return done(NoRegistry, "cannot read hardware registry health: "+text)
	}
	if !healthMark(code, text) {
		return done(NoRegistry, fmt.Sprintf("%s does not answer as the hardware registry (HTTP %s): nothing is sent", HealthOf(report), statusCode(code)))
	}
	if !strings.HasPrefix(ident, "dm1") {
		return done(NoKey, "the daemon has not resolved this identity yet: nothing is signed")
	}
	node := strings.TrimFunc(env["DENDRA_NODE"], space)
	network, height, catching, ok := ChainStatus(d.Status(node))
	if !ok {
		return done(NoChain, "the node's status gave no network and height: nothing is signed")
	}
	if catching {
		return done(CatchingUp, fmt.Sprintf("the node is catching up (height %s): a report signed now would be refused", height))
	}
	dir := env[DetailDirEnv]
	if dir == "" {
		dir = DetailDirDefault
	}
	now := d.Now()
	detail := ReadDetail(dir, now)
	if d.WorkPolicy != nil {
		detail.WorkModel, detail.WorkVerdict = d.WorkPolicy()
	}
	if dir := env["DENDRA_MEMTEST_DIR"]; dir != "" {
		detail.memory = readMemory(dir, now)
	}
	if value, ok := env["DENDRA_NODE_ENABLED"]; ok && (value == "true" || value == "false") {
		enabled := value == "true"
		detail.NodeEnabled = &enabled
		detail.NodeWhy = env["DENDRA_NODE_WHY"]
		if enabled {
			p := telemetry.ReadNodeProgress(env["DENDRA_NODE_PROGRESS"], now)
			detail.Progress = &p
		}
	}
	speeds := d.Speeds()
	if speeds.Why != "" {
		out["engine_speed"] = speeds.Why
	}
	body, cards := BuildBody(detail, EngineModels(env, d.Get, speeds.Values), latency, d.Kit())
	if len(body) == 0 {
		return done(Unsigned, "cannot encode the hardware report")
	}
	if !height.IsUint64() {
		// The signed message encodes the height as an unsigned 64-bit integer.
		return done(Unsigned, "signing returned nothing (the height is beyond 64 bits): nothing is sent")
	}
	headers, err := d.Sign(body, ident, KindPrefix+network, height.Uint64(), node)
	if err != nil {
		return done(Unsigned, fmt.Sprintf("signing returned nothing (%s): nothing is sent", wire.Clip(err.Error(), 160)))
	}
	if len(headers) == 0 {
		return done(Unsigned, "signing returned nothing: nothing is sent")
	}
	pcode, why := d.Post(report, body, headers)
	if pcode == 200 {
		return done(Sent, fmt.Sprintf("accepted (%s cards: %d)", detail.CardsState, cards), "cards", cards)
	}
	if pcode == 0 {
		return done(Unreachable, fmt.Sprintf("%s did not answer (%s)", report, why))
	}
	if pcode == http.StatusNotFound {
		return done(Refused, unavailable, "http_code", pcode)
	}
	return done(Refused, fmt.Sprintf("%s refused the report (HTTP %d)", report, pcode), "http_code", pcode)
}

// WriteStatus omits fingerprints, keys and location. A failed status write leaves the round unchanged.
func WriteStatus(path string, r Result) {
	doc := struct {
		Identity any `json:"identity"`
		At       any `json:"at"`
		Outcome  any `json:"outcome"`
		Why      any `json:"why"`
		Cards    any `json:"cards"`
		Code     any `json:"http_code"`
	}{r["identity"], r["at"], r["outcome"], r["why"], r["cards"], r["http_code"]}
	if data := encode(doc, true); data != nil {
		_ = wire.PrivateWrite(path, data)
	}
}

// LineOf formats the log line of one round.
func LineOf(r Result, next time.Duration) string {
	if r["http_code"] == http.StatusNotFound {
		return fmt.Sprintf("Private hardware report paused: %s. The hardware report is informational and does not affect mainnet pay.", r["why"])
	}
	return fmt.Sprintf("private hardware report %s: %s; next round in %d min", r.Outcome(), r["why"],
		max(1, int(math.RoundToEven(next.Seconds()/60))))
}

type Sender struct {
	Asked, Keydir, Status string
	Env                   map[string]string
	Deps                  Deps
	Log                   func(string)
	failures              int
	registryUnavailable   bool
}

// First is the wait before the first round, after the capacity report's first round.
func (s *Sender) First() time.Duration { return FirstDelay }

// Round makes one round; a round that panics is a round that sent nothing.
func (s *Sender) Round() (Result, time.Duration) {
	var res Result
	func() {
		defer func() {
			if p := recover(); p != nil {
				res = Result{
					"identity": s.Asked, "at": s.Deps.Now().Unix(), "outcome": Error,
					"why": wire.Clip(fmt.Sprintf("the round raised %v", p), 200),
				}
			}
		}()
		res = OneRound(s.Asked, s.Keydir, s.Env, s.Deps)
	}()
	if res.Outcome() == Sent {
		s.failures = 0
	} else {
		s.failures++
	}
	delay := NextDelay(res.Outcome(), s.failures)
	if s.Status != "" {
		WriteStatus(s.Status, res)
	}
	unavailable := res.Outcome() == Unconfigured || res["http_code"] == http.StatusNotFound
	if s.Log != nil && (!unavailable || !s.registryUnavailable) {
		s.Log(LineOf(res, delay))
	}
	s.registryUnavailable = unavailable
	return res, delay
}
