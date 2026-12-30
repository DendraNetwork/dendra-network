package presence

import (
	"fmt"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/lines"
)

// Answer is one CLI call: its two streams, its exit code, and whether it ran to an exit code at all.
type Answer struct {
	Out, Err string
	Code     int
	Ran      bool
}

// OK is an exit code of zero.
func (a Answer) OK() bool { return a.Ran && a.Code == 0 }

// Epoch readings distinguish an unapplied plan from a failed query.
const (
	EpochApplied    = "applied"
	EpochNotApplied = "not_applied"
	EpochUnknown    = "unknown"
	Epoch15Plan     = "epoch-15-jurors-are-judges"
	// Epoch15JobsVersion is the jobs module's consensus version from epoch 15 on.
	Epoch15JobsVersion = 2
	EpochProbeEvery    = 600 * time.Second
	EpochRetryEvery    = 120 * time.Second
)

func firstLine(text string) string {
	for _, ln := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(ln); s != "" {
			return wire.Clip(s, 200)
		}
	}
	return ""
}

func failed(what string, a Answer) string {
	why := firstLine(a.Err)
	if why == "" {
		why = firstLine(a.Out)
	}
	if why == "" {
		code := "unknown"
		if a.Ran {
			code = fmt.Sprint(a.Code)
		}
		why = "exit " + code
	}
	return fmt.Sprintf("`%s` failed (%s)", what, why)
}

func readPlan(run func(...string) Answer) (string, uint64, string) {
	a := run("query", "upgrade", "applied", "--output", "json", "--", Epoch15Plan)
	if !a.OK() {
		return EpochUnknown, 0, failed("dendrad query upgrade applied", a)
	}
	d, err := wire.Parse([]byte(strings.TrimSpace(a.Out)))
	if err != nil {
		return EpochUnknown, 0, "the answer of `dendrad query upgrade applied` is not its response"
	}
	for k := range d {
		if k != "height" {
			return EpochUnknown, 0, "the answer of `dendrad query upgrade applied` is not its response"
		}
	}
	h, ok := wire.ZeroUint63(d, "height")
	if !ok {
		return EpochUnknown, 0, "invalid upgrade height"
	}
	if h > 0 {
		return EpochApplied, uint64(h), ""
	}
	return EpochNotApplied, 0, ""
}

func readJobsVersion(run func(...string) Answer) (uint64, bool, string) {
	a := run("query", "upgrade", "module-versions", "--output", "json", "--", "jobs")
	if !a.OK() {
		return 0, false, failed("dendrad query upgrade module-versions jobs", a)
	}
	d, err := wire.Parse([]byte(strings.TrimSpace(a.Out)))
	list, isList := d["module_versions"].([]any)
	if err != nil || !isList {
		return 0, false, "the answer of `dendrad query upgrade module-versions jobs` is not its response"
	}
	var version uint64
	for _, row := range list {
		r := wire.Obj(row)
		if r["name"] != "jobs" {
			continue
		}
		v, ok := wire.UintValue(r["version"])
		if !ok || v == 0 || version != 0 {
			return 0, false, "invalid or duplicate jobs module version"
		}
		version = v
	}
	if version != 0 {
		return version, true, ""
	}
	return 0, false, "the answer of `dendrad query upgrade module-versions jobs` names no jobs module"
}

// ReadEpoch checks the module version only when the upgrade plan supplies no height.
func ReadEpoch(run func(...string) Answer) (string, string, map[string]any) {
	st, h, why := readPlan(run)
	if st == EpochApplied {
		return EpochApplied, fmt.Sprintf("the plan %s was applied at height %d", Epoch15Plan, h), map[string]any{"plan_height": h}
	}
	if st == EpochUnknown {
		return EpochUnknown, why, map[string]any{}
	}
	v, ok, vwhy := readJobsVersion(run)
	if !ok {
		return EpochUnknown, fmt.Sprintf("the plan %s answers no height, and %s", Epoch15Plan, vwhy), map[string]any{}
	}
	if v >= Epoch15JobsVersion {
		return EpochApplied, fmt.Sprintf("the plan %s answers no height and the jobs module runs version %d: the chain was started or restored on the epoch 15 binary", Epoch15Plan, v), map[string]any{"jobs_version": v}
	}
	return EpochNotApplied, fmt.Sprintf("the plan %s answers no height and the jobs module runs version %d", Epoch15Plan, v), map[string]any{"jobs_version": v}
}

