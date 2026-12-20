package main

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
)

type judgeMemorySettings struct {
	resident, demand string
	period           float64
	headroom, limit  uint64
}

func judgeMemoryConfig() (judgeMemorySettings, error) {
	var c judgeMemorySettings
	for _, rule := range []struct {
		name    string
		lo, hi  float64
		integer bool
	}{
		{"DENDRA_MEMWATCH_PERIOD_S", 2, math.MaxFloat64, false},
		{"DENDRA_MEMWATCH_PSI_SOME_PCT", math.SmallestNonzeroFloat64, 100, false},
		{"DENDRA_MEMWATCH_PROMOTE_AFTER_S", math.SmallestNonzeroFloat64, math.MaxFloat64, false},
		{"DENDRA_JUDGE_HEADROOM_MB", 0, math.MaxFloat64, true},
		{"DENDRA_JUDGE_MEM_LIMIT_MB", 1, math.MaxFloat64, true},
	} {
		raw := strings.TrimSpace(os.Getenv(rule.name))
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || v < rule.lo || v > rule.hi {
			return c, judgeHold{"memory-settings", "invalid " + rule.name}
		}
		if rule.integer {
			n, err := strconv.ParseUint(strings.TrimPrefix(raw, "+"), 10, 64)
			if err != nil {
				return c, judgeHold{"memory-settings", "invalid " + rule.name}
			}
			if rule.lo == 0 {
				c.headroom = n
			} else {
				c.limit = n
			}
		}
	}
	c.period = judgeFloat("DENDRA_MEMWATCH_PERIOD_S", 5)
	c.resident = strings.TrimSpace(os.Getenv("DENDRA_JUDGE_KEEPALIVE"))
	if c.resident == "" {
		c.resident = "1h"
	}
	c.demand = strings.TrimSpace(os.Getenv("DENDRA_JUDGE_ONDEMAND_KEEPALIVE"))
	if c.demand == "" {
		c.demand = fmt.Sprintf("%gs", judgeReferenceTimeout().Seconds())
	}
	r, rok := judgeKeepDuration(c.resident)
	d, dok := judgeKeepDuration(c.demand)
	if !rok || !dok || d <= 0 || math.IsInf(d, 0) || math.IsNaN(r) {
		return c, judgeHold{"memory-settings", "invalid judge keep-alive duration"}
	}
	switch strings.TrimSpace(os.Getenv("DENDRA_JUDGE_MODE")) {
	case "", "resident", "on-demand":
	default:
		return c, judgeHold{"memory-settings", "invalid DENDRA_JUDGE_MODE"}
	}
	switch strings.TrimSpace(os.Getenv("DENDRA_JUDGE_HOST_KIND")) {
	case "", "desktop", "server", "wsl":
	default:
		return c, judgeHold{"memory-settings", "invalid DENDRA_JUDGE_HOST_KIND"}
	}
	return c, nil
}

func judgeKeepDuration(s string) (float64, bool) {
	s = strings.ToLower(s)
	if n, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
		return n, true
	}
	negative := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	if s == "" {
		return 0, false
	}
	total := 0.0
	for s != "" {
		i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
		if i <= 0 {
			return 0, false
		}
		n, err := strconv.ParseFloat(s[:i], 64)
		if err != nil {
			return 0, false
		}
		s = s[i:]
		switch {
		case strings.HasPrefix(s, "ms"):
			total += n / 1000
			s = s[2:]
		case strings.HasPrefix(s, "h"):
			total += n * 3600
			s = s[1:]
		case strings.HasPrefix(s, "m"):
			total += n * 60
			s = s[1:]
		case strings.HasPrefix(s, "s"):
			total += n
			s = s[1:]
		default:
			return 0, false
		}
	}
	if negative {
		total = -total
	}
	return total, true
}

