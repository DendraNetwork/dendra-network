package judgeseat

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// The parameters of modea/memwatch.py, each with the reason written there.
const (
	PeriodDefault            = 5.0  // PERIOD_S_DEFAULT: half the 10 s window of the kernel's avg10
	PeriodMin                = 2.0  // PERIOD_S_MIN: the kernel recomputes its pressure averages every 2 s
	PSISomeDefault           = 10.0 // PSI_SOME_PCT_DEFAULT: chosen, to be calibrated by the engine bench
	ResidentKeepaliveDefault = "1h" // RESIDENT_KEEPALIVE_DEFAULT: the hour the kit keeps a model loaded
	StalePeriods             = 3    // STALE_PERIODS: a decision older than this many periods is not current
	JudgeContextTokens       = 4096 // JUDGE_CONTEXT_TOKENS: OLLAMA_CONTEXT_LENGTH of the ollama-cpu service
	kvBytesPerElement        = 2    // KV_BYTES_PER_ELEMENT: the engine keeps its cache in f16
	ModeResident             = "resident"
	ModeOnDemand             = "on-demand"
	// StageSettings is memwatch.py::STAGE_SETTINGS, the juror's abstention stage for settings written wrong.
	StageSettings = "memory-settings"
)

var hostKinds = []string{"desktop", "server", "wsl"}

// declaredJudgeModels is memwatch.py::DECLARED_JUDGE_MODELS: the judge model the kit pins, as the engine
// bench measured it (file MiB, block_count, head_count_kv, key_length, value_length, context, and the size
// the engine gave the loaded model with one slot, then two).
var declaredJudgeModels = map[string][8]int64{
	"qwen3:30b-a3b-instruct-2507-q4_K_M": {17697, 48, 4, 128, 128, 4096, 18167, 18644},
}

func lowerBound(src string) bool { return src == "file" || src == "limit-reached" }
func measured(src string) bool   { return src == "engine-ps" || src == "load-delta" }

// ParseDuration is memwatch.py::parse_duration_s: a keep_alive as the engine reads it, in seconds, or false.
// A plain number is seconds; otherwise numbers with units (h, m, s, ms). A negative value keeps the model
// without limit and reads as infinity.
func ParseDuration(text string) (float64, bool) {
	t := strings.ToLower(strings.TrimSpace(text))
	if t == "" {
		return 0, false
	}
	sign := 1.0
	if t[0] == '+' || t[0] == '-' {
		if t[0] == '-' {
			sign = -1
		}
		t = t[1:]
	}
	var total float64
	if v, ok := pyFloat(t); ok {
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return 0, false
		}
		total = v
	} else {
		if t == "" {
			return 0, false
		}
		units := map[string]float64{"h": 3600, "m": 60, "s": 1, "ms": 0.001}
		r := []rune(t)
		for i := 0; i < len(r); {
			j := i
			for j < len(r) && (unicode.IsDigit(r[j]) || r[j] == '.') {
				j++
			}
			if j == i {
				return 0, false
			}
			k := j
			for k < len(r) && unicode.IsLetter(r[k]) {
				k++
			}
			unit, ok := units[string(r[j:k])]
			if !ok {
				return 0, false
			}
			n, nok := pyFloat(string(r[i:j]))
			if !nok {
				return 0, false
			}
			total += n * unit
			i = k
		}
	}
	total *= sign
	if total < 0 {
		return math.Inf(1), true
	}
	return total, true
}

// pyFloat is Python's float() on a stripped string: decimal and exponent forms, inf and nan; no hexadecimal.
func pyFloat(s string) (float64, bool) {
	if s == "" || strings.ContainsAny(s, "xXpP_") {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		var ne *strconv.NumError
		if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
			return v, true
		}
		return 0, false
	}
	return v, true
}

// Settings are memwatch.py::settings: every memory setting of the judge, read once.
type Settings struct {
	PeriodS, PSISomePct, PromoteAfterS float64
	HeadroomMB                         int64
	MemLimitMB                         *int64
	ResidentKeepalive                  string
	OndemandKeepalive                  string
	Ceiling, HostKind                  string // "" is None
}

