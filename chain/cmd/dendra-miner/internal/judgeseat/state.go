package judgeseat

import (
	"fmt"
	"math"
	"strings"
)

func i64(v int64) *int64 { return &v }

// MemWatch tracks whether the judge can keep its model loaded.
type MemWatch struct {
	conf          Settings
	settingsError string
	mode          string
	modeSince     int64
	modeWhy       string
	gateState     string // Empty until the first gate decision.
	gateWhy       string
	resident      *bool
	wRef          *int64
	prevPswpout   *int64
	prevLoaded    *bool
	swapOut       *int64
	r             Readings
	enginePs      *int64
	loadDelta     *int64
	fileMB        *int64
	kvMB          *int64
	declaredMB    *int64
	limitFloor    *int64
	loadS         any
	unloads       int64

	oomJuror      int64
	jurorOOMLast  *int64
	strikes       int64
	pauseUntil    *float64
	cleanSince    *float64
	cleanUnloaded bool
	at            *int64
}

func NewMemWatch(conf Settings, now float64, settingsError string) *MemWatch {
	m := &MemWatch{conf: conf, settingsError: settingsError, mode: ModeOnDemand}
	switch {
	case settingsError != "":
		m.modeWhy = "the memory settings are written wrong: " + settingsError
	case conf.Ceiling == ModeResident && conf.HostKind == "server":
		m.mode, m.modeWhy = ModeResident, "a server whose survey allows a resident judge"
	case conf.Ceiling == ModeResident && conf.HostKind == "wsl":
		m.modeWhy = "WSL: the Windows side is read only by the install survey, never at run time from a container, so the judge stays on demand"
	case conf.Ceiling == ModeResident:
		kind := conf.HostKind
		if kind == "" {
			kind = "machine of unknown kind"
		}
		m.modeWhy = fmt.Sprintf("a %s starts on demand; resident after %d s of clean readings", kind, int64(conf.PromoteAfterS))
	case conf.Ceiling == ModeOnDemand:
		m.modeWhy = "the survey's ceiling is on demand"
	default:
		m.modeWhy = "the judge runs on demand because DENDRA_JUDGE_MODE is unset"
	}
	m.modeSince = int64(now)
	return m
}

// Footprint prefers the loaded size reported by the engine over an estimate.
func (m *MemWatch) Footprint() (*int64, string) {
	if m.enginePs != nil {
		return m.enginePs, "engine-ps"
	}
	if m.loadDelta != nil {
		return m.loadDelta, "load-delta"
	}
	var est *int64
	src := ""
	switch {
	case m.fileMB != nil && m.kvMB != nil:
		est, src = i64(*m.fileMB+*m.kvMB), "file+kv"
	case m.fileMB != nil && m.declaredMB != nil:
		est, src = m.declaredMB, "declared"
	case m.fileMB != nil:
		est, src = m.fileMB, "file"
	}
	if m.limitFloor != nil && (est == nil || *est < *m.limitFloor) {
		return m.limitFloor, "limit-reached"
	}
	return est, src
}

func (m *MemWatch) setMode(mode, why string, now float64) {
	if mode != m.mode {
		m.mode, m.modeSince = mode, int64(now)
	}
	m.modeWhy = why
}

// NoteJuror records counters and the latest load, then returns the increase in out-of-memory events.
func (m *MemWatch) NoteJuror(counters map[string]any) int64 {
	if counters == nil {
		return 0
	}
	if ll, ok := counters["last_load"].(map[string]any); ok {
		b, bok := intOf(ll["available_before_mb"])
		a, aok := intOf(ll["available_after_mb"])
		if bok && aok && b > a {
			m.loadDelta = i64(b - a)
		}
		if v, isNum := ll["load_s"].(interface{ String() string }); isNum {
			m.loadS = v
		}
	}
	n, ok := intOf(counters["oom_seen"])
	if !ok {
		return 0
	}
	last := m.jurorOOMLast
	m.jurorOOMLast = i64(n)
	if last == nil {
		m.oomJuror = n
		return 0
	}
	fresh := n
	if n >= *last {
		fresh = n - *last
	}
	m.oomJuror += fresh
	return fresh
}

// NoteOOM switches to on-demand loading and increases the delay after repeated failures.
func (m *MemWatch) NoteOOM(now float64, who string) {
	lim := m.conf.MemLimitMB
	fp, src := m.Footprint()
	if lim != nil && !measured(src) && (fp == nil || *fp <= *lim) {
		m.limitFloor = i64(*lim + 1)
	}
	m.strikes++
	p := now + RetryDelay(m.strikes, 60, 1800)
	m.pauseUntil = &p
	m.cleanSince, m.cleanUnloaded = nil, false
	m.setMode(ModeOnDemand, who+" ran out of memory loading the judge model", now)
}

