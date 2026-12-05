package selftest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The two probes publish-capacity.sh and miner_health.sh ask of the container (miner_selftest.py --judge-role,
// --judge-memory), G106. The Python reads the scripts running under /proc and finds judge_worker.py there; the Go
// judge is a task of `dendra-miner run`, so the workers are the tasks the state document says are running, and
// the judge state (judge_ledger.go) is bound to the dendra-miner process that wrote it. Every reason the Python
// gives about judge_worker.py is given here about "the judge task", in the same words otherwise.

// The lines of the two probes (miner_selftest.py::JUDGE_ROLE_LINE and the others).
const (
	JudgeRoleLine      = "DENDRA_JUDGE_ROLE "
	JudgeRoleWhyLine   = "DENDRA_JUDGE_ROLE_WHY "
	JudgeModeLine      = "DENDRA_JUDGE_MODE "
	JudgeLoadedLine    = "DENDRA_JUDGE_LOADED "
	JudgeAbstainLine   = "DENDRA_JUDGE_MEMORY_ABSTENTIONS "
	JudgeMemoryWhyLine = "DENDRA_JUDGE_MEMORY_WHY "
)

// JudgeStateDefault is where the judge task writes its state (modea/heartbeat.py::JUDGE_STATE_FILE_DEFAULT,
// judge_ledger.go::newJudgeLedger).
const JudgeStateDefault = "/tmp/dendra-judge-state.json"

// DefaultJudgeModel is the compiled judge model (modea/judge.py::DEFAULT_JUDGE_MODEL); judge_engine.go's
// defaultJudgeModel is the same text, compared by a test of the verb.
const DefaultJudgeModel = "qwen3:30b-a3b-instruct-2507-q4_K_M"

// judgeRoleDeadline is miner_selftest.py::JUDGE_ROLE_DEADLINE_S: a reading stopped by it is unknown, never off.
const judgeRoleDeadline = 60 * time.Second

// memoryGuardStage is the stage the juror names when its memory check refuses a load
// (miner_selftest.py::MEMORY_GUARD_STAGE).
const memoryGuardStage = "memory-guard"

// judgeTask is the name of the judge's task in the state document (run_verb.go starts it so).
const judgeTask = "judge"

// judgeBinary is the basename of the process the judge state of the Go judge names.
const judgeBinary = "dendra-miner"

var judgeModelSources = map[string]bool{"cli": true, "chain": true, "env": true, "default": true}

// JudgeStatePath is modea/heartbeat.py::judge_state_path: DENDRA_JUDGE_STATE_FILE, else the default.
func JudgeStatePath(env Env) string { return env.Or("DENDRA_JUDGE_STATE_FILE", JudgeStateDefault) }

// ReadJudgeState is modea/heartbeat.py::read on the judge state: the document, or nil and why it was not read
// (an absent file, one that is not JSON, one that is not an object).
func ReadJudgeState(path string) (wire.Object, string) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, "no judge state at " + path
	}
	if err != nil {
		return nil, "judge state unreadable at " + path + " (OSError)"
	}
	if !utf8.Valid(b) {
		return nil, "judge state unreadable at " + path + " (UnicodeDecodeError)"
	}
	v, err := decode(b)
	if err != nil {
		return nil, "judge state unreadable at " + path + " (JSONDecodeError)"
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, "judge state at " + path + " is not a JSON object"
	}
	return d, ""
}

// MemoryAbstentions is the abstention count of the memory guard in a judge state, nil when it was not read: a
// ledger that is an object and names no such stage counted none (the ledger writes only the stages that
// happened), so there zero is a reading (miner_selftest.py::judge_memory_facts).
func MemoryAbstentions(state wire.Object) *int64 {
	counters := wire.Obj(state["counters"])
	ledger, ok := counters["abstentions"].(map[string]any)
	if !ok {
		return nil
	}
	v, present := ledger[memoryGuardStage]
	if !present {
		zero := int64(0)
		return &zero
	}
	if n, ok := count(v); ok {
		return &n
	}
	return nil
}