// ollamaTimeout is modea/inference.py::ollama_timeout_s (600 s unset).
func ollamaTimeout(getenv func(string) string) int64 {
	raw := strings.TrimSpace(getenv("OLLAMA_TIMEOUT"))
	if raw == "" {
		return 600
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 600
	}
	return n
}

// ReadSettings is memwatch.py::settings: an error names each value written wrong, in the reference's words.
func ReadSettings(getenv func(string) string) (Settings, error) {
	var errs []string
	// lo and hi are printed as the reference writes them: PERIOD_S_MIN is 2.0, the other bounds integers.
	num := func(name string, integer bool, lo float64, shown string, loOpen bool, hi float64) (float64, bool) {
		raw := strings.TrimSpace(getenv(name))
		if raw == "" {
			return 0, false
		}
		var v float64
		if integer {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s=%s is not a number", name, pyStr(raw)))
				return 0, false
			}
			v = float64(n)
		} else {
			f, ok := pyFloat(raw)
			if !ok {
				errs = append(errs, fmt.Sprintf("%s=%s is not a number", name, pyStr(raw)))
				return 0, false
			}
			if math.IsInf(f, 0) || math.IsNaN(f) {
				errs = append(errs, fmt.Sprintf("%s=%s is not a finite number", name, pyStr(raw)))
				return 0, false
			}
			v = f
		}
		if (loOpen && v <= lo) || (!loOpen && v < lo) {
			at := ""
			if loOpen {
				at = "or at "
			}
			errs = append(errs, fmt.Sprintf("%s=%s is below %s%s", name, pyStr(raw), at, shown))
			return 0, false
		}
		if !math.IsNaN(hi) && v > hi {
			errs = append(errs, fmt.Sprintf("%s=%s is above %s", name, pyStr(raw), strconv.FormatFloat(hi, 'f', -1, 64)))
			return 0, false
		}
		return v, true
	}
	none := math.NaN()
	period, hasPeriod := num("DENDRA_MEMWATCH_PERIOD_S", false, PeriodMin, "2.0", false, none)
	psi, hasPSI := num("DENDRA_MEMWATCH_PSI_SOME_PCT", false, 0, "0", true, 100)
	promote, hasPromote := num("DENDRA_MEMWATCH_PROMOTE_AFTER_S", false, 0, "0", true, none)
	headroom, _ := num("DENDRA_JUDGE_HEADROOM_MB", true, 0, "0", false, none)
	limit, hasLimit := num("DENDRA_JUDGE_MEM_LIMIT_MB", true, 0, "0", true, none)
	resident := strings.TrimSpace(getenv("DENDRA_JUDGE_KEEPALIVE"))
	if resident == "" {
		resident = ResidentKeepaliveDefault
	}
	if _, ok := ParseDuration(resident); !ok {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_KEEPALIVE=%s is not a duration", pyStr(resident)))
	}
	demand := strings.TrimSpace(getenv("DENDRA_JUDGE_ONDEMAND_KEEPALIVE"))
	if demand == "" {
		// The longest gap between two calls of one audit is a reference generation, bounded by this value.
		demand = fmt.Sprintf("%ds", ollamaTimeout(getenv))
	}
	if od, ok := ParseDuration(demand); !ok || od <= 0 || math.IsInf(od, 0) {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_ONDEMAND_KEEPALIVE=%s is not a positive, finite duration", pyStr(demand)))
	}
	ceiling := strings.TrimSpace(getenv("DENDRA_JUDGE_MODE"))
	if ceiling != "" && ceiling != ModeResident && ceiling != ModeOnDemand {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_MODE=%s is neither resident nor on-demand", pyStr(ceiling)))
	}
	host := strings.TrimSpace(getenv("DENDRA_JUDGE_HOST_KIND"))
	if host != "" && host != "desktop" && host != "server" && host != "wsl" {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_HOST_KIND=%s is not one of %s", pyStr(host), strings.Join(hostKinds, ", ")))
	}
	if len(errs) > 0 {
		return Settings{}, errors.New(strings.Join(errs, "; "))
	}
	if !hasPromote {
		// The resident keep_alive: the horizon the kit already keeps a model loaded for.
		p, _ := ParseDuration(resident)
		if p == 0 || math.IsInf(p, 0) {
			p, _ = ParseDuration(ResidentKeepaliveDefault)
		}
		promote = p
	}
	s := Settings{PeriodS: PeriodDefault, PSISomePct: PSISomeDefault, PromoteAfterS: promote, HeadroomMB: int64(headroom),
		ResidentKeepalive: resident, OndemandKeepalive: demand, Ceiling: ceiling, HostKind: host}
	if hasPeriod {
		s.PeriodS = period
	}
	if hasPSI {
		s.PSISomePct = psi
	}
	if hasLimit {
		l := int64(limit)
		s.MemLimitMB = &l
	}
	return s, nil
}

