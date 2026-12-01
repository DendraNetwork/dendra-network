package selftest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// dendradCallBound is modea/heartbeat.py::DENDRAD_CALL_BOUND_S, the bound the staleness rule assumes for one
// `dendrad` call.
const dendradCallBound = 600

// MaxAgeS is modea/heartbeat.py::max_age_s: how old the daemon's beat may be before the loop is called stuck,
// two of the longest single step it takes (one generation, OLLAMA_TIMEOUT, or one `dendrad` call). An
// OLLAMA_TIMEOUT that is not an integer is an error, as int() raises in the Python.
func MaxAgeS(env Env) (int64, error) {
	raw := env.Get("OLLAMA_TIMEOUT", "600")
	t, ok := pyIntText(raw)
	if !ok {
		return 0, fmt.Errorf("invalid literal for int() with base 10: %q", raw)
	}
	return 2 * max(dendradCallBound, t), nil
}

// processMaxAge is MaxAgeS of the process environment: modea/heartbeat.py::max_age_s reads os.environ, not
// the run's environment.
func processMaxAge() int64 {
	b, err := MaxAgeS(Env(envMap()))
	if err != nil {
		panic(crash{"ValueError: " + err.Error()})
	}
	return b
}

// block decodes one block of the state document, or nil when it is absent or not an object.
func block(doc *status.Document, name string) wire.Object {
	if doc == nil {
		return nil
	}
	raw, ok := doc.Blocks[name]
	if !ok {
		return nil
	}
	v, err := decode(raw)
	if err != nil {
		return nil
	}
	return wire.Obj(v)
}

// The keys the daemon writes into the state document for the self-test, the names of the Python heartbeat:
// blocks.jobs carries journal_error, commits_anchored and commits_refused; blocks.judge carries judge_memory
// and judge_declaration.
const (
	JudgeMemoryKey      = "judge_memory"
	JudgeDeclarationKey = "judge_declaration"
	JournalErrorKey     = "journal_error"
)