// judgeMemoryFacts is miner_selftest.py::judge_memory_facts: the mode, whether the model is loaded, the
// memory-guard abstentions (nil: not read) and why.
func judgeMemoryFacts(c *Ctx, state wire.Object) (string, string, *int64, string) {
	if !c.Env.judgeOn() {
		return "none", "unknown", nil, "the judge role is not requested (DENDRA_MINER_JUDGE is not 1)"
	}
	doc, docWhy := c.heartbeat()
	st, jm, why := judgeMemoryBlock(doc, c.now())
	if st == "unreadable" && doc == nil {
		why = "the daemon's heartbeat was not read: " + docWhy
	}
	mode, loaded := "unknown", "unknown"
	if st == "read" {
		mode = modeWord(jm)
		switch jm["resident"] {
		case true:
			loaded = "yes"
		case false:
			loaded = "no"
		}
		why = "judge_memory read: mode " + mode
	}
	return mode, loaded, MemoryAbstentions(state), why
}

// guarded runs read and turns a crash (what the Python raises) into "the reading itself failed", word "".
func guarded(read func() (string, string)) (word, why string) {
	defer func() {
		if r := recover(); r != nil {
			what := fmt.Sprint(r)
			if c, ok := r.(crash); ok {
				what = c.what
			}
			word, why = "", "the reading itself failed: "+what
		}
	}()
	return read()
}

// JudgeMemoryProbe is miner_selftest.py::judge_memory_probe, `selftest --judge-memory`: four lines, always, and
// exit 0 whenever they are printed. A reading that fails is unknown and `?`, never none and never zero.
func JudgeMemoryProbe(w io.Writer, opts Options, env Env) int {
	c := newCtx(opts, env, time.Now)
	mode, loaded, why := "unknown", "unknown", "not read"
	var abstentions *int64
	m, y := guarded(func() (string, string) {
		state, _ := ReadJudgeState(JudgeStatePath(env))
		md, ld, ab, wy := judgeMemoryFacts(c, state)
		loaded, abstentions = ld, ab
		return md, wy
	})
	if m == "" {
		loaded, abstentions = "unknown", nil
	}
	mode, why = orText(m, "unknown"), y
	if mode != "resident" && mode != "on-demand" && mode != "none" {
		mode = "unknown"
	}
	if loaded != "yes" && loaded != "no" {
		loaded = "unknown"
	}
	ab := "?"
	if abstentions != nil {
		ab = strconv.FormatInt(*abstentions, 10)
	}
	fmt.Fprintln(w, JudgeModeLine+mode)
	fmt.Fprintln(w, JudgeLoadedLine+loaded)
	fmt.Fprintln(w, JudgeAbstainLine+ab)
	fmt.Fprintln(w, JudgeMemoryWhyLine+clip(oneLine(why), 300))
	return ExitOK
}

// strOf is Python's str() of a value decoded from JSON.
func strOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return x
	}
	return fmt.Sprint(v)
}