// defaultSettings is the configuration the Watcher runs on when the settings are written wrong.
func defaultSettings(getenv func(string) string) Settings {
	p, _ := ParseDuration(ResidentKeepaliveDefault)
	return Settings{PeriodS: PeriodDefault, PSISomePct: PSISomeDefault, PromoteAfterS: p,
		ResidentKeepalive: ResidentKeepaliveDefault, OndemandKeepalive: fmt.Sprintf("%ds", ollamaTimeout(getenv))}
}

// Readings is one reading of the machine (memwatch.py::readings); nil is "not read", never 0.
type Readings struct {
	At                                                                        int64
	MemTotal, MemAvailable, MemFree, ActiveFile, SwapTotal, SwapUsed, Pswpout *int64
	PSISome10, PSIFull10, PSISome300                                          *float64
}

func readText(root, rel string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		return "", false
	}
	return strings.ToValidUTF8(string(b), "�"), true
}

func pyFloorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func pyIntText(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// ReadReadings is memwatch.py::readings on the tree under root, at now.
func ReadReadings(root string, now float64) Readings {
	r := Readings{At: int64(now)}
	mi := map[string]int64{}
	if text, ok := readText(root, "proc/meminfo"); ok {
		for _, line := range splitLines(text) {
			key, rest, sep := strings.Cut(line, ":")
			parts := strings.Fields(rest)
			if !sep || len(parts) == 0 {
				continue
			}
			v, ok := pyIntText(parts[0])
			if !ok {
				continue
			}
			if len(parts) > 1 && parts[1] == "kB" {
				mi[strings.TrimSpace(key)] = pyFloorDiv(v, 1024)
			} else {
				mi[strings.TrimSpace(key)] = pyFloorDiv(v, 1024*1024)
			}
		}
	}
	get := func(m map[string]int64, k string) *int64 {
		if v, ok := m[k]; ok {
			return &v
		}
		return nil
	}
	r.MemTotal, r.MemAvailable, r.MemFree = get(mi, "MemTotal"), get(mi, "MemAvailable"), get(mi, "MemFree")
	r.ActiveFile, r.SwapTotal = get(mi, "Active(file)"), get(mi, "SwapTotal")
	if free := get(mi, "SwapFree"); r.SwapTotal != nil && free != nil {
		used := *r.SwapTotal - *free
		r.SwapUsed = &used
	}
	vm := map[string]int64{}
	if text, ok := readText(root, "proc/vmstat"); ok {
		for _, line := range splitLines(text) {
			parts := strings.Fields(line)
			if len(parts) == 2 && (parts[0] == "pswpout" || parts[0] == "pswpin") {
				if v, ok := pyIntText(parts[1]); ok {
					vm[parts[0]] = v
				}
			}
		}
	}
	r.Pswpout = get(vm, "pswpout")
	ps := map[string]float64{}
	if text, ok := readText(root, "proc/pressure/memory"); ok {
		for _, line := range splitLines(text) {
			parts := strings.Fields(line)
			if len(parts) == 0 || (parts[0] != "some" && parts[0] != "full") {
				continue
			}
			for _, p := range parts[1:] {
				k, v, _ := strings.Cut(p, "=")
				if k != "avg10" && k != "avg300" {
					continue
				}
				// A non-finite average is not read (Python would keep it): JSON cannot carry it.
				if f, ok := pyFloat(v); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
					ps[parts[0]+"_"+k] = f
				}
			}
		}
	}
	getF := func(k string) *float64 {
		if v, ok := ps[k]; ok {
			return &v
		}
		return nil
	}
	r.PSISome10, r.PSIFull10, r.PSISome300 = getF("some_avg10"), getF("full_avg10"), getF("some_avg300")
	return r
}