// judgeMemoryChannel is the daemon's memory decision published in this process (judgeseat.Memory, the first
// named channel of G73 section 1.1), set when the judge runs as a task of `run` beside the memory guard
// (judgeseat.Watcher). Nil for the `judge` verb, which reads the daemon's state file as before.
var judgeMemoryChannel *judgeseat.Memory

// judgeDaemonMemory is memwatch.py::daemon_decision: the daemon's decision when it is fresh enough to be its
// current one, from this process's channel when it has one, else from the daemon's state file.
func judgeDaemonMemory(c judgeMemorySettings, now time.Time) object {
	var m object
	if judgeMemoryChannel != nil {
		m = judgeMemoryChannel.Decision()
	} else {
		path := os.Getenv("DENDRA_STATUS_FILE")
		if path == "" {
			path = "/tmp/dendra-miner-status.json"
		}
		d, _ := readObject(path, true)
		m = obj(d["judge_memory"])
	}
	at, ok := judgeWhole(m["at"], true)
	mode := text(m["mode"])
	if !ok || float64(now.Unix())-float64(at) > 3*c.period || (mode != "resident" && mode != "on-demand") {
		return nil
	}
	return m
}

func (c judgeMemorySettings) keep(d object) string {
	if text(d["mode"]) == "resident" {
		return c.resident
	}
	return c.demand
}

func judgeWhole(v any, zeroOK bool) (uint64, bool) {
	if _, ok := v.(json.Number); !ok {
		return 0, false
	}
	n, ok := uintValue(v)
	return n, ok && (zeroOK || n > 0)
}

func judgeMiB(v any) any {
	n, ok := judgeWhole(v, false)
	if !ok {
		return nil
	}
	return n / (1 << 20)
}

func judgeMemRead() (available, active *uint64, full float64) {
	root := strings.TrimSpace(os.Getenv("DENDRA_MEMWATCH_PROC_ROOT"))
	if root == "" {
		root = "/"
	}
	b, _ := os.ReadFile(filepath.Join(root, "proc", "meminfo"))
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		n, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		n /= 1024
		switch fields[0] {
		case "MemAvailable:":
			available = &n
		case "Active(file):":
			active = &n
		}
	}
	b, _ = os.ReadFile(filepath.Join(root, "proc", "pressure", "memory"))
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "full ") {
			continue
		}
		for _, f := range strings.Fields(line) {
			if strings.HasPrefix(f, "avg10=") {
				full, _ = strconv.ParseFloat(strings.TrimPrefix(f, "avg10="), 64)
			}
		}
	}
	return
}

func (e *judgeEngine) loaded(model string) (object, error) {
	d := e.get("/api/ps")
	if d == nil {
		return nil, judgeHold{"judge-engine-unread", "loaded judge models could not be read"}
	}
	return judgeListed(d, model), nil
}

func (e *judgeEngine) beforeAudit(l *judgeLedger) error {
	row, err := e.loaded(e.model)
	if err != nil {
		return err
	}
	if row != nil {
		e.used = true
		return nil
	}
	c, err := judgeMemoryConfig()
	if err != nil {
		return err
	}
	now := time.Now()
	d := judgeDaemonMemory(c, now)
	available, err := e.checkRoom(e.model, c, d, now, e.pause)
	if err != nil {
		return err
	}
	payload := object{"model": e.model, "prompt": "", "stream": false, "keep_alive": c.keep(d), "options": e.loadOptions()}
	start := time.Now()
	response, err := judgeEngineCall("POST", e.endpoint, "/api/generate", payload, judgeReferenceTimeout())
	after, _, _ := judgeMemRead()
	row, _ = e.loaded(e.model)
	if err == nil && text(response["error"]) != "" {
		err = fmt.Errorf("engine refused load: %s", text(response["error"]))
	}
	if err != nil {
		if judgeOOM(err.Error()) {
			e.noteOOM(l)
			return judgeHold{"memory-guard", "engine ran out of memory loading the judge model"}
		}
		return fmt.Errorf("judge model load failed")
	}
	elapsed := time.Since(start).Seconds()
	if n, err := strconv.ParseFloat(fmt.Sprint(response["load_duration"]), 64); err == nil && n > 0 {
		elapsed = n / 1e9
	}
	e.strikes = 0
	e.used = true
	l.lastLoad = object{"at": now.Unix(), "load_s": math.RoundToEven(elapsed*1000) / 1000,
		"available_before_mb": available, "available_after_mb": after, "engine_size_mb": judgeMiB(row["size"])}
	l.changed = true
	return nil
}