// quoteRepr is Python's repr of a str: single quotes unless the text holds one and no double quote, the
// backslash, the quote and the line breaks escaped.
func quoteRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	return q + strings.NewReplacer(`\`, `\\`, q, `\`+q, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s) + q
}

func orText(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// judgeDetail is what the engine reading saw (miner_selftest.py::judge_engine's detail).
type judgeDetail struct {
	endpoint                    string
	answered                    *bool // nil: the engine was not asked
	names                       map[string]bool
	namesRead                   bool
	model, source               string
	origin, originWhy           string
	pinned                      *bool
	pinnedWhy                   string
	engineState, engineMeasured string
}

// procStartTime is modea/heartbeat.py::proc_starttime: field 22 of a /proc/<pid>/stat line, counted after the
// last closing parenthesis (field 2, the command name, may hold spaces and parentheses).
func procStartTime(stat string) (int64, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(stat[i+1:])
	if len(f) < 20 || strings.Trim(f[19], "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(f[19], 10, 64)
	return n, err == nil
}

// judgeWorkerModel is miner_selftest.py::judge_worker_model: the model and source the running judge task
// resolved at its start, from its judge state, or why not. The state is believed only when the process it names
// runs dendra-miner and started when the state says: a file outlives the process that wrote it, and a pid is
// reused.
func judgeWorkerModel(env Env, procRoot string) (string, string, string) {
	p := JudgeStatePath(env)
	doc, why := ReadJudgeState(p)
	if doc == nil {
		return "", "", why
	}
	pid, okPid := whole(doc["pid"])
	start, okStart := whole(doc["starttime"])
	model, okModel := doc["model"].(string)
	source, _ := doc["source"].(string)
	if !okPid || pid <= 0 || !okStart || !okModel || oneLine(model) == "" || !judgeModelSources[source] {
		return "", "", "the judge state at " + p + " is not one this file recognises"
	}
	base := filepath.Join(procRoot, strconv.FormatInt(pid, 10))
	raw, err := os.ReadFile(filepath.Join(base, "cmdline"))
	if err != nil {
		return "", "", fmt.Sprintf("the judge state names process %d, which does not run: it was written by an earlier worker", pid)
	}
	found := false
	for _, a := range strings.Split(string(raw), "\x00") {
		if filepath.Base(strings.ToValidUTF8(a, string(utf8.RuneError))) == judgeBinary {
			found = true
		}
	}
	if !found {
		return "", "", fmt.Sprintf("the judge state names process %d, which is not the judge task: it was written by an earlier worker", pid)
	}
	stat, err := os.ReadFile(filepath.Join(base, "stat"))
	now, ok := procStartTime(string(stat))
	if err != nil || !ok {
		return "", "", fmt.Sprintf("the start time of process %d could not be read: the judge state cannot be tied to it", pid)
	}
	if now != start {
		return "", "", fmt.Sprintf("process %d started after the judge state was written (a pid reused): it was written by an earlier worker", pid)
	}
	return strings.TrimSpace(model), source, ""
}

// currentModelsArgs is the query of the judge model in force, with the node when one is named.
func currentModelsArgs(env Env) []string {
	args := []string{"query", "modelregistry", "current-models", "0", "--output", "json"}
	if node := env.Get("DENDRA_NODE", ""); node != "" {
		args = append(args, "--node", node)
	}
	return args
}

// chainPin is miner_selftest.py::_chain_pin: the judge model in force ("" when none is), or why it was not read.
func chainPin(env Env) (string, string) {
	rc, out, stderr := dendrad(currentModelsArgs(env)...)
	if rc == nil || *rc != 0 {
		code := "None"
		if rc != nil {
			code = strconv.Itoa(*rc)
		}
		return "", fmt.Sprintf("the chain's pin was not read (modelregistry current-models: rc=%s %s)", code, clip(oneLine(stderr), 160))
	}
	v, err := decode([]byte(out))
	if err != nil {
		return "", "the chain's pin was not read (modelregistry current-models: the answer is not JSON)"
	}
	d, ok := v.(map[string]any)
	if !ok {
		return "", "the chain's pin was not read (modelregistry current-models: the answer is not an object)"
	}
	judge := d["judge"]
	if judge == nil {
		return "", ""
	}
	model := wire.Obj(wire.Obj(judge)["model"])
	if model == nil {
		return "", "the chain's pin was not read (modelregistry current-models: the judge in force has no model)"
	}
	id, present := model["id"]
	if !present {
		return "", ""
	}
	s, ok := id.(string)
	if !ok {
		return "", fmt.Sprintf("the chain's pin was not read (the judge model id is not a string: %s)", quoteRepr(clip(strOf(id), 40)))
	}
	return strings.TrimSpace(s), ""
}

// resolveJudgeModel is judge_worker.py::resolve_judge_model as a worker started now would run it: the explicit
// choice, the chain's pin, DENDRA_JUDGE_MODEL_ID, the default. failed names the Python exception of a reading
// that raises ("" when it did not).
func resolveJudgeModel(env Env) (model, source, failed string) {
	if explicit := strings.TrimSpace(env.Get("DENDRA_JUDGE_MODEL_OVERRIDE", "")); explicit != "" {
		return explicit, "cli", ""
	}
	rc, out, _ := dendrad(currentModelsArgs(env)...)
	if rc == nil {
		return "", "", "FileNotFoundError"
	}
	if *rc != 0 {
		return "", "", "CalledProcessError"
	}
	v, err := decode([]byte(out))
	if err != nil {
		return "", "", "JSONDecodeError"
	}
	d, ok := v.(map[string]any)
	if !ok {
		return "", "", "ValueError"
	}
	id := ""
	if judge := d["judge"]; judge != nil {
		j, ok := judge.(map[string]any)
		if !ok {
			return "", "", "ValueError"
		}
		m, ok := j["model"].(map[string]any)
		if !ok {
			return "", "", "ValueError"
		}
		raw, present := m["id"]
		if present {
			if id, ok = raw.(string); !ok {
				return "", "", "ValueError"
			}
		}
	}
	if id = strings.TrimSpace(id); id != "" {
		return id, "chain", ""
	}
	if e := strings.TrimSpace(env.Get("DENDRA_JUDGE_MODEL_ID", "")); e != "" {
		return e, "env", ""
	}
	return DefaultJudgeModel, "default", ""
}

// pinReading is miner_selftest.py::_pin_reading: is model, the one the running judge task judges with, the
// model the chain pins (an explicit choice counts as pinned)?
func pinReading(env Env, model, source string) (bool, string) {
	if source == "cli" {
		return true, model + " is an explicit choice (DENDRA_JUDGE_MODEL_OVERRIDE), which the worker puts before the chain's pin"
	}
	pin, why := chainPin(env)
	if why != "" {
		if source == "chain" {
			return true, fmt.Sprintf("%s is the chain's pin as the judge task read it at its start (%s now)", model, why)
		}
		return false, fmt.Sprintf("the judge task judges with %s, its %s fallback, and %s: whether that is the model the chain pins is not known", model, source, why)
	}
	if pin == "" {
		return false, "the chain has no judge model in force (modelregistry current-models answers no judge): no model is the pinned one"
	}
	if pin == model {
		return true, model + " is the model the chain pins"
	}
	return false, fmt.Sprintf("the chain pins %s; the judge task judges with %s, which it resolved at its start (%s)", pin, model, source)
}

// judgeEngine is miner_selftest.py::judge_engine, the reading C10 makes: its state and what it measured, and
// the detail C11 judges the role from.
func judgeEngine(ctx context.Context, env Env, procRoot string) judgeDetail {
	d := judgeDetail{}
	done := func(state, measured string) judgeDetail {
		d.engineState, d.engineMeasured = state, measured
		return d
	}
	ep := strings.TrimRight(judgeEndpoint(env), "/")
	d.endpoint = ep
	if ep == "" {
		return done(KO, "no judge endpoint (DENDRA_JUDGE_ENDPOINT)")
	}
	model, source, why := judgeWorkerModel(env, procRoot)
	whose := ""
	if model != "" {
		d.origin = "worker"
		whose = " -- the model the judge task resolved at its start"
	} else {
		var failed string
		model, source, failed = resolveJudgeModel(env)
		if failed != "" {
			return done(Unmeasured, "the model this identity judges with could not be resolved: "+failed)
		}
		d.origin, d.originWhy = "resolved now", why
		whose = " -- the model a worker started now would judge with; the judge task's own was not read (" + why + ")"
	}
	d.model, d.source = model, source
	code, body, err := httpGet(ctx, ep+"/api/tags", nil, 15*time.Second)
	answered := err == nil
	d.answered = &answered
	if err != nil {
		return done(KO, fmt.Sprintf("the judge engine %s does not answer (%v)", ep, err))
	}
	if code != 200 {
		return done(Unmeasured, fmt.Sprintf("the judge engine %s answered HTTP %d to /api/tags", ep, code))
	}
	v, err := decodeBody(body)
	var ms []any
	listed := false
	if doc, ok := v.(map[string]any); err == nil && ok {
		raw, present := doc["models"]
		if !present {
			ms, listed = nil, true
		} else {
			ms, listed = raw.([]any)
		}
	}
	if !listed {
		return done(Unmeasured, fmt.Sprintf("the judge engine %s answered /api/tags without a list of models", ep))
	}
	names := map[string]bool{}
	for _, m := range ms {
		if row, ok := m.(map[string]any); ok {
			for _, k := range []string{"name", "model"} {
				if s := pyStr(row[k]); truthy(row[k]) && s != "" {
					names[s] = true
				}
			}
		}
	}
	d.names, d.namesRead = names, true
	want := []string{model}
	if !strings.Contains(model, ":") {
		want = append(want, model+":latest")
	}
	for _, w := range want {
		if names[w] {
			if d.origin == "worker" {
				p, pw := pinReading(env, model, source)
				d.pinned, d.pinnedWhy = &p, pw
			}
			return done(OK, fmt.Sprintf("%s holds %s (%s)%s", ep, model, source, whose))
		}
	}
	return done(KO, fmt.Sprintf("%s does not hold %s (%s)%s: %d model(s) there", ep, model, source, whose, len(names)))
}

// judgeRole is miner_selftest.py::judge_role: the judge role this identity declares (active, mute, off or
// unknown) and why. workers is the set of the tasks running, nil when none could be read; both readings are
// made only when the role is requested. Mute wins over unknown, and active needs every part read.
func judgeRole(env Env, workers func() map[string]bool, engine func() judgeDetail) (string, string) {
	if env["DENDRA_MINER_JUDGE"] == "?" {
		return "unknown", "the judge role is unread"
	}
	if env.Get("DENDRA_MINER_JUDGE", "0") != "1" {
		return "off", "the judge role is not requested (DENDRA_MINER_JUDGE is not 1)"
	}
	var mute, unread []string
	seen := workers()
	dead := false
	if seen == nil {
		unread = append(unread, "no process could be read: whether the judge task runs is not known")
	} else if !seen[judgeTask] {
		dead = true
		mute = append(mute, "the judge task is not running")
	}
	d := engine()
	st, measured := d.engineState, d.engineMeasured
	own := d.origin == "worker"
	anyModel := d.endpoint == "" || (d.answered != nil && !*d.answered) || (d.namesRead && len(d.names) == 0)
	switch {
	case st == KO && (own || dead || anyModel):
		mute = append(mute, orText(measured, "the judge engine cannot serve a verdict"))
	case st == KO:
		unread = append(unread, orText(measured, "the judge engine lacks the model a worker started now would use"))
	case st != OK:
		unread = append(unread, orText(measured, "the judge engine was not read"))
	case !own:
		unread = append(unread, "the model the judge task judges with was not read ("+orText(d.originWhy, "no judge state")+
			"): the engine holding the one a worker started now would use says nothing of it")
	case d.pinned == nil || !*d.pinned:
		unread = append(unread, orText(d.pinnedWhy, "whether the model the judge task judges with is the chain's pin was not read"))
	}
	if len(mute) > 0 {
		return "mute", strings.Join(mute, "; ")
	}
	if len(unread) > 0 {
		return "unknown", strings.Join(unread, "; ")
	}
	return "active", "the judge task running; " + orText(measured, "the judge engine holds its model") + "; " + d.pinnedWhy
}

func (c *Ctx) judgeReading(ctx context.Context) judgeDetail {
	c.judgeOnce.Do(func() { c.judge = judgeEngine(ctx, c.Env, "/proc") })
	return c.judge
}

func c10JudgeEngine(ctx context.Context, c *Ctx) Result {
	d := c.judgeReading(ctx)
	return result("C10", Names["C10"], d.engineState, d.engineMeasured, "", "")
}

func c11JudgeRole(ctx context.Context, c *Ctx) Result {
	role, why := judgeRole(c.Env, func() map[string]bool { return runningTasks(c) }, func() judgeDetail {
		return c.judgeReading(ctx)
	})
	state := Unmeasured
	switch role {
	case "active", "off":
		state = OK
	case "mute":
		state = KO
	}
	return result("C11", Names["C11"], state, role+": "+why, "", "")
}

// runningTasks is the set of the tasks the state document says are running, nil when it was not read.
func runningTasks(c *Ctx) map[string]bool {
	doc, _ := c.heartbeat()
	if doc == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, t := range doc.Tasks {
		if t.Running {
			seen[t.Name] = true
		}
	}
	return seen
}

// JudgeRoleProbe is miner_selftest.py::judge_role_probe, `selftest --judge-role`: two lines, always, and nothing
// else on stdout; bounded where it runs (judgeRoleDeadline). A reading stopped by the bound, or one that fails,
// is unknown, never off. Exit 0 whenever the two lines are printed.
func JudgeRoleProbe(w io.Writer, opts Options, env Env, procRoot string) int {
	role, why := judgeRoleWithin(opts, env, procRoot, judgeRoleDeadline)
	switch role {
	case "active", "mute", "off", "unknown":
	default:
		role, why = "unknown", fmt.Sprintf("the reading returned a word that is not a role (%s)", quoteRepr(clip(role, 40)))
	}
	fmt.Fprintln(w, JudgeRoleLine+role)
	fmt.Fprintln(w, JudgeRoleWhyLine+clip(oneLine(why), 300))
	return ExitOK
}

func judgeRoleWithin(opts Options, env Env, procRoot string, bound time.Duration) (string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	type answer struct{ role, why string }
	ch := make(chan answer, 1)
	go func() {
		role, why := guarded(func() (string, string) {
			c := newCtx(opts, env, time.Now)
			return judgeRole(env, func() map[string]bool { return runningTasks(c) },
				func() judgeDetail { return judgeEngine(ctx, env, procRoot) })
		})
		if role == "" {
			role = "unknown"
		}
		ch <- answer{role, why}
	}()
	select {
	case a := <-ch:
		return a.role, a.why
	case <-ctx.Done():
		return "unknown", fmt.Sprintf("not read within %d s (the bound this reading keeps in the container)", int64(bound/time.Second))
	}
}