// splitLines is Python's str.splitlines() for the line ends a /proc file can hold.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	out := strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' || r == '\v' || r == '\f' })
	return out
}

// KVCacheMB is memwatch.py::kv_cache_mb: block_count x head_count_kv x (key_length + value_length) x context
// x parallel requests x 2 bytes, in MiB rounded up; nil when a figure is not read (never taken as zero).
func KVCacheMB(info map[string]any, context, parallel *int64) *int64 {
	if info == nil || context == nil || parallel == nil || *context <= 0 || *parallel <= 0 {
		return nil
	}
	arch, _ := info["general.architecture"].(string)
	if arch == "" {
		return nil
	}
	blocks, bok := wholeOf(info[arch+".block_count"])
	k, kok := wholeOf(info[arch+".attention.key_length"])
	v, vok := wholeOf(info[arch+".attention.value_length"])
	if !bok || !kok || !vok {
		return nil
	}
	heads := new(big.Int)
	switch raw := info[arch+".attention.head_count_kv"].(type) {
	case []any:
		if int64(len(raw)) != blocks {
			return nil
		}
		for _, h := range raw {
			n, ok := wholeOf(h)
			if !ok {
				return nil
			}
			heads.Add(heads, big.NewInt(n))
		}
	default:
		n, ok := wholeOf(raw)
		if !ok {
			return nil
		}
		heads.Mul(big.NewInt(blocks), big.NewInt(n))
	}
	size := new(big.Int).Set(heads)
	for _, n := range []int64{k + v, *context, *parallel, kvBytesPerElement} {
		size.Mul(size, big.NewInt(n))
	}
	size.Add(size, big.NewInt((1<<20)-1))
	size.Rsh(size, 20)
	if !size.IsInt64() {
		return nil
	}
	out := size.Int64()
	return &out
}

// wholeOf is memwatch.py::_whole: a JSON integer above zero (not a float, not a boolean).
func wholeOf(v any) (int64, bool) {
	n, ok := intOf(v)
	return n, ok && n > 0
}

