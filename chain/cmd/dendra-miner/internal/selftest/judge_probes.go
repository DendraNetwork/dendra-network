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

// The host probes read the judge task from the daemon state. Bind the judge state to the process that wrote it.

// The lines of the two probes.
const (
	JudgeRoleLine      = "DENDRA_JUDGE_ROLE "
	JudgeRoleWhyLine   = "DENDRA_JUDGE_ROLE_WHY "
	JudgeModeLine      = "DENDRA_JUDGE_MODE "
	JudgeLoadedLine    = "DENDRA_JUDGE_LOADED "
	JudgeAbstainLine   = "DENDRA_JUDGE_MEMORY_ABSTENTIONS "
	JudgeMemoryWhyLine = "DENDRA_JUDGE_MEMORY_WHY "
)

// JudgeStateDefault is where the judge task writes its state.
const JudgeStateDefault = "/tmp/dendra-judge-state.json"

// DefaultJudgeModel must match the judge worker's compiled choice.
const DefaultJudgeModel = "qwen3:30b-a3b-instruct-2507-q4_K_M"

// A probe that reaches judgeRoleDeadline leaves the role unknown. It cannot establish that judging is off.
const judgeRoleDeadline = 60 * time.Second

// memoryGuardStage is the stage the juror names when its memory check refuses a load.
const memoryGuardStage = "memory-guard"

const judgeTask = "judge"

const judgeBinary = "dendra-miner"

var judgeModelSources = map[string]bool{"cli": true, "chain": true, "env": true, "default": true}

// JudgeStatePath returns DENDRA_JUDGE_STATE_FILE, else the default.
func JudgeStatePath(env Env) string { return env.Or("DENDRA_JUDGE_STATE_FILE", JudgeStateDefault) }

// ReadJudgeState returns the document or a reason it could not be read
// (an absent file, one that is not JSON, one that is not an object).
func ReadJudgeState(path string) (wire.Object, string) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, "no judge state at " + path
	}
	if err != nil {
		return nil, "judge state unreadable at " + path
	}
	if !utf8.Valid(b) {
		return nil, "judge state unreadable at " + path + " (invalid UTF-8)"
	}
	v, err := decode(b)
	if err != nil {
		return nil, "judge state unreadable at " + path + " (invalid JSON)"
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, "judge state at " + path + " is not a JSON object"
	}
	return d, ""
}

// MemoryAbstentions counts abstentions attributed to the memory guard.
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

// judgeMemoryFacts returns the mode, whether the model is loaded, the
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

// guarded turns a panic during a read into a failed reading with an empty word.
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

// JudgeMemoryProbe always emits four lines. Use unknown and ? for failed readings.
// Exit code zero means the report was printed.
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

func orText(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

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

// procStartTime returns field 22 of a /proc/<pid>/stat line, counted after the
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

// Check both the executable and start time because the judge state file can outlive its process.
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

// chainPin returns the judge model in force ("" when none is), or why it was not read.
func chainPin(env Env) (string, string) {
	rc, out, stderr := dendrad(currentModelsArgs(env)...)
	if rc == nil || *rc != 0 {
		code := "unknown"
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
		return "", "the judge model id is not a string"
	}
	return strings.TrimSpace(s), ""
}

// resolveJudgeModel tries the explicit choice, chain pin, DENDRA_JUDGE_MODEL_ID and default in order.
func resolveJudgeModel(env Env) (model, source, failed string) {
	if explicit := strings.TrimSpace(env.Get("DENDRA_JUDGE_MODEL_OVERRIDE", "")); explicit != "" {
		return explicit, "cli", ""
	}
	id, why := chainPin(env)
	if why != "" {
		return "", "", why
	}
	if id != "" {
		return id, "chain", ""
	}
	if e := strings.TrimSpace(env.Get("DENDRA_JUDGE_MODEL_ID", "")); e != "" {
		return e, "env", ""
	}
	return DefaultJudgeModel, "default", ""
}

// pinReading checks the running model against the chain pin. An explicit override counts as pinned.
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

// judgeEngine reports the state and measurements used by C10, and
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
				if s := wire.Text(row[k]); s != "" {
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

// Report the role this identity declared on chain.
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

// JudgeRoleProbe prints the two lines parsed by the capacity sender.
func JudgeRoleProbe(w io.Writer, opts Options, env Env, procRoot string) int {
	role, why := judgeRoleWithin(opts, env, procRoot, judgeRoleDeadline)
	switch role {
	case "active", "mute", "off", "unknown":
	default:
		role, why = "unknown", fmt.Sprintf("the reading returned a word that is not a role (%q)", clip(role, 40))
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
