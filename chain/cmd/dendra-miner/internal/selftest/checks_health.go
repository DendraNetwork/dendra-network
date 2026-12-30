package selftest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// dendradCallBound accounts for one chain call in the staleness check.
const dendradCallBound = 600

// MaxAgeS is the maximum age of the daemon heartbeat.
func MaxAgeS(env Env) (int64, error) {
	raw := env.Get("OLLAMA_TIMEOUT", "600")
	t, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || t < 0 || t > math.MaxInt64/2 {
		return 0, fmt.Errorf("invalid OLLAMA_TIMEOUT=%q", raw)
	}
	return 2 * max(dendradCallBound, t), nil
}

func processMaxAge() int64 {
	env := Env{}
	if timeout, set := os.LookupEnv("OLLAMA_TIMEOUT"); set {
		env["OLLAMA_TIMEOUT"] = timeout
	}
	b, err := MaxAgeS(env)
	if err != nil {
		panic(crash{err.Error()})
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

const (
	JudgeMemoryKey      = "judge_memory"
	JudgeDeclarationKey = "judge_declaration"
	JournalErrorKey     = "journal_error"
)

// c9Processes checks supervised tasks against the service switches. Capacity always runs.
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
			"capacity": payNote}
		var parts []string
		for _, w := range missing {
			parts = append(parts, w+": "+costs[w])
		}
		return result(id, name, KO, "not running: "+strings.Join(missing, ", "),
			strings.Join(parts, "; ")+". The process stays up: only the daemon stops it",
			slotCompose()+"restart miner, then "+slotCompose()+"logs --tail 80 miner")
	}
	running := strings.Join(expected, ", ") + " running"
	if daemon == nil || daemon.IsZero() {
		return result(id, name, Unmeasured, running+"; the daemon's beat carries no readable time", "", "")
	}
	age := int64(c.now().Sub(*daemon) / time.Second)
	bound := processMaxAge()
	if age > bound {
		return result(id, name, KO, fmt.Sprintf("%s, but the daemon's heartbeat is %d s old", running, age),
			fmt.Sprintf("the heartbeat is older than its %d-second limit", bound),
			slotCompose()+"logs --tail 80 miner, then "+slotCompose()+"restart miner")
	}
	jobs := block(doc, "jobs")
	je := wire.Obj(jobs[JournalErrorKey])
	if path := wire.Text(je["path"]); path != "" {
		jwhy := orText(wire.Text(je["why"]), "no reason given")
		if je["kind"] == "write" {
			return result(id, name, KO, fmt.Sprintf("%s, but the commitment journal %s cannot be written (%s): no job is served", running, path, jwhy),
				"the daemon journals each commitment before it deposits the answer, and deposits nothing it could not journal",
				"free the disk or make the miner-keys volume writable ("+hostcmd.Docker("system df")+" shows what Docker holds). "+
					"the daemon serves again at its next pass")
		}
		return result(id, name, KO, fmt.Sprintf("%s, but the commitment journal %s is unreadable (%s): no job is served", running, path, jwhy),
			"the daemon never reads an unreadable journal as empty, since a commitment is never guessed",
			fmt.Sprintf("move it aside with "+hostcmd.Move(path, path+".unreadable")+", then run %srestart miner. A pending commitment in that journal will not be retried",
				slotCompose()))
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

// judgeMemoryBlock distinguishes a current reading, a missing block, stale data and an unreadable document.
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

// seatBlock reads the declaration and any available draw counts.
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

const (
	judgeMissedDrawsMaxCompiled  = 3
	jurorFreshnessBlocksCompiled = 51840
)

// judgeLimits returns (missed_max, window), nil when the params were not read.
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

// chainHeight returns C1's reading, or one more read of /status.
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

// BaselineEnv selects the file that preserves counters between full runs in the data volume.
const (
	BaselineEnv     = "DENDRA_SELFTEST_JUDGE_MEMORY_BASELINE"
	BaselineDefault = "/data/state/selftest-judge-memory.json"
)

type baseline struct {
	unloads, oom int64
	gateClosed   any
}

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

// since treats a counter below its baseline as evidence of a daemon restart.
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
		return fmt.Sprintf("%d MiB", n)
	}
	return "?"
}