// intOf is a JSON integer, as Python's json reads one into an int: no fraction, no exponent, no boolean.
func intOf(v any) (int64, bool) {
	switch x := v.(type) {
	case interface{ String() string }:
		s := x.String()
		if strings.ContainsAny(s, ".eE") {
			return 0, false
		}
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

// DeclaredFootprint is memwatch.py::declared_footprint: the declared file plus the context cache its declared
// metadata gives; nil for a model without a line, an unknown context or slot count, or a file the engine
// lists at another size (the line then describes another file).
func DeclaredFootprint(model string, context, parallel, fileMB *int64) *int64 {
	if model == "" {
		return nil
	}
	row, ok := declaredJudgeModels[ModelRef(model)]
	if !ok {
		return nil
	}
	if fileMB != nil && *fileMB != row[0] {
		return nil
	}
	info := map[string]any{"general.architecture": "declared", "declared.block_count": row[1],
		"declared.attention.head_count_kv": row[2], "declared.attention.key_length": row[3],
		"declared.attention.value_length": row[4]}
	kv := KVCacheMB(info, context, parallel)
	if kv == nil {
		return nil
	}
	total := row[0] + *kv
	return &total
}

// contextTokens is memwatch.py::engine_context_tokens: nil when written but not a positive count.
func contextTokens(getenv func(string) string) *int64 {
	return positiveOr(getenv("OLLAMA_CONTEXT_LENGTH"), JudgeContextTokens)
}

// numParallel is memwatch.py::engine_num_parallel: DENDRA_JUDGE_NUM_PARALLEL, the engine's single slot unset.
func numParallel(getenv func(string) string) *int64 {
	return positiveOr(getenv("DENDRA_JUDGE_NUM_PARALLEL"), 1)
}

func positiveOr(raw string, fallback int64) *int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &fallback
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return &n
}

// RetryDelay is memwatch.py::retry_delay: base seconds, doubling at each attempt, capped; the exponent is
// bounded before the power.
func RetryDelay(attempt int64, base, ceiling float64) float64 {
	exp := min(20, max(0, attempt-1))
	return math.Min(ceiling, base*math.Pow(2, float64(exp)))
}

// Gate is memwatch.py::gate: may the judge model be loaded now? Every reading it needs must have been read;
// a footprint that is a lower bound can close the gate but never opens it.
func Gate(r Readings, footprint *int64, headroom int64, limit, wRef *int64, pausedUntil *float64, now float64, source string) (string, string) {
	if pausedUntil != nil && now < *pausedUntil {
		return "closed", fmt.Sprintf("paused after a memory shortage until %d (%d s)", int64(*pausedUntil), int64(*pausedUntil-now))
	}
	if r.MemAvailable == nil {
		return "closed", "MemAvailable not read"
	}
	if wRef == nil {
		return "closed", "the warm file cache (Active(file) without the judge model) not read yet"
	}
	if footprint == nil {
		return "closed", "the judge model's footprint is not known (the engine lists no size for it)"
	}
	if r.PSIFull10 != nil && *r.PSIFull10 > 0 {
		return "closed", fmt.Sprintf("tasks are stalled on memory (full avg10 %s)", pyG(*r.PSIFull10))
	}
	atLeast := ""
	if lowerBound(source) {
		atLeast = "at least "
	}
	if limit != nil && *footprint > *limit {
		return "closed", fmt.Sprintf("the model (%s%d MiB) exceeds the judge container's limit (%d MiB)", atLeast, *footprint, *limit)
	}
	room := *r.MemAvailable - *wRef
	need := *footprint + headroom
	if room < need {
		return "closed", fmt.Sprintf("%d MiB free beside the warm cache (%d available - %d cache), the model needs %s%d MiB", room, *r.MemAvailable, *wRef, atLeast, need)
	}
	if lowerBound(source) {
		return "closed", fmt.Sprintf("the model's footprint is known only as a lower bound (its file, %d MiB): the engine gave no context-cache size for it (/api/show model_info), no figure is declared for it, and a load is never let through on a lower bound", *footprint)
	}
	return "open", fmt.Sprintf("%d MiB free beside the warm cache, the model needs %d MiB", room, need)
}

// UnloadReasons is memwatch.py::unload_reasons: what says the model must leave now, on the readings of one
// period; each signal counts only when it was read. A stall of every task is not one of them.
func UnloadReasons(r Readings, swapOut, wRef, footprint *int64, psiPct float64, loaded bool, headroom int64) []string {
	var out []string
	var room *int64
	if r.MemAvailable != nil && wRef != nil {
		v := *r.MemAvailable - *wRef
		room = &v
	}
	swapped := swapOut != nil && *swapOut != 0
	switch {
	case swapped && room != nil && loaded:
		if *room < headroom {
			out = append(out, fmt.Sprintf("%d pages swapped out while %d MiB are free beside the warm cache with the model loaded (headroom %d MiB)", *swapOut, *room, headroom))
		}
	case swapped && room != nil && footprint != nil:
		if *room < *footprint {
			out = append(out, fmt.Sprintf("%d pages swapped out while %d MiB are free beside the warm cache", *swapOut, *room))
		}
	case swapped:
		// The room was never read without the model: a swap-out cannot be told from another container's,
		// and the model leaves, the side that keeps the machine responsive.
		out = append(out, fmt.Sprintf("%d pages swapped out, and the room beside the warm cache is not known", *swapOut))
	}
	if r.PSISome10 != nil && *r.PSISome10 >= psiPct {
		out = append(out, fmt.Sprintf("memory pressure (some avg10 %s >= %s)", pyG(*r.PSISome10), pyG(psiPct)))
	}
	if r.MemAvailable != nil && wRef != nil && *r.MemAvailable < *wRef {
		out = append(out, fmt.Sprintf("the warm file cache is being taken (%d MiB available < %d MiB cache)", *r.MemAvailable, *wRef))
	}
	return out
}
