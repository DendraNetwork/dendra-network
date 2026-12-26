package presence

import (
	"fmt"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Answer is one CLI call: its two streams, its exit code, and whether it ran to an exit code at all
// (miner.py::run_rc keeps the code None for a command that could not start or did not end).
type Answer struct {
	Out, Err string
	Code     int
	Ran      bool
}

// OK is an exit code of zero.
func (a Answer) OK() bool { return a.Ran && a.Code == 0 }

// Epoch readings (miner.py, EPOCH_APPLIED, EPOCH_NOT_APPLIED, EPOCH_UNKNOWN) and the plan.
const (
	EpochApplied    = "applied"
	EpochNotApplied = "not_applied"
	EpochUnknown    = "unknown"
	Epoch15Plan     = "epoch-15-jurors-are-judges"
	// Epoch15JobsVersion is the jobs module's consensus version from epoch 15 on (miner.py::EPOCH15_JOBS_VERSION).
	Epoch15JobsVersion = 2
	// EpochProbeEvery and EpochRetryEvery are miner.py::EPOCH_PROBE_S and EPOCH_RETRY_S.
	EpochProbeEvery = 600 * time.Second
	EpochRetryEvery = 120 * time.Second
)

func firstLine(text string) string {
	for _, ln := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(ln); s != "" {
			return clip(s, 200)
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
		code := "None"
		if a.Ran {
			code = fmt.Sprint(a.Code)
		}
		why = "exit " + code
	}
	return fmt.Sprintf("`%s` failed (%s)", what, why)
}

// uintOf is miner.py::_uint: a non-negative integer from a JSON value, or false.
func uintOf(v any) (uint64, bool) {
	if _, isBool := v.(bool); isBool {
		return 0, false
	}
	return wire.UintValue(v)
}

// readPlan is miner.py::read_plan_applied.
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
	// proto3 omits a zero: an absent height is the plan that never ran.
	raw, present := d["height"]
	h := uint64(0)
	if present {
		var ok bool
		if h, ok = uintOf(raw); !ok {
			return EpochUnknown, 0, fmt.Sprintf("the plan's height is not an integer (%s)", jsonRepr(raw))
		}
	}
	if h > 0 {
		return EpochApplied, h, ""
	}
	return EpochNotApplied, 0, ""
}

// readJobsVersion is miner.py::read_jobs_version.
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
	for _, row := range list {
		r := wire.Obj(row)
		if r != nil && r["name"] == "jobs" {
			raw, present := r["version"]
			if !present {
				return 0, true, ""
			}
			v, ok := uintOf(raw)
			if !ok {
				return 0, false, fmt.Sprintf("the jobs module's version is not an integer (%s)", jsonRepr(raw))
			}
			return v, true, ""
		}
	}
	return 0, false, "the answer of `dendrad query upgrade module-versions jobs` names no jobs module"
}

// jsonRepr is Python's repr() of a decoded JSON scalar, for the reasons the reference prints.
func jsonRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return pyRepr(x)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// ReadEpoch is miner.py::read_chain_epoch: the plan first, and the jobs module's version only when
// the plan answers no height.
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

// epochLine is miner.py::epoch_line.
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

// Epoch is miner.py::EpochProbe: the chain's epoch, read on a bounded period, said when the reading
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

// Due is EpochProbe.due.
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

// Tick reads again when due or forced; it says whether Acting changed (EpochProbe.tick).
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

// Applied is EpochProbe.applied.
func (e *Epoch) Applied() bool { return e.Acting == EpochApplied }

// Offers is miner.py::cli_offers: 1 when the help of `dendrad <base> <verb>` shows the verb (and
// flag among its flags), 0 when it shows the parent's help instead (or the verb without the flag), -1 when
// no help was read.
func Offers(a Answer, base []string, verb, flag string) int {
	if !a.OK() {
		return -1
	}
	var lines []string
	for _, ln := range append(pySplitLines(a.Out), pySplitLines(a.Err)...) {
		lines = append(lines, strings.TrimSpace(ln))
	}
	at := -1
	for i, ln := range lines {
		if ln == "Usage:" {
			at = i
			break
		}
	}
	if at < 0 {
		return -1
	}
	usage := ""
	for _, ln := range lines[at+1:] {
		if ln != "" {
			usage = ln
			break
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
	if flag == "" {
		return 1
	}
	for _, ln := range lines {
		if strings.SplitN(ln, " ", 2)[0] == flag {
			return 1
		}
	}
	return 0
}

// pySplitLines is Python's str.splitlines().
func pySplitLines(s string) []string {
	var out []string
	start := 0
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		switch r[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(r[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(r[start:i]))
			if i+1 < len(r) && r[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(r) {
		out = append(out, string(r[start:]))
	}
	return out
}

// KitCLI is miner.py::KitCli: the verbs and flags of this process's dendrad, read once each; an
// unread help is asked again.
type KitCLI struct {
	Run   func(...string) Answer
	Note  func(name string, value map[string]any)
	Log   func(string)
	known map[string]int
	said  []string
}

// Has is KitCli.has.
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

// Predates is KitCli.predates: said once per missing piece, and noted in the state document.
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

// ProofKitFlags is miner.py::proof_kit_flags: `--kit-version <kit>` only on a chain known to run
// epoch 15, with a dendrad that has the flag, and a readable kit number above zero.
func ProofKitFlags(acting string, kit *uint64, cliFlag int) []string {
	if acting != EpochApplied || cliFlag != 1 || kit == nil || *kit == 0 {
		return nil
	}
	return []string{"--kit-version", fmt.Sprint(*kit)}
}

// KitFlags is the composition miner.py::main::_kit_flags makes before each proof: nothing on a chain
// not known to run epoch 15, the flag of this dendrad read only there, and its absence said once.
func KitFlags(mid string, e *Epoch, k *KitCLI, kit *uint64) []string {
	if !e.Applied() {
		return nil
	}
	has := k.Has([]string{"tx", "jobs"}, "prove-availability", "--kit-version")
	if has == 0 {
		k.Predates(mid, "--kit-version on `tx jobs prove-availability` (proofs go out without it)")
	}
	return ProofKitFlags(e.Acting, kit, has)
}
