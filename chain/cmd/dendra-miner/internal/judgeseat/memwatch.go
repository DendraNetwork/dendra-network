package judgeseat

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
)

const (
	PeriodDefault            = 5.0  // PERIOD_S_DEFAULT: half the 10 s window of the kernel's avg10
	PeriodMin                = 2.0  // PERIOD_S_MIN: the kernel recomputes its pressure averages every 2 s
	PSISomeDefault           = 10.0 // PSI_SOME_PCT_DEFAULT: chosen, to be calibrated by the engine bench
	ResidentKeepaliveDefault = "1h" // RESIDENT_KEEPALIVE_DEFAULT: the hour the kit keeps a model loaded

	JudgeContextTokens = 4096 // Match the context set by the judge service.
	kvBytesPerElement  = 2    // The engine uses f16 for its cache.
	ModeResident       = "resident"
	ModeOnDemand       = "on-demand"
	// StageSettings marks an abstention caused by invalid memory settings.
	StageSettings = "memory-settings"
)

var hostKinds = []string{"desktop", "server", "wsl"}

// Each row gives file MiB, blocks, KV heads, key and value widths, context, then loaded MiB for one and two slots.
var declaredJudgeModels = map[string][8]int64{
	"qwen3:30b-a3b-instruct-2507-q4_K_M": {17697, 48, 4, 128, 128, 4096, 18167, 18644},
}

func lowerBound(src string) bool { return src == "file" || src == "limit-reached" }
func measured(src string) bool   { return src == "engine-ps" || src == "load-delta" }

// ParseDuration accepts seconds or a duration string. Negative values keep the model loaded.
func ParseDuration(text string) (float64, bool) {
	s := strings.ToLower(strings.TrimSpace(text))
	seconds, ok := decimal(s)
	if !ok {
		if strings.Trim(s, "+-0123456789.hms") != "" {
			return 0, false
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return 0, false
		}
		seconds = d.Seconds()
	}
	if seconds < 0 {
		return math.Inf(1), true
	}
	return seconds, true
}

// Settings and pressure readings use finite decimal numbers.
func decimal(s string) (float64, bool) {
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil && !strings.ContainsAny(s, "xX_") && !math.IsNaN(v) && !math.IsInf(v, 0)
}

// Settings holds the judge's memory settings for one run.
type Settings struct {
	PeriodS, PSISomePct, PromoteAfterS float64
	HeadroomMB                         int64
	MemLimitMB                         *int64
	ResidentKeepalive                  string
	OndemandKeepalive                  string
	Ceiling, HostKind                  string // Empty when unset.
}

// ollamaTimeout uses 600 seconds when unset.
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

// ReadSettings reports each invalid memory setting.
func ReadSettings(getenv func(string) string) (Settings, error) {
	var errs []string
	number := func(name string, fallback, low, high float64) float64 {
		raw := strings.TrimSpace(getenv(name))
		if raw == "" {
			return fallback
		}
		v, ok := decimal(raw)
		if !ok || v < low || v > high {
			errs = append(errs, fmt.Sprintf("invalid %s=%q", name, raw))
		}
		return v
	}
	period := number("DENDRA_MEMWATCH_PERIOD_S", PeriodDefault, PeriodMin, math.MaxFloat64)
	psi := number("DENDRA_MEMWATCH_PSI_SOME_PCT", PSISomeDefault, math.SmallestNonzeroFloat64, 100)
	promote := number("DENDRA_MEMWATCH_PROMOTE_AFTER_S", 0, math.SmallestNonzeroFloat64, math.MaxFloat64)
	var headroom int64
	if raw := strings.TrimSpace(getenv("DENDRA_JUDGE_HEADROOM_MB")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			errs = append(errs, fmt.Sprintf("invalid DENDRA_JUDGE_HEADROOM_MB=%q", raw))
		}
		headroom = n
	}
	limit, err := judgerole.ContainerLimitMB(getenv)
	if err != nil {
		errs = append(errs, err.Error())
	}
	resident := strings.TrimSpace(getenv("DENDRA_JUDGE_KEEPALIVE"))
	if resident == "" {
		resident = ResidentKeepaliveDefault
	}
	if _, ok := ParseDuration(resident); !ok {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_KEEPALIVE=%q is not a duration", resident))
	}
	demand := strings.TrimSpace(getenv("DENDRA_JUDGE_ONDEMAND_KEEPALIVE"))
	if demand == "" {
		// The longest gap between two calls of one audit is a reference generation, bounded by this value.
		demand = fmt.Sprintf("%ds", ollamaTimeout(getenv))
	}
	if od, ok := ParseDuration(demand); !ok || od <= 0 || math.IsInf(od, 0) {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_ONDEMAND_KEEPALIVE=%q is not a positive, finite duration", demand))
	}
	ceiling := strings.TrimSpace(getenv("DENDRA_JUDGE_MODE"))
	if ceiling != "" && ceiling != ModeResident && ceiling != ModeOnDemand {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_MODE=%q is neither resident nor on-demand", ceiling))
	}
	host := strings.TrimSpace(getenv("DENDRA_JUDGE_HOST_KIND"))
	if host != "" && host != "desktop" && host != "server" && host != "wsl" {
		errs = append(errs, fmt.Sprintf("DENDRA_JUDGE_HOST_KIND=%q is not one of %s", host, strings.Join(hostKinds, ", ")))
	}
	if len(errs) > 0 {
		return Settings{}, errors.New(strings.Join(errs, "; "))
	}
	if promote == 0 {
		// The resident keep_alive: the horizon the kit already keeps a model loaded for.
		p, _ := ParseDuration(resident)
		if p == 0 || math.IsInf(p, 0) {
			p, _ = ParseDuration(ResidentKeepaliveDefault)
		}
		promote = p
	}
	return Settings{PeriodS: period, PSISomePct: psi, PromoteAfterS: promote, HeadroomMB: headroom,
		ResidentKeepalive: resident, OndemandKeepalive: demand, Ceiling: ceiling, HostKind: host, MemLimitMB: limit}, nil
}

