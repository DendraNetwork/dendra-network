// Package hwsend is this identity's private hardware report (G67), signed and sent once an hour. It is the port
// of hw_sender.py: that file, hw_reader.py and modea/engine_speed.py, whose functions the comments of this package
// name, are the private reference it was written against and are not part of the public repository.
//
// A round reads the detail `dendra-miner probe --hw` wrote (internal/hw.Write, hw-detail.json), the models
// the engines hold on the card (`/api/ps`) with their speed, the chain's network and height, signs the body
// under the kind hw-detail/<network> at that height, and posts it to the registry the network file names
// (hw_report_url, ReportURLOf). Nothing is sent until the registry answers its own health marker (HealthOf), and
// nothing is asked of a machine whose network file names no registry.
//
// The hardware guard of G67: what reads the cards holds no key and no network, and this package, which
// holds both, reads no card. It does not import internal/hw: the only thing it reads of the reader is the
// file the reader wrote (hwsend_test.go::TestHardwareGuard).
//
// The capacity and hardware senders run independently.
package hwsend

import (
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The constants of hw_sender.py.
const (
	KindPrefix        = "hw-detail/"
	Schema            = 1
	DetailName        = "hw-detail.json" // hw_reader.py::DETAIL_NAME, internal/hw.DetailName (not imported: G67)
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

// ReportURLEnv carries the registry's address from the kit's signed network file (hw_report_url, R194) to this
// package: config.NetworkEnv sets it for a verb a host reader execs, run from the network it loads.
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

// HealthOf is the health marker of the registry at report (hw_sender.py::HEALTH_URL, the report's address and
// /health).
func HealthOf(report string) string { return report + "/health" }

// HostKeys and CardKeys are the fields of the detail the report carries (hw_sender.py::HOST_KEYS, CARD_KEYS).
var (
	HostKeys = []string{"cpu_model", "cores_total", "cores_allocated", "ram_total_mb", "ram_allocated_mb", "ram_used_mb",
		"cpu_used_pct", "disk_free_mb", "kind", "host_kind"}
	CardKeys = []string{"fingerprint", "name", "pci_device_id", "pci_subsystem_id", "vbios", "driver", "driver_model",
		"memory_total_mb", "memory_used_mb", "power_limit_w", "power_enforced_w", "power_default_w", "power_max_w",
		"clock_max_graphics_mhz", "clock_max_memory_mhz", "pcie_gen_current", "pcie_gen_max", "pcie_width_current",
		"pcie_width_max"}
)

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

// Deps is what a round reaches outside this process (hw_sender.py::Deps).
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

// Result is the outcome of one round, the fields hw_sender.py::one_round writes.
type Result map[string]any

// Outcome is the round's outcome word.
func (r Result) Outcome() string { s, _ := r["outcome"].(string); return s }

// NextDelay is hw_sender.py::next_delay: an hour once sent, and while no registry answers; otherwise sooner,
// growing.
func NextDelay(outcome string, failures int) time.Duration {
	if outcome == Sent || outcome == NoRegistry {
		return Period
	}
	n := min(max(1, failures)-1, 16)
	return min(RetryMax, RetryFirst*time.Duration(1<<n))
}

// legacyIdentity is the pre-rename name of the resolved identity file (modea/keyring.py::RESOLVED_IDENTITY_BEFORE_2026_10_10).
const legacyIdentity = "\x69\x64\x65\x6e\x74\x69\x74\x65\x2d\x72\x65\x73\x6f\x6c\x75\x65"

// Identity is hw_sender.py::identity: the dm1 identity the daemon resolved (modea/keyring.py::resolved_identity_file),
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
	v := strings.Join(strings.FieldsFunc(string(b), pySpace), "")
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
	Machine                string
	Host                   *Object
	CardsState             string
	CardsReason            string
	Cards                  []any
}

// fresh says whether 0 <= now - at <= age, now being time.time() and at an integer, as Python compares them.
func fresh(at *big.Int, now time.Time, age float64) bool {
	f, _ := new(big.Float).SetInt(at).Float64()
	d := float64(now.UnixNano())/1e9 - f
	return d >= 0 && d <= age
}

func intValue(v any) (*big.Int, bool) {
	n, ok := v.(*big.Int)
	return n, ok
}

// readJSON is open(path, encoding="utf-8") then json.load: nil when the file is absent, unreadable, not
// UTF-8 or not JSON.
func readJSON(path string) any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	v, err := Loads(string(b))
	if err != nil {
		return nil
	}
	return v
}