// loadOptions are the options of a request that only loads or unloads the judge model: the context the serve gate
// set (serve_gate.go::judgeServes), as the stage calls carry it (chat), so that the engine keeps one runner of it.
func (e *judgeEngine) loadOptions() object {
	if e.numCtx > 0 {
		return object{"num_ctx": e.numCtx}
	}
	return object{}
}

func (e *judgeEngine) noteOOM(l *judgeLedger) {
	l.oomSeen++
	l.changed = true
	e.strikes++
	e.pause = time.Now().Add(judgeBackoff(time.Minute, 30*time.Minute, e.strikes-1))
}

func (e *judgeEngine) guardCall(model string) (string, error) {
	keep, _, err := e.guardModel(model)
	return keep, err
}

func (e *judgeEngine) guardModel(model string) (string, object, error) {
	row, err := e.loaded(model)
	if err != nil {
		return "", nil, err
	}
	c, err := judgeMemoryConfig()
	if err != nil {
		return "", nil, err
	}
	now := time.Now()
	d := judgeDaemonMemory(c, now)
	if row == nil {
		if _, err := e.checkRoom(model, c, d, now, time.Time{}); err != nil {
			return "", nil, err
		}
	}
	return c.keep(d), row, nil
}

func (e *judgeEngine) afterPass() {
	used := e.used
	e.used = false
	if !used || e.reference.Endpoint == e.endpoint {
		return
	}
	c, _ := judgeMemoryConfig()
	if text(judgeDaemonMemory(c, time.Now())["mode"]) == "resident" {
		return
	}
	payload := object{"model": e.model, "prompt": "", "stream": false, "keep_alive": 0, "options": e.loadOptions()}
	if _, err := judgeEngineCall("POST", e.endpoint, "/api/generate", payload, 30*time.Second); err != nil {
		fmt.Println("[judge] model unload failed, it will leave at its keep-alive")
	}
}

func (e *judgeEngine) checkRoom(model string, c judgeMemorySettings, d object, now, pause time.Time) (*uint64, error) {
	bound, ok := judgeWhole(d["footprint_mb"], false)
	source := text(d["footprint_source"])
	switch source {
	case "engine-ps", "load-delta", "file+kv", "declared", "file", "limit-reached":
	default:
		ok = false
	}
	lower := source == "file" || source == "limit-reached"
	if !ok || lower {
		estimate, estimatedLower := e.footprint(model)
		if estimate > 0 && (!ok || (!estimatedLower && estimate >= bound)) {
			bound, ok, lower = estimate, true, estimatedLower
		}
	}
	if epoch, read := judgeWhole(d["pause_until"], true); read && epoch <= math.MaxInt64 {
		if t := time.Unix(int64(epoch), 0); t.After(pause) {
			pause = t
		}
	}
	a, active, full := judgeMemRead()
	switch {
	case now.Before(pause):
		return nil, judgeHold{"memory-guard", "paused after a memory shortage"}
	case a == nil || active == nil:
		return nil, judgeHold{"memory-guard", "available memory or warm file cache could not be read"}
	case !ok || lower:
		return nil, judgeHold{"memory-guard", "a complete model footprint could not be read"}
	case full > 0:
		return nil, judgeHold{"memory-guard", "tasks are stalled on memory"}
	case c.limit > 0 && bound > c.limit:
		return nil, judgeHold{"memory-guard", "model exceeds the configured memory limit"}
	case *a < *active || bound > *a-*active || c.headroom > *a-*active-bound:
		return nil, judgeHold{"memory-guard", "insufficient memory beside the warm cache"}
	}
	return a, nil
}