func countText(v any) string {
	if n, ok := count(v); ok {
		return strconv.FormatInt(n, 10)
	}
	return "?"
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
				return "?"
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

// c12JudgeMemory reads the judge block of the state document.
func c12JudgeMemory(ctx context.Context, c *Ctx) Result {
	id, name := "C12", Names["C12"]
	doc, hbWhy := c.heartbeat()
	now := c.now()
	state, jm, why := judgeMemoryBlock(doc, now)
	restart := slotCompose() + "restart miner; then " + slotCompose() + "logs --tail 80 miner"
	switch {
	case state == "unreadable" && doc == nil:
		return result(id, name, Unmeasured, "the daemon's heartbeat was not read", hbWhy, "")
	case state == "unreadable":
		return result(id, name, Unmeasured, why, "the memory watch writes judge_memory into every heartbeat once the "+
			"judge role is on", restart)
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
	if s, ok := jm["settings_error"].(string); ok && strings.TrimSpace(s) != "" {
		faults = append(faults, fault{fmt.Sprintf("the judge's memory settings are written wrong (%s): no judge model "+
			"is loaded until they are fixed", clip(oneLine(s), 160)),
			"the juror abstains on every audit it is seated on, and " + drawnUntil,
			"correct the named setting and recreate the miner with the corrected configuration"})
	}
	if gateClosed {
		gateFaults, gateNotes, sinceHeight, err := c.closedGate(ctx, jm, base)
		if err != nil {
			return result(id, name, KO, err.Error(), "the judge container limit cannot be verified", hostcmd.Reinstall(""))
		}
		closedSince = sinceHeight
		faults = append(faults, gateFaults...)
		notes = append(notes, gateNotes...)
	}
	seatState, seat, _ := seatBlock(doc, now)
	var missedMax *int64
	unknown := ""
	if seatState == "declared" {
		var lwhy string
		missedMax, _, lwhy = c.judgeLimits()
		missed := *seat["missed_draws"]
		if missedMax == nil && missed > 0 {
			unknown = fmt.Sprintf("the chain's params were not read (%s), so whether %d missed draw(s) exclude this "+
				"judge is not known", lwhy, missed)
		}
		if missedMax != nil && missed >= *missedMax {
			faults = append(faults, fault{fmt.Sprintf("the chain no longer draws this judge: it was seated on %d "+
				"concluded audit(s) without an answer (judge_missed_draws_max %d)", missed, *missedMax),
				"it comes back when it answers an audit it is still seated on, or when it is declared again",
				"resolve the fault that keeps the judge from answering. Restart the miner and check the declaration in " +
					hostcmd.Miner("status --json")})
		}
	}
	if jm["footprint_source"] == "declared" {
		notes = append(notes, "the model's footprint is the figure declared for the judge model (its file and context "+
			"cache as the engine bench measured them), since the engine gives no context-cache metadata for it: an "+
			"estimate until a load measures it")
	}
	note := ""
	if !c.Opts.Quick && !baselineWrite(path, unloads, oom, closedSince, now) {
		note = " The counters of this run could not be kept in " + path + ": the next run counts from the daemon's start."
	}
	sinceText := "since the daemon started (no earlier full self-test in this container)"
	if base != nil {
		sinceText = "since the last full self-test"
	}
	line := judgeMemoryLine(jm) + "; " + seatLine(seatState, seat, missedMax)
	if dUnloads != 0 || dOOM != 0 {
		faults = append([]fault{{fmt.Sprintf("%d emergency unload(s) and %d out-of-memory error(s) %s", dUnloads, dOOM,
			sinceText),
			"the memory watch took the judge's model out of memory because the machine ran short, or the engine was " +
				"killed loading it: the guard worked, and the machine is still short of room for the judge",
			"check the guard counters with " + hostcmd.Miner("selftest --judge-memory") +
				" and give the judge more memory"}}, faults...)
	}
	if len(faults) > 0 {
		return memoryFailure(line, faults, notes, note)
	}
	if unknown != "" {
		return result(id, name, Unmeasured, line+"; no emergency unload or out-of-memory error "+sinceText, unknown+note,
			"check the judge declaration in "+hostcmd.Miner("status --json"))
	}
	if _, ok := number(jm["psi_some_avg10"]); !ok {
		notes = append([]string{"this kernel gives no memory pressure reading, so two of the unload triggers are off"},
			notes...)
	}
	if gateClosed {
		notes = append([]string{"the gate is closed: the guard holds the judge's model out until room returns, and an " +
			"audit it cannot judge meanwhile is an abstention for memory, not a fault"}, notes...)
	}
	reason := strings.Join(notes, "; ")
	return result(id, name, OK, line+"; no emergency unload or out-of-memory error "+sinceText, reason+note, "")
}

func (c *Ctx) closedGate(ctx context.Context, jm wire.Object, base *baseline) ([]fault, []string, *int64, error) {
	var faults []fault
	var notes []string
	var closedSince *int64
	fp, fpOK := count(jm["footprint_mb"])
	limit, err := judgerole.ContainerLimitMB(func(name string) string { return c.Env[name] })
	if err != nil && c.Env["DENDRA_JUDGE_MEMORY"] != "" {
		return nil, nil, nil, err
	}
	if fpOK && limit != nil && fp > *limit {
		faults = append(faults, fault{fmt.Sprintf("the gate is closed and cannot open by itself: the model (%d MiB) "+
			"is larger than the judge container's memory limit (%d MiB)", fp, *limit),
			"no amount of free memory changes this; the judge answers no audit and " + drawnUntil,
			"give the machine more memory or review the memory settings with " + hostcmd.Reinstall("")})
	} else if jm["footprint_source"] == "file" && fpOK {
		faults = append(faults, fault{fmt.Sprintf("the gate is closed and cannot open by itself: the model's "+
			"footprint is known only as a lower bound (its file, %d MiB), since the engine gives no context-cache "+
			"metadata for it and no figure is declared for it", fp),
			"the gate never lets a load through on a lower bound, so no load can measure the model; the judge answers no " +
				"audit and " + drawnUntil,
			"check the judge's memory gate with " + hostcmd.Miner("selftest --judge-memory") +
				" and verify the configured judge model"})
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
			faults = append(faults, fault{fmt.Sprintf("the gate has been closed for %d blocks, beyond "+
				"judge_verdict_window_blocks (%d blocks, the longest time the chain draws a judge that does not answer)",
				*height-prevN, *window),
				"the room the model needs has not come back in that time",
				"give the judge enough memory to answer audits, then check its declaration in " + hostcmd.Miner("status --json")})
		}
	}
	return faults, notes, closedSince, nil
}

func memoryFailure(line string, faults []fault, notes []string, note string) Result {
	id, name := "C12", Names["C12"]
	var ms, rs, fs []string
	seen := map[string]bool{}
	for _, f := range faults {
		ms = append(ms, f.measured)
		rs = append(rs, strings.TrimSuffix(f.reason, ".")+".")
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