// ReadDetail is hw_sender.py::read_detail: cards and host are not read when the file is absent or old.
func ReadDetail(dir string, now time.Time) Detail {
	unread := Detail{Host: &Object{}, CardsState: "not_read", Cards: []any{}, memory: readMemory(filepath.Join(dir, "memory"), now)}
	doc, isObject := readJSON(filepath.Join(dir, DetailName)).(*Object)
	if !isObject {
		unread.CardsReason = "no_reader"
		return unread
	}
	if at, isInt := intValue(doc.Get("at")); !isInt || !fresh(at, now, DetailMaxAge) {
		unread.CardsReason = "stale"
		return unread
	}
	host, _ := doc.Get("host").(*Object)
	cards, _ := doc.Get("cards").([]any)
	d := Detail{memory: unread.memory, Host: &Object{}, CardsState: "not_read", Cards: []any{}}
	for _, k := range HostKeys {
		d.Host.set(k, host.Get(k))
	}
	if s, _ := doc.Get("cards_state").(string); s == "read" || s == "not_read" {
		d.CardsState = s
	}
	if m, isText := doc.Get("machine").(string); isText {
		d.Machine = m
	}
	if d.CardsState == "not_read" {
		if r := doc.Get("cards_reason"); truthy(r) {
			d.CardsReason = PyStr(r)
		}
		return d
	}
	for _, c := range cards {
		card, isCard := c.(*Object)
		if !isCard {
			continue
		}
		kept := &Object{}
		for _, k := range CardKeys {
			kept.set(k, card.Get(k))
		}
		d.Cards = append(d.Cards, kept)
	}
	return d
}

// ModelName is hw_sender.py::model_name: a model's name without the registry host it was pulled from.
func ModelName(name string) string {
	first, rest, sep := strings.Cut(name, "/")
	if sep && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost") {
		return rest
	}
	return name
}

const mib = 1048576

func megabytes(v any) any {
	n, isInt := intValue(v)
	if !isInt || n.Sign() < 0 {
		return nil
	}
	return new(big.Int).Quo(n, big.NewInt(mib))
}

// EngineModels is hw_sender.py::engine_models: what the engines this miner talks to hold, from their
// `/api/ps`, the card's engine first, then the judge's; eight at most.
func EngineModels(env map[string]string, get func(string, time.Duration) (int, string, int), speeds map[string]float64) []any {
	var ends []string
	first := env["OLLAMA_ENDPOINT"]
	if first == "" {
		first = "http://ollama:11434"
	}
	for _, v := range []string{first, env["DENDRA_JUDGE_ENDPOINT"]} {
		v = strings.TrimRight(pyStrip(v), "/")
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
		var doc *Object
		if code == 200 {
			v, _ := Loads(body)
			doc, _ = v.(*Object)
		}
		models, _ := doc.Get("models").([]any)
		for _, m := range models {
			model, isModel := m.(*Object)
			if !isModel {
				continue
			}
			name, isText := model.Get("name").(string)
			if !isText {
				continue
			}
			var wps any
			if s, ok := speeds[name]; ok {
				wps = s
			}
			out = append(out, NewObject("name", ModelName(name), "size_mb", megabytes(model.Get("size")),
				"size_vram_mb", megabytes(model.Get("size_vram")), "words_per_s", wps))
		}
	}
	if len(out) > MaxModels {
		out = out[:MaxModels]
	}
	return out
}