func epochLine(state, acting, why string) string {
	if state == EpochApplied {
		return fmt.Sprintf("[daemon] consensus epoch 15: %s. Presence proofs carry kit_version, and the judge declaration follows this container's judge role (DENDRA_MINER_JUDGE).", why)
	}
	if state == EpochNotApplied {
		return fmt.Sprintf("[daemon] consensus epoch 14: %s. Presence proofs carry no kit_version and no judge is declared: the epoch 14 chain decodes neither.", why)
	}
	kept := "as on epoch 14 until a reading: nothing only epoch 15 decodes is sent"
	switch acting {
	case EpochApplied:
		kept = "as on epoch 15, its last reading"
	case EpochNotApplied:
		kept = "as on epoch 14, its last reading"
	}
	return fmt.Sprintf("[daemon] consensus epoch not read (%s); this daemon acts %s. Read again in %d s.", why, kept, int(EpochRetryEvery.Seconds()))
}

// Epoch is the chain's epoch, read on a bounded period, said when the reading
// changes and noted in the state document (chain_epoch). Acting is the last reading that was not unknown.
type Epoch struct {
	Run    func(...string) Answer
	Note   func(name string, value map[string]any)
	Log    func(string)
	State  string
	Acting string
	Why    string
	readAt time.Time
	read   bool
}

func (e *Epoch) Due(now time.Time) bool {
	if !e.read {
		return true
	}
	period := EpochProbeEvery
	if e.State == EpochUnknown {
		period = EpochRetryEvery
	}
	return now.Sub(e.readAt) >= period
}

// Tick checks the epoch when due or forced and reports a change in the acting epoch.
func (e *Epoch) Tick(now time.Time, force bool) bool {
	if !force && !e.Due(now) {
		return false
	}
	e.readAt, e.read = now, true
	st, why, detail := EpochUnknown, "the epoch reader is missing", map[string]any{}
	if e.Run != nil {
		st, why, detail = ReadEpoch(e.Run)
	}
	beforeState, beforeActing := e.State, e.Acting
	e.State, e.Why = st, why
	if st != EpochUnknown {
		e.Acting = st
	}
	acting := e.Acting
	if acting == "" {
		acting = EpochUnknown
	}
	note := map[string]any{"plan": Epoch15Plan, "read": st, "acting": acting, "why": why, "at": now.Unix()}
	for k, v := range detail {
		note[k] = v
	}
	if e.Note != nil {
		e.Note("chain_epoch", note)
	}
	if st != beforeState && e.Log != nil {
		e.Log(epochLine(st, e.Acting, why))
	}
	return e.Acting != beforeActing
}

func (e *Epoch) Applied() bool { return e.Acting == EpochApplied }

// Offers distinguishes a missing flag from an unreadable help response.
func Offers(a Answer, base []string, verb, flag string) int {
	if !a.OK() {
		return -1
	}
	var usage string
	var header, offered bool
	for _, stream := range []string{a.Out, a.Err} {
		for line := range lines.Nonempty(stream) {
			line = strings.TrimSpace(line)
			if header && usage == "" && line != "" {
				usage = line
			}
			header = header || line == "Usage:"
			name, _, _ := strings.Cut(line, " ")
			offered = offered || name == flag
		}
	}
	own := strings.Join(append(append([]string{"dendrad"}, base...), verb), " ")
	parent := strings.Join(append([]string{"dendrad"}, base...), " ")
	if usage != own && !strings.HasPrefix(usage, own+" ") {
		if strings.HasPrefix(usage, parent+" ") {
			return 0
		}
		return -1
	}
	if flag == "" || offered {
		return 1
	}
	return 0
}

// KitCLI caches conclusive help responses and retries unreadable ones.
type KitCLI struct {
	Run   func(...string) Answer
	Note  func(name string, value map[string]any)
	Log   func(string)
	known map[string]int
	said  []string
}

func (k *KitCLI) Has(base []string, verb, flag string) int {
	key := strings.Join(base, " ") + "\x00" + verb + "\x00" + flag
	if v, ok := k.known[key]; ok {
		return v
	}
	args := append(append(append([]string{}, base...), verb), "--help")
	a := Answer{}
	if k.Run != nil {
		a = k.Run(args...)
	}
	v := Offers(a, base, verb, flag)
	if v < 0 {
		return v
	}
	if k.known == nil {
		k.known = map[string]int{}
	}
	k.known[key] = v
	return v
}

// Predates reports each missing CLI feature once and records it in the state document.
func (k *KitCLI) Predates(mid, what string) {
	for _, s := range k.said {
		if s == what {
			return
		}
	}
	k.said = append(k.said, what)
	if k.Note != nil {
		k.Note("kit_cli", map[string]any{"predates_plan": append([]string{}, k.said...)})
	}
	if k.Log != nil {
		k.Log(fmt.Sprintf("[daemon] %s: the installed dendrad predates the plan %s and lacks %s. Run "+hostcmd.Update("")+" or wait for the next automatic update if enabled. The miner checks again on restart.", mid, Epoch15Plan, what))
	}
}