// Observe returns the actions for one period. A nil loaded means /api/ps could not be read.
func (m *MemWatch) Observe(r Readings, loaded *bool, engineSize, fileMB *int64, now float64, kvMB, declaredMB *int64) []string {
	m.at = i64(int64(now))
	m.r = r
	m.resident = loaded
	if fileMB != nil {
		m.fileMB = fileMB
	}
	if kvMB != nil {
		m.kvMB = kvMB
	}
	if declaredMB != nil {
		m.declaredMB = declaredMB
	}
	isLoaded := loaded != nil && *loaded
	notLoaded := loaded != nil && !*loaded
	if isLoaded && engineSize != nil {
		m.enginePs = engineSize
	}
	if notLoaded && r.ActiveFile != nil {
		m.wRef = r.ActiveFile
	}
	p := r.Pswpout
	m.swapOut = nil
	if p != nil && m.prevPswpout != nil && *p >= *m.prevPswpout {
		m.swapOut = i64(*p - *m.prevPswpout)
	}
	m.prevPswpout = p
	fp, src := m.Footprint()
	psi := m.conf.PSISomePct
	headroom := m.conf.HeadroomMB
	// A swap-out unloads only over a period the model spent loaded from end to end.
	var swapWhileLoaded *int64
	if isLoaded && m.prevLoaded != nil && *m.prevLoaded {
		swapWhileLoaded = m.swapOut
	}
	reasons := UnloadReasons(r, swapWhileLoaded, m.wRef, fp, psi, isLoaded, headroom)
	m.prevLoaded = loaded
	actions := []string{}
	if isLoaded && len(reasons) > 0 {
		actions = append(actions, "unload")
		m.unloads++
		m.strikes++
		pu := now + RetryDelay(m.strikes, 60, 1800)
		m.pauseUntil = &pu
		m.setMode(ModeOnDemand, "unloaded: "+strings.Join(reasons, "; "), now)
	}
	// Clean readings toward the promotion: none of the signals above, every reading read, and while the
	// model is not loaded, room for it beside the warm cache. A lower bound of the footprint proves no room.
	unread := r.MemAvailable == nil || m.wRef == nil || fp == nil || lowerBound(src)
	stalled := r.PSIFull10 != nil && *r.PSIFull10 > 0
	swapped := len(UnloadReasons(r, m.swapOut, m.wRef, fp, psi, isLoaded, headroom)) > 0
	bad := len(reasons) > 0 || swapped || stalled || unread || (m.pauseUntil != nil && now < *m.pauseUntil)
	if !bad && notLoaded && *r.MemAvailable-*m.wRef < *fp+headroom {
		bad = true
	}
	if loaded == nil {
		bad = true
	}
	if bad {
		m.cleanSince, m.cleanUnloaded = nil, false
	} else {
		if m.cleanSince == nil {
			c := now
			m.cleanSince = &c
		}
		if notLoaded {
			m.cleanUnloaded = true
		}
		if m.cleanUnloaded && now-*m.cleanSince >= m.conf.PromoteAfterS {
			m.strikes = 0
			if m.mode == ModeOnDemand && m.conf.Ceiling == ModeResident && m.settingsError == "" && m.conf.HostKind != "wsl" {
				m.setMode(ModeResident, fmt.Sprintf("%d s of clean readings", int64(now-*m.cleanSince)), now)
			}
		}
	}
	m.gateState, m.gateWhy = m.GateNow(r, now)
	return actions
}

func (m *MemWatch) GateNow(r Readings, now float64) (string, string) {
	if m.settingsError != "" {
		return "closed", "the memory settings are written wrong: " + m.settingsError
	}
	fp, src := m.Footprint()
	return Gate(r, fp, m.conf.HeadroomMB, m.conf.MemLimitMB, m.wRef, m.pauseUntil, now, src)
}

func ptr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// Doc writes every judge_memory field. Null means unread. Report invalid settings in settings_error.
func (m *MemWatch) Doc() map[string]any {
	fp, src := m.Footprint()
	var gate, source, settingsError, ceiling any
	if m.gateState != "" {
		gate = m.gateState
	}
	if src != "" {
		source = src
	}
	if m.settingsError != "" {
		settingsError = m.settingsError
	}
	if m.conf.Ceiling != "" {
		ceiling = m.conf.Ceiling
	}
	var pause any
	if m.pauseUntil != nil {
		pause = int64(math.Trunc(*m.pauseUntil))
	}
	r := m.r
	return map[string]any{"at": ptr(m.at), "settings_error": settingsError,
		"ceiling": ceiling, "mode": m.mode, "mode_since": m.modeSince,
		"mode_why": m.modeWhy, "gate": gate, "gate_why": m.gateWhy,
		"resident": ptr(m.resident), "footprint_mb": ptr(fp), "footprint_source": source, "load_s": m.loadS,
		"mem_total_mb": ptr(r.MemTotal), "mem_available_mb": ptr(r.MemAvailable),
		"active_file_ref_mb": ptr(m.wRef), "swap_total_mb": ptr(r.SwapTotal),
		"swap_used_mb": ptr(r.SwapUsed), "swap_out_pages_period": ptr(m.swapOut),
		"psi_some_avg10": ptr(r.PSISome10), "psi_full_avg10": ptr(r.PSIFull10),
		"psi_some_avg300": ptr(r.PSISome300), "unloads": m.unloads,
		"oom_seen": m.oomJuror, "pause_until": pause}
}