var (
	networkPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	heightPattern  = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// firstTruthy is `a or b or {}` over decoded values.
func firstTruthy(vs ...any) any {
	for _, v := range vs {
		if truthy(v) {
			return v
		}
	}
	return &Object{}
}

// ChainStatus is hw_sender.py::chain_status over the answer of `dendrad status`: the network, the height and
// whether the node is catching up (true only for a JSON true); ok false when they are not read.
func ChainStatus(a Answer) (network string, height *big.Int, catching bool, ok bool) {
	if !a.Ran || a.Code != 0 {
		return "", nil, false, false
	}
	var doc any
	parsed := false
	for _, text := range []string{a.Out, a.Err} {
		if v, err := Loads(text); err == nil {
			doc, parsed = v, true
			break
		}
	}
	d, isObject := doc.(*Object)
	if !parsed || !isObject {
		return "", nil, false, false
	}
	info, _ := firstTruthy(d.Get("node_info"), d.Get("NodeInfo")).(*Object)
	sync, _ := firstTruthy(d.Get("sync_info"), d.Get("SyncInfo")).(*Object)
	network, _ = info.Get("network").(string)
	if !networkPattern.MatchString(network) {
		return "", nil, false, false
	}
	var text string
	switch h := sync.Get("latest_block_height").(type) {
	case *big.Int:
		text = h.String()
	case string:
		text = h
	default:
		return "", nil, false, false
	}
	if !heightPattern.MatchString(text) {
		return "", nil, false, false
	}
	height, _ = new(big.Int).SetString(text, 10)
	if height.Sign() <= 0 {
		return "", nil, false, false
	}
	catching, _ = sync.Get("catching_up").(bool)
	return network, height, catching, true
}

// BuildBody is hw_sender.py::build_body: the exact bytes signed and sent, the fields the registry names and no
// other, the last cards dropped until it fits MaxBody; and how many cards it carries.
func BuildBody(d Detail, models []any, latency any, kit *uint64) ([]byte, int) {
	var kitValue any
	if kit != nil {
		kitValue = *kit
	}
	cards := append([]any{}, d.Cards...)
	tests := d.memory.rows(cards, kit, d.CardsState == "read")
	encode := func() []byte {
		doc := NewObject("schema", Schema, "kit_version", kitValue, "machine", d.Machine, "host", d.Host,
			"cards_state", d.CardsState, "cards_reason", d.CardsReason, "cards", cards,
			"engine", NewObject("models", models), "network", NewObject("latency_ms", latency), "memtest", tests)
		if d.WorkVerdict != "" {
			doc.set("work_model", d.WorkModel)
			doc.set("work_model_verdict", d.WorkVerdict)
		}
		if d.NodeEnabled != nil {
			doc.set("node_enabled", *d.NodeEnabled)
		}
		return []byte(Dumps(doc, ",", ":"))
	}
	body := encode()
	for len(body) > MaxBody && len(cards) > 0 {
		cards = cards[:len(cards)-1]
		if d.CardsState == "read" {
			tests = d.memory.rows(cards, kit, true)
		}
		body = encode()
	}
	for len(body) > MaxBody && len(tests) > 0 {
		tests = tests[:len(tests)-1]
		body = encode()
	}
	return body, len(cards)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// pyCode is the code as Python formats it: None when nothing answered.
func pyCode(code int) string {
	if code == 0 {
		return "None"
	}
	return fmt.Sprint(code)
}

// healthMark says whether the answer is exactly {"service": "dendra-hwreg", "status": "ok"} (hw_sender.py::HEALTH_MARK).
func healthMark(code int, text string) bool {
	if code != 200 {
		return false
	}
	v, err := Loads(text)
	o, isObject := v.(*Object)
	if err != nil || !isObject || o.Len() != 2 {
		return false
	}
	service, _ := o.Get("service").(string)
	status, _ := o.Get("status").(string)
	return o.Has("service") && o.Has("status") && service == "dendra-hwreg" && status == "ok"
}

// OneRound is hw_sender.py::one_round. Nothing is signed before the registry answers, the identity is resolved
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
		return done(NoRegistry, fmt.Sprintf("%s does not answer as the hardware registry (HTTP %s): nothing is sent", HealthOf(report), pyCode(code)))
	}
	if !strings.HasPrefix(ident, "dm1") {
		return done(NoKey, "the daemon has not resolved this identity yet: nothing is signed")
	}
	node := pyStrip(env["DENDRA_NODE"])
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
	}
	speeds := d.Speeds()
	if speeds.Why != "" {
		out["engine_speed"] = speeds.Why
	}
	body, cards := BuildBody(detail, EngineModels(env, d.Get, speeds.Values), latency, d.Kit())
	if !height.IsUint64() {
		// relay_canon.py::canonical_message refuses a height out of U64 range, after the account is read.
		return done(Unsigned, "signing returned nothing (the height is beyond 64 bits): nothing is sent")
	}
	headers, err := d.Sign(body, ident, KindPrefix+network, height.Uint64(), node)
	if err != nil {
		return done(Unsigned, fmt.Sprintf("signing returned nothing (%s): nothing is sent", clip(err.Error(), 160)))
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

// WriteStatus is hw_sender.py::write_status: the outcome only, never a fingerprint, a key or an area, written
// as json.dump writes it; a file that cannot be written is skipped.
func WriteStatus(path string, r Result) {
	doc := &Object{}
	for _, k := range []string{"identity", "at", "outcome", "why", "cards", "http_code"} {
		doc.set(k, r[k])
	}
	_ = wire.PrivateWrite(path, []byte(Dumps(doc, ", ", ": ")))
}

// LineOf formats the log line of one round.
func LineOf(r Result, next time.Duration) string {
	if r["http_code"] == http.StatusNotFound {
		return fmt.Sprintf("Private hardware report paused: %s. The hardware report is informational and does not affect mainnet pay.", r["why"])
	}
	return fmt.Sprintf("private hardware report %s: %s; next round in %d min", r.Outcome(), r["why"],
		max(1, int(math.RoundToEven(next.Seconds()/60))))
}

// Sender is hw_sender.py::run_forever: a round after FirstDelay, then after NextDelay. Round makes one round,
// writes the status file and the line, and returns the result and the next wait.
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
				res = Result{"identity": s.Asked, "at": s.Deps.Now().Unix(), "outcome": Error, "why": clip(fmt.Sprintf("the round raised %v", p), 200)}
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