// c9Processes is miner_selftest.py::c9_processes on the state document: the processes are the supervisor's
// tasks, and the daemon's heartbeat is the daemon task's own beat. The tasks expected follow the switches
// of docker/entrypoint-services.sh, as the Python's do, and the capacity sender, which has no switch, is
// expected in every case (run_verb.go starts its task beside the daemon's).
func c9Processes(_ context.Context, c *Ctx) Result {
	id, name := "C9", Names["C9"]
	doc, why := c.heartbeat()
	if doc == nil {
		return result(id, name, Unmeasured, "no task could be read: the state document was not read", why, "")
	}
	expected := []string{"daemon"}
	if c.Env.Get("DENDRA_MINER_REVEAL", "1") == "1" {
		expected = append(expected, "reveal")
	}
	if c.Env.judgeOn() {
		expected = append(expected, "judge")
	}
	expected = append(expected, "capacity")
	tasks := map[string]bool{}
	var daemon *time.Time
	for _, t := range doc.Tasks {
		if t.Running {
			tasks[t.Name] = true
		}
		if t.Name == "daemon" {
			at := t.BeatAt
			daemon = &at
		}
	}
	var missing []string
	for _, w := range expected {
		if !tasks[w] {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		costs := map[string]string{"daemon": "no job is served",
			"reveal":   "a sampled job has no reveal to judge, so its fee stays held and this miner is neither paid nor slashed",
			"judge":    "this miner's jury seats stay mute",
			"capacity": "no signed capacity report is sent, and " + payNote}
		var parts []string
		for _, w := range missing {
			parts = append(parts, w+": "+costs[w])
		}
		return result(id, name, KO, "not running: "+strings.Join(missing, ", "),
			strings.Join(parts, "; ")+". The process stays up: only the daemon stops it",
			"docker compose -p dendra-miner restart miner; then docker compose -p dendra-miner logs --tail 80 miner")
	}
	running := strings.Join(expected, ", ") + " running"
	if daemon == nil || daemon.IsZero() {
		return result(id, name, Unmeasured, running+"; the daemon's beat carries no readable time", "", "")
	}
	age := int64(c.now().Sub(*daemon) / time.Second)
	bound := processMaxAge()
	if age > bound {
		return result(id, name, KO, fmt.Sprintf("%s, but the daemon's heartbeat is %d s old", running, age),
			fmt.Sprintf("the bound is %d s, two of the longest single step the loop takes (modea/heartbeat.py::max_age_s): the loop is not moving", bound),
			"docker compose -p dendra-miner logs --tail 80 miner; docker compose -p dendra-miner restart miner")
	}
	jobs := block(doc, "jobs")
	if je := wire.Obj(jobs[JournalErrorKey]); je != nil && truthy(je["path"]) {
		path := pyStr(je["path"])
		jwhy := "no reason given"
		if truthy(je["why"]) {
			jwhy = pyStr(je["why"])
		}
		if je["kind"] == "write" {
			return result(id, name, KO, fmt.Sprintf("%s, but the commitment journal %s cannot be written (%s): no job is served", running, path, jwhy),
				"the daemon journals each commitment before it deposits the answer, and deposits nothing it could not journal",
				"free the disk or make the miner-keys volume writable (docker compose -p dendra-miner exec miner df -h /data/keys); "+
					"the daemon serves again at its next pass")
		}
		return result(id, name, KO, fmt.Sprintf("%s, but the commitment journal %s is unreadable (%s): no job is served", running, path, jwhy),
			"the daemon never reads an unreadable journal as empty, since a commitment is never guessed",
			fmt.Sprintf("move it aside, then restart: docker compose -p dendra-miner exec miner mv %s %s.unreadable; "+
				"docker compose -p dendra-miner restart miner (a commitment it held whose anchoring was pending is not retried)", path, path))
	}
	notes := []string{}
	ca, okA := count(jobs["commits_anchored"])
	cr, okR := count(jobs["commits_refused"])
	if okA && okR {
		notes = append(notes, fmt.Sprintf("create-commit transactions since the daemon started: %d anchored, %d refused", ca, cr))
	}
	return result(id, name, OK, fmt.Sprintf("%s; heartbeat %d s old (bound %d s)", running, age, bound)+
		strings.Join(append([]string{""}, notes...), "; "), "", "")
}

// judgeMemoryBlock is miner_selftest.py::judge_memory_block on the state document's judge block:
// "read", "absent", "stale" (the block returned) or "unreadable".
func judgeMemoryBlock(doc *status.Document, now time.Time) (string, wire.Object, string) {
	if doc == nil {
		return "unreadable", nil, "the daemon's heartbeat was not read"
	}
	jb := block(doc, "judge")
	raw, ok := jb[JudgeMemoryKey]
	if !ok {
		return "absent", nil, "the daemon's heartbeat carries no judge_memory"
	}
	jm := wire.Obj(raw)
	if jm == nil {
		return "unreadable", nil, "judge_memory in the daemon's heartbeat is not an object"
	}
	at, ok := count(jm["at"])
	if !ok || at <= 0 {
		return "unreadable", nil, "judge_memory in the daemon's heartbeat carries no readable `at`"
	}
	age := max(0, int64(now.Sub(time.Unix(at, 0))/time.Second))
	if bound := processMaxAge(); age > bound {
		return "stale", jm, fmt.Sprintf("judge_memory was last written %d s ago (bound %d s): the memory watch is not moving", age, bound)
	}
	return "read", jm, ""
}

// envMap is the process environment.
func envMap() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// seatBlock is miner_selftest.py::judge_seat_block: "declared" (with its counts), "not_declared", "unread"
// or "stale".
func seatBlock(doc *status.Document, now time.Time) (string, map[string]*int64, string) {
	if doc == nil {
		return "unread", nil, "the daemon's heartbeat was not read"
	}
	blk := wire.Obj(block(doc, "judge")[JudgeDeclarationKey])
	if blk == nil {
		return "unread", nil, "the daemon's heartbeat carries no judge_declaration"
	}
	st := blk["state"]
	if st != "declared" && st != "not_declared" {
		why := fmt.Sprintf("the daemon's last state is %v", st)
		if s, ok := blk["why"].(string); ok && s != "" {
			why = s
		}
		return "unread", nil, clip(oneLine(why), 160)
	}
	at, ok := count(blk["at"])
	if !ok || at <= 0 {
		return "unread", nil, "judge_declaration carries no readable `at`"
	}
	age, bound := max(0, int64(now.Sub(time.Unix(at, 0))/time.Second)), processMaxAge()
	if age > bound {
		return "stale", nil, fmt.Sprintf("judge_declaration was last written %d s ago (bound %d s)", age, bound)
	}
	if st == "not_declared" {
		return "not_declared", nil, ""
	}
	fields := map[string]*int64{}
	if read := wire.Obj(blk["read"]); read != nil {
		for _, k := range []string{"declared_height", "last_verdict_height", "missed_draws"} {
			if n, ok := count(read[k]); ok {
				fields[k] = &n
			}
		}
	}
	if fields["missed_draws"] == nil {
		return "unread", nil, "judge_declaration holds no readable missed_draws"
	}
	return "declared", fields, ""
}

// The compiled limits of a declared judge, for a chain that posts none (miner_selftest.py:
// JUDGE_MISSED_DRAWS_MAX_COMPILED, JUROR_FRESHNESS_BLOCKS_COMPILED). The freshness is three days at the
// 5 s target interval of x/chaintime (keeper/miner_vitality.go::jurorFreshnessBlocks).
const (
	judgeMissedDrawsMaxCompiled  = 3
	jurorFreshnessBlocksCompiled = 51840
)

// judgeLimits is miner_selftest.py::_judge_limits: (missed_max, window), nil when the params were not read.
func (c *Ctx) judgeLimits() (*int64, *int64, string) {
	p, why := c.Params()
	if p == nil {
		return nil, nil, why
	}
	missed, err := paramInt(p, "judge_missed_draws_max")
	if err != nil {
		return nil, nil, clip(err.Error(), 160)
	}
	if missed == 0 {
		missed = judgeMissedDrawsMaxCompiled
	}
	window, err := paramInt(p, "judge_verdict_window_blocks")
	if err == nil && window == 0 {
		window, err = paramInt(p, "juror_freshness_blocks")
	}
	if err != nil {
		return nil, nil, clip(err.Error(), 160)
	}
	if window == 0 {
		window = jurorFreshnessBlocksCompiled
	}
	return &missed, &window, ""
}

// chainHeight is miner_selftest.py::_chain_height: C1's reading, or one more read of /status.
func (c *Ctx) chainHeight(ctx context.Context) *int64 {
	if _, h := c.readStatus(); h != nil {
		return h
	}
	if c.rpc == "" {
		return nil
	}
	st, err := rpcStatus(ctx, c.rpc)
	if err != nil {
		return nil
	}
	h, _ := statusFields(st)
	return h
}

// containerLimitMB is miner_selftest.py::_container_limit_mb.
func containerLimitMB(env Env) *int64 {
	v := strings.TrimFunc(env["DENDRA_JUDGE_MEM_LIMIT_MB"], pySpace)
	if v == "" || strings.Trim(v, "0123456789") != "" {
		return nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return &n
}

// BaselineEnv names the file of the counters the last full run kept; the default is in the data volume,
// where the Python keeps it in the container's /tmp (miner_selftest.py::JUDGE_MEMORY_BASELINE_DEFAULT).
const (
	BaselineEnv     = "DENDRA_SELFTEST_JUDGE_MEMORY_BASELINE"
	BaselineDefault = "/data/state/selftest-judge-memory.json"
)

type baseline struct {
	unloads, oom int64
	gateClosed   any
}

// baselineRead is miner_selftest.py::_baseline_read.
func baselineRead(path string) *baseline {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	v, err := decodeText(b)
	d := wire.Obj(v)
	if err != nil || d == nil {
		return nil
	}
	u, okU := count(d["unloads"])
	o, okO := count(d["oom_seen"])
	if !okU || !okO {
		return nil
	}
	return &baseline{u, o, d["gate_closed_height"]}
}

// since is miner_selftest.py::_since: a counter below its baseline belongs to a daemon that restarted.
func since(cur int64, base *int64) int64 {
	if base == nil || cur < *base {
		return cur
	}
	return cur - *base
}

func baselineWrite(path string, unloads, oom int64, gateClosed *int64, now time.Time) bool {
	doc := map[string]any{"unloads": unloads, "oom_seen": oom, "gate_closed_height": gateClosed, "at": now.Unix()}
	raw, err := json.Marshal(doc)
	if err != nil {
		return false
	}
	return wire.PrivateWrite(path, raw) == nil
}

func mb(v any) string {
	if n, ok := count(v); ok {
		return fmt.Sprintf("%d MB", n)
	}
	return "?"
}

func countText(v any) string {
	if n, ok := count(v); ok {
		return strconv.FormatInt(n, 10)
	}
	return "None"
}

func modeWord(jm wire.Object) string {
	if m, ok := jm["mode"].(string); ok && (m == "resident" || m == "on-demand") {
		return m
	}
	return "unknown"
}

func isoOf(v any) string {
	n, ok := count(v)
	if !ok || n == 0 {
		return "?"
	}
	return time.Unix(n, 0).UTC().Format("2006-01-02T15:04:05Z")
}

func number(v any) (float64, bool) {
	n, ok := v.(interface{ Float64() (float64, error) })
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

// judgeMemoryLine is miner_selftest.py::_judge_memory_line: what the block says, every field a reading or `?`.
func judgeMemoryLine(jm wire.Object) string {
	ceiling := "not set"
	if s, ok := jm["ceiling"].(string); ok && s != "" {
		ceiling = s
	}
	gate := "?"
	if g, ok := jm["gate"].(string); ok && (g == "open" || g == "closed") {
		gate = g
	}
	gateWhy := ""
	if s, ok := jm["gate_why"].(string); ok && s != "" {
		gateWhy = " (" + clip(oneLine(s), 160) + ")"
	}
	loaded := "?"
	if b, ok := jm["resident"].(bool); ok {
		loaded = map[bool]string{true: "yes", false: "no"}[b]
	}
	foot := mb(jm["footprint_mb"])
	if _, ok := count(jm["footprint_mb"]); ok {
		if src, ok := jm["footprint_source"].(string); ok {
			foot += " (" + src + ")"
		}
	}
	psi := "pressure not read"
	some, ok1 := number(jm["psi_some_avg10"])
	full, ok2 := number(jm["psi_full_avg10"])
	if ok1 && ok2 {
		psi = "pressure some/full avg10 " + strconv.FormatFloat(some, 'g', -1, 64) + "/" + strconv.FormatFloat(full, 'g', -1, 64)
	}
	return fmt.Sprintf("mode %s (ceiling %s) since %s; gate %s%s; model loaded: %s; footprint %s; memory available %s of %s; "+
		"swap used %s of %s; %s; unloads %s, out-of-memory %s", modeWord(jm), ceiling, isoOf(jm["mode_since"]), gate, gateWhy, loaded,
		foot, mb(jm["mem_available_mb"]), mb(jm["mem_total_mb"]), mb(jm["swap_used_mb"]), mb(jm["swap_total_mb"]), psi,
		countText(jm["unloads"]), countText(jm["oom_seen"]))
}

func seatLine(state string, fields map[string]*int64, missedMax *int64) string {
	switch state {
	case "declared":
		lim := "limit not read"
		if missedMax != nil {
			lim = fmt.Sprintf("the chain stops drawing it at %d", *missedMax)
		}
		opt := func(p *int64) string {
			if p == nil {
				return "None"
			}
			return strconv.FormatInt(*p, 10)
		}
		return fmt.Sprintf("seat: declared at height %s, last verdict at height %s, missed draws %d (%s)",
			opt(fields["declared_height"]), opt(fields["last_verdict_height"]), *fields["missed_draws"], lim)
	case "not_declared":
		return "seat: the chain holds no judge declaration for this identity"
	}
	return "seat: not read"
}

const drawnUntil = "the chain draws it until its missed draws reach judge_missed_draws_max or neither its last verdict nor its declaration is within judge_verdict_window_blocks"

type fault struct{ measured, reason, fix string }

// c12JudgeMemory is miner_selftest.py::c12_judge_memory on the state document's judge block.
func c12JudgeMemory(ctx context.Context, c *Ctx) Result {
	id, name := "C12", Names["C12"]
	doc, hbWhy := c.heartbeat()
	now := c.now()
	state, jm, why := judgeMemoryBlock(doc, now)
	restart := SLOT0Compose + "restart miner; then " + SLOT0Compose + "logs --tail 80 miner"
	switch {
	case state == "unreadable" && doc == nil:
		return result(id, name, Unmeasured, "the daemon's heartbeat was not read", hbWhy, "")
	case state == "unreadable":
		return result(id, name, Unmeasured, why, "the memory watch writes judge_memory into every heartbeat once the judge role is on", restart)
	case state == "absent":
		return result(id, name, Unmeasured, "the judge role is requested and the heartbeat carries no judge_memory",
			"a daemon older than the memory watch, or one that has not written it yet", restart)
	case state == "stale":
		return result(id, name, Unmeasured, why, "an old reading says nothing of the memory now", restart)
	}
	unloads, okU := count(jm["unloads"])
	oom, okO := count(jm["oom_seen"])
	if !okU || !okO {
		return result(id, name, Unmeasured, "judge_memory carries no readable unloads or oom_seen",
			"both are whole numbers in every block the memory watch writes; zero is a reading, absence is not", "")
	}
	path := c.Env.Or(BaselineEnv, BaselineDefault)
	base := baselineRead(path)
	var bu, bo *int64
	if base != nil {
		bu, bo = &base.unloads, &base.oom
	}
	dUnloads, dOOM := since(unloads, bu), since(oom, bo)
	gateClosed := jm["gate"] == "closed"
	var faults []fault
	var notes []string
	var closedSince *int64
	if s, ok := jm["settings_error"].(string); ok && strings.TrimFunc(s, pySpace) != "" {
		faults = append(faults, fault{fmt.Sprintf("the judge's memory settings are written wrong (%s): no judge model is loaded until they are fixed", clip(oneLine(s), 160)),
			"the juror abstains on every audit it is seated on, and " + drawnUntil,
			"correct the value in the kit's .env that the message names, then bash deploy/testnet-miner/judge.sh off and on, which recreates the miner with it"})
	}
	if gateClosed {
		fp, fpOK := count(jm["footprint_mb"])
		limit := containerLimitMB(c.Env)
		if fpOK && limit != nil && fp > *limit {
			faults = append(faults, fault{fmt.Sprintf("the gate is closed and cannot open by itself: the model (%d MB) is larger than the judge container's memory limit (%d MB)", fp, *limit),
				"no amount of free memory changes this; the judge answers no audit and " + drawnUntil,
				"re-run deploy/join.sh with the options this kit was set up with: it measures the machine again and writes the container's limit; or give the machine more memory"})
		} else if jm["footprint_source"] == "file" && fpOK {
			faults = append(faults, fault{fmt.Sprintf("the gate is closed and cannot open by itself: the model's footprint is known only as a lower bound (its file, %d MB), since the engine gives no context-cache metadata for it and no figure is declared for it", fp),
				"the gate never lets a load through on a lower bound, so no load can measure the model; the judge answers no audit and " + drawnUntil,
				"bash deploy/testnet-miner/judge.sh status shows the gate's reason; the kit declares figures for its default judge model (modea/memwatch.py, DECLARED_JUDGE_MODELS), so check which judge model this kit names (DENDRA_JUDGE_MODEL_ID in the kit's .env)"})
		}
		height := c.chainHeight(ctx)
		var prev any
		if base != nil {
			prev = base.gateClosed
		}
		prevN, prevOK := count(prev)
		if prevOK {
			closedSince = &prevN
		} else {
			closedSince = height
		}
		switch {
		case height == nil:
			notes = append(notes, "the chain's height was not read, so how long the gate has been closed is not judged")
		case prevOK:
			_, window, lwhy := c.judgeLimits()
			if window == nil {
				notes = append(notes, "how long the gate has been closed is not judged: the chain's params were not read ("+lwhy+")")
			} else if *height-prevN > *window {
				faults = append(faults, fault{fmt.Sprintf("the gate has been closed for %d blocks, beyond judge_verdict_window_blocks (%d blocks, the longest time the chain draws a judge that does not answer)", *height-prevN, *window),
					"the room the model needs has not come back in that time",
					"give the machine more memory, or run the judge on demand (re-run deploy/join.sh with DENDRA_JUDGE_MODE_CHOICE=on-demand); once the judge can answer, the miner declares it again by itself; by hand, bash deploy/testnet-miner/judge.sh off and, once its status says the chain holds no judge declaration, on: the judge is declared again"})
			}
		}
	}
	seatState, seat, _ := seatBlock(doc, now)
	var missedMax *int64
	unknown := ""
	if seatState == "declared" {
		var lwhy string
		missedMax, _, lwhy = c.judgeLimits()
		missed := *seat["missed_draws"]
		if missedMax == nil && missed > 0 {
			unknown = fmt.Sprintf("the chain's params were not read (%s), so whether %d missed draw(s) exclude this judge is not known", lwhy, missed)
		}
		if missedMax != nil && missed >= *missedMax {
			faults = append(faults, fault{fmt.Sprintf("the chain no longer draws this judge: it was seated on %d concluded audit(s) without an answer (judge_missed_draws_max %d)", missed, *missedMax),
				"it comes back when it answers an audit it is still seated on, or when it is declared again",
				"remove what keeps it from answering: once the judge can answer, the miner declares it again by itself, once per start of the miner; by hand, bash deploy/testnet-miner/judge.sh off, wait until its status says the chain holds no judge declaration, then bash deploy/testnet-miner/judge.sh on: the miner withdraws the declaration when it restarts off and declares the judge again when it restarts on, which clears the count; remove what keeps it from answering first, or the count starts over"})
		}
	}
	if jm["footprint_source"] == "declared" {
		notes = append(notes, "the model's footprint is the figure declared for the judge model (its file and context cache as the engine bench measured them), since the engine gives no context-cache metadata for it: an estimate until a load measures it")
	}
	note := ""
	if !c.Opts.Quick {
		var keep *int64
		if gateClosed {
			keep = closedSince
		}
		if !baselineWrite(path, unloads, oom, keep, now) {
			note = " The counters of this run could not be kept in " + path + ": the next run counts from the daemon's start."
		}
	}
	sinceText := "since the daemon started (no earlier full self-test in this container)"
	if base != nil {
		sinceText = "since the last full self-test"
	}
	line := judgeMemoryLine(jm) + "; " + seatLine(seatState, seat, missedMax)
	if dUnloads != 0 || dOOM != 0 {
		faults = append([]fault{{fmt.Sprintf("%d emergency unload(s) and %d out-of-memory error(s) %s", dUnloads, dOOM, sinceText),
			"the memory watch took the judge's model out of memory because the machine ran short, or the engine was killed loading it: the guard worked, and the machine is still short of room for the judge",
			"bash deploy/testnet-miner/judge.sh status shows what the guard counted; to keep the model out of memory between audits re-run deploy/join.sh with DENDRA_JUDGE_MODE_CHOICE=on-demand, or give the machine more memory"}}, faults...)
	}
	if len(faults) > 0 {
		var ms, rs, fs []string
		seen := map[string]bool{}
		for _, f := range faults {
			ms = append(ms, f.measured)
			if strings.HasSuffix(f.reason, ".") {
				rs = append(rs, f.reason)
			} else {
				rs = append(rs, f.reason+".")
			}
			if !seen[f.fix] {
				seen[f.fix] = true
				fs = append(fs, f.fix)
			}
		}
		reason := strings.Join(rs, " ")
		if len(notes) > 0 {
			reason += " " + strings.Join(notes, "; ")
		}
		return result(id, name, KO, strings.Join(ms, "; ")+"; "+line, reason+note, strings.Join(fs, "; "))
	}
	if unknown != "" {
		return result(id, name, Unmeasured, line+"; no emergency unload or out-of-memory error "+sinceText, unknown+note,
			"bash deploy/testnet-miner/judge.sh status")
	}
	reason := ""
	if gateClosed {
		reason = "the gate is closed: the guard holds the judge's model out until room returns, and an audit it cannot judge meanwhile is an abstention for memory, not a fault"
	}
	if _, ok := number(jm["psi_some_avg10"]); !ok {
		if reason != "" {
			reason += "; "
		}
		reason += "this kernel gives no memory pressure reading, so two of the unload triggers are off"
	}
	if reason != "" {
		reason = strings.Join(append([]string{reason}, notes...), "; ")
	} else {
		reason = strings.Join(notes, "; ")
	}
	return result(id, name, OK, line+"; no emergency unload or out-of-memory error "+sinceText, reason+note, "")
}