func (e *judgeEngine) footprint(model string) (uint64, bool) {
	row := judgeListed(e.get("/api/tags"), model)
	bytes, ok := judgeWhole(row["size"], false)
	if !ok {
		return 0, true
	}
	file := bytes / (1 << 20)
	d, _ := judgeEngineCall("POST", e.endpoint, "/api/show", object{"model": model}, 5*time.Second)
	info := obj(d["model_info"])
	context, err1 := strconv.ParseUint(e.contextOf(model), 10, 64)
	parallel, err2 := strconv.ParseUint(judgeSlots(), 10, 64)
	if err1 != nil || err2 != nil || context == 0 || parallel == 0 {
		return file, true
	}
	kv, ok := judgeKV(info, context, parallel)
	if !ok && judgeModelRef(model) == defaultJudgeModel && file == 17697 {
		kv, ok = judgeKVMiB(48*4, 128, 128, context, parallel)
	}
	if !ok || kv > math.MaxUint64-file {
		return file, true
	}
	return file + kv, false
}

// contextOf is the context a model loads with on this engine: the one its registry record sets (the serve gate's
// verdict, judge_memory.go::loadOptions and judge_engine.go::generate), else the engine's own default.
func (e *judgeEngine) contextOf(model string) string {
	switch {
	case model == e.model && e.numCtx > 0:
		return strconv.Itoa(e.numCtx)
	case model == e.reference.Model && e.reference.NumCtx > 0:
		return strconv.Itoa(e.reference.NumCtx)
	}
	return judgeEnvDefault("OLLAMA_CONTEXT_LENGTH", "4096")
}

// judgeSlots is the parallel slots of the judge's engine, read where the serve gate reads them
// (models.GateFromEnv: DENDRA_JUDGE_PARALLEL_SLOTS, or DENDRA_ENGINE_PARALLEL_SLOTS for a judge on the work engine);
// unset is the engine's one slot.
func judgeSlots() string {
	if s := strings.TrimSpace(models.GateFromEnv(os.Getenv).Judge.Slots); s != "" {
		return s
	}
	return "1"
}

func judgeEnvDefault(name, fallback string) string {
	s := strings.TrimSpace(os.Getenv(name))
	if s == "" {
		return fallback
	}
	return s
}

func judgeKV(info object, context, parallel uint64) (uint64, bool) {
	arch := text(info["general.architecture"])
	if arch == "" {
		return 0, false
	}
	blocks, bok := judgeWhole(info[arch+".block_count"], false)
	k, kok := judgeWhole(info[arch+".attention.key_length"], false)
	v, vok := judgeWhole(info[arch+".attention.value_length"], false)
	if !bok || !kok || !vok {
		return 0, false
	}
	raw := info[arch+".attention.head_count_kv"]
	heads, ok := judgeWhole(raw, false)
	if ok {
		if heads > math.MaxUint64/blocks {
			return 0, false
		}
		heads *= blocks
	} else {
		rows, ok := raw.([]any)
		if !ok || uint64(len(rows)) != blocks {
			return 0, false
		}
		for _, value := range rows {
			n, ok := judgeWhole(value, false)
			if !ok || n > math.MaxUint64-heads {
				return 0, false
			}
			heads += n
		}
	}
	return judgeKVMiB(heads, k, v, context, parallel)
}

func judgeKVMiB(heads, k, v, context, parallel uint64) (uint64, bool) {
	if k > math.MaxUint64-v {
		return 0, false
	}
	size := big.NewInt(1)
	for _, n := range []uint64{heads, k + v, context, parallel, 2} {
		size.Mul(size, new(big.Int).SetUint64(n))
	}
	size.Add(size, big.NewInt((1<<20)-1))
	size.Rsh(size, 20)
	return size.Uint64(), size.IsUint64()
}