// defaultSettings is the configuration the Watcher runs on when the settings are written wrong.
func defaultSettings(getenv func(string) string) Settings {
	p, _ := ParseDuration(ResidentKeepaliveDefault)
	return Settings{PeriodS: PeriodDefault, PSISomePct: PSISomeDefault, PromoteAfterS: p,
		ResidentKeepalive: ResidentKeepaliveDefault, OndemandKeepalive: fmt.Sprintf("%ds", ollamaTimeout(getenv))}
}

// Readings is one reading of the machine; nil is "not read", never 0.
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

// ReadReadings samples the machine under root at now.
func ReadReadings(root string, now float64) Readings {
	r := Readings{At: int64(now)}
	mi := map[string]int64{}
	if text, ok := readText(root, "proc/meminfo"); ok {
		for line := range strings.Lines(text) {
			key, rest, sep := strings.Cut(line, ":")
			parts := strings.Fields(rest)
			if !sep || len(parts) == 0 {
				continue
			}
			v, err := strconv.ParseInt(parts[0], 10, 64)
			if err != nil || v < 0 {
				continue
			}
			if len(parts) > 1 && parts[1] == "kB" {
				mi[strings.TrimSpace(key)] = v / 1024
			} else {
				mi[strings.TrimSpace(key)] = v / (1024 * 1024)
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
		for line := range strings.Lines(text) {
			parts := strings.Fields(line)
			if len(parts) == 2 && (parts[0] == "pswpout" || parts[0] == "pswpin") {
				if v, err := strconv.ParseInt(parts[1], 10, 64); err == nil && v >= 0 {
					vm[parts[0]] = v
				}
			}
		}
	}
	r.Pswpout = get(vm, "pswpout")
	ps := map[string]float64{}
	if text, ok := readText(root, "proc/pressure/memory"); ok {
		for line := range strings.Lines(text) {
			parts := strings.Fields(line)
			if len(parts) == 0 || (parts[0] != "some" && parts[0] != "full") {
				continue
			}
			for _, p := range parts[1:] {
				k, v, _ := strings.Cut(p, "=")
				if k != "avg10" && k != "avg300" {
					continue
				}
				// Discard non-finite averages because JSON cannot encode them.
				if f, ok := decimal(v); ok && f >= 0 && f <= 100 {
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

// KVCacheMB is block_count x head_count_kv x (key_length + value_length) x context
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

// wholeOf returns a JSON integer above zero (not a float, not a boolean).
func wholeOf(v any) (int64, bool) {
	n, ok := intOf(v)
	return n, ok && n > 0
}

// intOf accepts a JSON integer without a fraction or exponent and rejects booleans.
func intOf(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

// DeclaredFootprint includes both the model file and its context cache.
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

// contextTokens returns nil when written but not a positive count.
func contextTokens(getenv func(string) string) *int64 {
	return positiveOr(getenv("OLLAMA_CONTEXT_LENGTH"), JudgeContextTokens)
}

// numParallel is DENDRA_JUDGE_NUM_PARALLEL, or one engine slot when unset.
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

// RetryDelay is base seconds, doubling at each attempt, capped; the exponent is
// bounded before the power.
func RetryDelay(attempt int64, base, ceiling float64) float64 {
	exp := min(20, max(0, attempt-1))
	return math.Min(ceiling, base*math.Pow(2, float64(exp)))
}

// Gate requires all readings before allowing a load. A lower bound on memory use can rule out
// a load but cannot establish that the model fits.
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
		return "closed", fmt.Sprintf("tasks are stalled on memory (full avg10 %.6g)", *r.PSIFull10)
	}
	atLeast := ""
	if lowerBound(source) {
		atLeast = "at least "
	}
	if limit != nil && *footprint > *limit {
		return "closed", fmt.Sprintf("the model (%s%d MiB) exceeds the judge container's limit (%d MiB)", atLeast, *footprint, *limit)
	}
	room := *r.MemAvailable - *wRef
	if headroom > math.MaxInt64-*footprint {
		return "closed", "memory requirement exceeds the supported range"
	}
	need := *footprint + headroom
	if room < need {
		return "closed", fmt.Sprintf("%d MiB free beside the warm cache (%d available - %d cache), the model needs %s%d MiB", room, *r.MemAvailable, *wRef, atLeast, need)
	}
	if lowerBound(source) {
		return "closed", fmt.Sprintf("the model's footprint is known only as a lower bound (its file, %d MiB): the engine gave no context-cache size for it (/api/show model_info), no figure is declared for it, and a load is never let through on a lower bound", *footprint)
	}
	return "open", fmt.Sprintf("%d MiB free beside the warm cache, the model needs %d MiB", room, need)
}

// UnloadReasons checks measured signals from one period. A stall affecting every task does not qualify.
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
		out = append(out, fmt.Sprintf("memory pressure (some avg10 %.6g >= %.6g)", *r.PSISome10, psiPct))
	}
	if r.MemAvailable != nil && wRef != nil && *r.MemAvailable < *wRef {
		out = append(out, fmt.Sprintf("the warm file cache is being taken (%d MiB available < %d MiB cache)", *r.MemAvailable, *wRef))
	}
	return out
}
