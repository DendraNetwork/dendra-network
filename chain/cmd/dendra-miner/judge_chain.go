package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

var judgeJobID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var judgeNotFound = regexp.MustCompile(`rpc error: code = NotFound\b`)

type judgeJob struct {
	id, primary, state string
	height             int
	disputed, resolved bool
}

func firstField(d object, names ...string) any {
	for _, name := range names {
		if value, ok := d[name]; ok {
			return value
		}
	}
	return nil
}

func (c *chain) judgeJobs(flags ...string) ([]judgeJob, error) {
	return c.judgeJobsFrom(nil, flags...)
}

// judgeJobsFrom reads the job listing through shared, so that the reveal worker of the same process uses the same
// walk (jobwalk.Shared); a listing at a fixed height (flags) is never shared. A page that fails is asked for again,
// and an unread listing names dendrad's answer (jobwalk.Walk).
func (c *chain) judgeJobsFrom(shared *jobwalk.Shared, flags ...string) ([]judgeJob, error) {
	var jobs []judgeJob
	// The live voting pass needs the primary. A withdrawal at a fixed height
	// checks only the anchored committees for each disputed job.
	withdrawalSnapshot := len(flags) == 2 && flags[0] == "--height"
	walk := func() ([]object, error) {
		run := func(args ...string) (string, string, error) { return command("", args...) }
		return jobwalk.Walk(run, "list-job", append(append([]string{}, flags...), c.nodeFlags()...)...)
	}
	if len(flags) > 0 {
		shared = nil
	}
	pages, err := shared.Pages(strings.Join(c.nodeFlags(), " "), walk)
	if err != nil {
		return nil, err
	}
	for _, d := range pages {
		if d["job"] == nil && d["Job"] == nil && d["pagination"] == nil {
			return nil, errors.New("list-job page unreadable")
		}
		raw := firstField(d, "job", "Job")
		rows, ok := raw.([]any)
		if raw != nil && !ok {
			return nil, errors.New("list-job rows unreadable")
		}
		for _, item := range rows {
			job, err := judgeJobOf(obj(item), "list-job", withdrawalSnapshot)
			if err != nil {
				return nil, err
			}
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

// judgeJobOf reads one job row of x/jobs, from the listing (`from` list-job) or from get-job: its id, its state and
// the markers the pass reads in it, its primary (required on a dispute still open, except at a withdrawal's fixed
// height) and its dispute height.
func judgeJobOf(row object, from string, withdrawalSnapshot bool) (judgeJob, error) {
	id, _ := firstField(row, "job_id", "jobId").(string)
	state, _ := firstField(row, "state", "State").(string)
	if id == "" || state == "" {
		return judgeJob{}, fmt.Errorf("%s row unreadable", from)
	}
	var disputed, resolved bool
	for _, marker := range strings.Split(state, "+") {
		disputed = disputed || marker == "disputed"
		resolved = resolved || marker == "resolved"
	}
	primary, _ := firstField(row, "miner_id", "minerId").(string)
	if disputed && !resolved && !withdrawalSnapshot && !judgeJobID.MatchString(primary) {
		return judgeJob{}, errors.New("disputed job has no readable primary")
	}
	height, _ := pythonInt(firstField(row, "dispute_height", "disputeHeight"))
	return judgeJob{id: id, primary: primary, state: state, height: height, disputed: disputed && !resolved, resolved: resolved}, nil
}

// judgeSeatsRecheck is how long a chain or a dendrad that does not know JudgeSeats is left alone before it is asked
// again: the query arrives with an upgrade of the chain, and asking on every pass of 4 s would be one more call each.
const judgeSeatsRecheck = 10 * time.Minute

// judgeSeatsUnknown is what dendrad prints when the query is not known, from the shipped code: a dendrad built before
// it (cobra: `unknown command "judge-seats" for "dendrad query jobs"`), a chain that does not route it over the
// CometBFT RPC (cosmos-sdk baseapp/abci.go::Query: "unknown query path", which client/query.go::sdkErrorToGRPCError
// gives as codes.Unknown), or over gRPC (grpc-go server.go: codes.Unimplemented, "unknown method JudgeSeats").
var judgeSeatsUnknown = regexp.MustCompile(`unknown command "judge-seats"|unknown query path|code = Unimplemented\b`)

// errJudgeSeatsUnknown says that the chain or the local dendrad does not know the JudgeSeats query.
var errJudgeSeatsUnknown = errors.New("JudgeSeats is not known here")

// judgeSeatJobs is the jobs this identity holds an open seat on, from the JudgeSeats query (chain branch of the
// judges: x/jobs/keeper/query_judge_seats.go, proto/dendra/jobs/v1/query.proto; autocli command `query jobs
// judge-seats [miner_id] --start-after <next_key>`), each job read once with get-job so that the pass sees the same
// row as from the listing. The kit holds no generated client for the query: it goes through dendrad's autocli, so a
// dendrad built before the query answers errJudgeSeatsUnknown, like a chain that does not route it. The answer is
// all the seats or an error: a page that does not read, a seat that names no job, a page key that does not move, or a
// seated job that does not read. A job gone since its seat was listed (NotFound) is left out, as the query itself
// leaves out a job that is gone or resolved.
func (c *chain) judgeSeatJobs() ([]judgeJob, error) {
	var ids []string
	seen := map[string]bool{}
	key := ""
	for page := 1; ; page++ {
		if page > jobwalk.MaxPages {
			return nil, fmt.Errorf("judge-seats unreadable: more than %d pages", jobwalk.MaxPages)
		}
		args := []string{"query", "jobs", "judge-seats", "--output", "json"}
		if key != "" {
			args = append(args, "--start-after", key)
		}
		out, stderr, err := command("", append(append(args, c.nodeFlags()...), "--", c.ID)...)
		if err != nil {
			if judgeSeatsUnknown.MatchString(stderr) {
				return nil, errJudgeSeatsUnknown
			}
			return nil, fmt.Errorf("judge-seats unreadable: page %d: %s", page, chaincli.Cause(err, stderr))
		}
		d, err := parse([]byte(out))
		if err != nil {
			return nil, fmt.Errorf("judge-seats unreadable: page %d is not a JSON object", page)
		}
		// The block the answer reads is never 0 on a chain that answers: a page without it is not an answer.
		if h, ok := heightValue(d["height"]); !ok || h <= 0 {
			return nil, fmt.Errorf("judge-seats unreadable: page %d carries no height", page)
		}
		raw := d["seats"]
		rows, ok := raw.([]any)
		if raw != nil && !ok {
			return nil, fmt.Errorf("judge-seats unreadable: page %d seats are not a list", page)
		}
		for _, item := range rows {
			id, _ := firstField(obj(item), "job_id", "jobId").(string)
			if !judgeJobID.MatchString(id) {
				return nil, fmt.Errorf("judge-seats unreadable: page %d has a seat that names no job", page)
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		rawKey := firstField(d, "next_key", "nextKey")
		next, ok := rawKey.(string)
		if rawKey != nil && !ok {
			return nil, fmt.Errorf("judge-seats unreadable: page %d key is not a string", page)
		}
		if next == "" {
			break
		}
		if next == key {
			return nil, fmt.Errorf("judge-seats unreadable: page %d names its own key %q as the next page", page, next)
		}
		key = next
	}
	jobs := make([]judgeJob, 0, len(ids))
	for _, id := range ids {
		d, absent, err := c.judgeRead("get-job", id)
		if err != nil {
			return nil, fmt.Errorf("judge-seats: get-job %s unreadable: %v", id, err)
		}
		if absent {
			continue
		}
		job, err := judgeJobOf(obj(firstField(d, "job", "Job")), "get-job", false)
		if err != nil {
			return nil, fmt.Errorf("judge-seats: %v", err)
		}
		if job.id != id {
			return nil, fmt.Errorf("judge-seats: get-job %s answered the job %q", id, job.id)
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// listJobs is the jobs a judge pass looks at. It is the one place the pass learns its seats. The JudgeSeats query
// gives the jobs this identity is seated on (judgeSeatJobs); a chain or a dendrad that does not know it is answered
// by the walk of the whole listing, read once for the judge and the reveal worker of this process (w.walks, its
// pages replayed by jobwalk.Walk), and is asked again judgeSeatsRecheck later. A JudgeSeats that the chain knows but
// that does not read also gives the walk, for this pass only, and its cause is printed once until it changes.
//
// With the seats, a job this identity holds no seat on is not looked at: the ledger counts no "not-seated" for it,
// and the reveal worker walks the listing on its own.
func (w *judgeWorker) listJobs() ([]judgeJob, error) {
	return w.takeList(w.askList(time.Now().Before(w.seatsOff)))
}

// jobList is what the chain answered to one listJobs. seatsAsked: JudgeSeats was asked, and seatsErr is why it gave
// nothing.
type jobList struct {
	jobs       []judgeJob
	err        error
	seatsAsked bool
	seatsErr   error
}

// askList reads the list and changes nothing in the worker: relist runs it beside the sealed duties.
func (w *judgeWorker) askList(walk bool) jobList {
	l := jobList{seatsAsked: !walk}
	if l.seatsAsked {
		if l.jobs, l.seatsErr = w.chain.judgeSeatJobs(); l.seatsErr == nil {
			return l
		}
	}
	l.jobs, l.err = w.chain.judgeJobsFrom(w.walks)
	return l
}

// takeList notes what a list says about JudgeSeats and when it was read, and gives its jobs.
func (w *judgeWorker) takeList(l jobList) ([]judgeJob, error) {
	w.listed = time.Now()
	err := l.seatsErr
	switch {
	case !l.seatsAsked:
	case err == nil:
		w.seatsCause = ""
	case errors.Is(err, errJudgeSeatsUnknown):
		w.seatsOff = w.listed.Add(judgeSeatsRecheck)
		if w.seatsCause != err.Error() {
			w.seatsCause = err.Error()
			fmt.Printf("[judge] %s: the chain or dendrad does not answer JudgeSeats yet, the job list is walked (asked again in %s)\n", w.chain.ID, judgeSeatsRecheck)
		}
	default:
		if w.seatsCause != err.Error() {
			w.seatsCause = err.Error()
			fmt.Printf("[judge] %s: JudgeSeats did not read (%v), the job list is walked for this pass\n", w.chain.ID, err)
		}
	}
	return l.jobs, l.err
}

func (c *chain) judgeRead(sub, key string, flags ...string) (object, bool, error) {
	args := append(append([]string{"query", "jobs", sub, "--output", "json"}, flags...), c.nodeFlags()...)
	out, stderr, err := command("", append(args, "--", key)...)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && (sub != "get-commit" || exit.ExitCode() == 1) && judgeNotFound.MatchString(stderr) {
			return nil, true, nil
		}
		return nil, false, err
	}
	d, err := parse([]byte(out))
	return d, false, err
}

// judgeSeatsState is the state of a job's seats for the judging loop, from this judge's answers on its two juries
// (judgeSeatOn): the audit jury's, as before the redo jury was read, except that a seat on the redo jury makes it
// "seated". judgeWorker.watchSeats keeps the answers and reads again those that are not definite.
func judgeSeatsState(audit, redo string) string {
	switch {
	case audit == "seated" || redo == "seated":
		return "seated"
	case audit == "unknown":
		return "unknown"
	}
	return audit
}

// judgeSeatOn reads one seat: seated, not-seated, no-jury or unknown, and the jury's anchoring height when the jury
// reads and the height does (0 otherwise), whether the seat is held or not.
func (c *chain) judgeSeatOn(id string, redo bool) (string, int64) {
	var flags []string
	if redo {
		flags = []string{"--redo"}
	}
	d, absent, err := c.judgeRead("audit-committee", id, flags...)
	switch {
	case err != nil:
		return "unknown", 0
	case absent:
		return "no-jury", 0
	}
	at, _ := heightValue(firstField(d, "anchored_height", "anchoredHeight"))
	raw, present := d["members"]
	if !present {
		for k := range d {
			if k != "anchored_height" && k != "anchoredHeight" {
				return "unknown", 0
			}
		}
		return "not-seated", at
	}
	members, ok := raw.([]any)
	if !ok {
		return "unknown", 0
	}
	for _, member := range members {
		if strings.TrimSpace(text(member)) == c.ID {
			return "seated", at
		}
	}
	return "not-seated", at
}

func (c *chain) judgeCommitFields(key string) (object, error) {
	d, absent, err := c.judgeRead("get-commit", key)
	if absent || err != nil {
		return nil, err
	}
	commit := obj(d["commit"])
	if commit == nil {
		return nil, errors.New("commit unreadable")
	}
	fields := object{}
	for _, field := range []struct {
		key     string
		aliases []string
		exact   bool
	}{
		{"prompt", []string{"promptCommit", "prompt_commit"}, false},
		{"result", []string{"result", "resultCommit", "result_commit", "value"}, false},
		// The answer hash and the weights it was computed under (F15), read as the chain stores them: the juror
		// recomputes the hash on the weights_hash bytes the commit carries (judge.go::judgePrompt).
		{"answer_hash", []string{"answer_hash", "answerHash"}, true},
		{"weights_hash", []string{"weights_hash", "weightsHash"}, true},
	} {
		fields[field.key] = ""
		for _, alias := range field.aliases {
			if value, ok := commit[alias]; ok {
				s, ok := value.(string)
				if !ok {
					return nil, errors.New("commit field is not a string")
				}
				if !field.exact {
					s = strings.TrimSpace(s)
				}
				fields[field.key] = s
				break
			}
		}
	}
	return fields, nil
}

func (c *chain) judgeRoot(key string) (string, error) {
	fields, err := c.judgeCommitFields(key)
	return text(fields["result"]), err
}

func openJudgeIdentity(id, dir string) (chain, []byte, error) {
	runner, err := chaincli.NewRunner()
	if err != nil {
		return chain{}, nil, err
	}
	chaincli.Use(runner)
	keydir := os.Getenv("DENDRA_KEYRING_DIR")
	if keydir == "" {
		keydir = env("DENDRA_HOME", dir)
	}
	backend, pass, err := resolveKeyring(keydir)
	if err != nil {
		return chain{}, nil, err
	}
	c := chain{chaincli.Chain{ID: id, KeyDir: keydir, Backend: backend, Pass: pass, Node: os.Getenv("DENDRA_NODE"), Home: os.Getenv("DENDRA_HOME")}}
	served := ""
	out, stderr, statusErr := command("", append([]string{"status"}, c.nodeFlags()...)...)
	if statusErr == nil {
		for _, candidate := range append([]string{out + stderr}, strings.Split(out+stderr, "\n")...) {
			status, err := parse([]byte(candidate))
			if err != nil {
				continue
			}
			for _, field := range []string{"node_info", "NodeInfo"} {
				served = strings.TrimSpace(text(obj(status[field])["network"]))
				if served != "" {
					break
				}
			}
			if served != "" {
				break
			}
		}
	}
	if c.ChainID, err = chaincli.PinChainID(os.Getenv("DENDRA_CHAIN_ID"), served); err != nil {
		return c, nil, err
	}
	sk, err := loadSecret(filepath.Join(dir, id+".sk"), pass, "dendra-sk", "")
	if err != nil {
		return c, nil, err
	}
	if len(sk) != 32 {
		clear(sk)
		return c, nil, errors.New("invalid encryption key length")
	}
	return c, sk, nil
}

// judgeModel picks the judge model in this order: the command line, the judge model in force on the chain
// (`x/modelregistry/keeper/is_active.go::CurrentOfKind`, read through `query modelregistry current-models`),
// DENDRA_JUDGE_MODEL_ID, the compiled default. The model in force is the one a job opened now would be
// frozen on; a job opened earlier keeps its own (`judge_model_id` on the job), which the per-job reader
// of the kit owns. An unreadable answer is an error, never an absence.
func (c *chain) judgeModel(explicit string) (string, string, error) {
	if explicit != "" {
		return explicit, "cli", nil
	}
	d, err := c.read("query", "modelregistry", "current-models", "0", "--output", "json")
	if err != nil {
		return "", "", err
	}
	if raw, present := d["judge"]; present && raw != nil {
		judge := obj(raw)
		if judge == nil {
			return "", "", errors.New("current models unreadable: judge is not an object")
		}
		model := obj(judge["model"])
		if model == nil {
			return "", "", errors.New("current models unreadable: judge has no model")
		}
		s, ok := model["id"].(string)
		if !ok {
			return "", "", errors.New("judge model id is not a string")
		}
		if s = strings.TrimSpace(s); s != "" {
			return s, "chain", nil
		}
	}
	if s := strings.TrimSpace(os.Getenv("DENDRA_JUDGE_MODEL_ID")); s != "" {
		return s, "env", nil
	}
	return defaultJudgeModel, "default", nil
}

func (c *chain) judgeInclusion(broadcast object) object {
	hash := text(broadcast["txhash"])
	if !hashPattern.MatchString(hash) {
		return nil
	}
	for range 24 {
		d, err := c.read("query", "tx", hash, "--output", "json")
		h, ok := uintValue(d["height"])
		if err == nil && strings.EqualFold(text(d["txhash"]), hash) && ok && h > 0 && h <= 0x7fffffffffffffff {
			return d
		}
		time.Sleep(2 * time.Second)
	}
	return nil
}

// postVerdict sends a verdict in the open, for an audit jury anchored before `sealed_verdicts` was armed; a
// sealed jury goes through judge_sealed.go.
func (w *judgeWorker) postVerdict(jobID string, vote judgeTruth) (string, string) {
	v, err := judgeCommit(vote)
	if err != nil {
		return "unconfirmed", err.Error()
	}
	// A verdict carries the kit too: the chain's kit floor applies to every commit (presence.CommitKitFlags).
	flags := append(w.modelFlags(), presence.CommitKitFlags(w.kit)...)
	return w.chain.anchorCommit([]string{w.verdictKey(jobID), v, v, "verdict"}, flags)
}

// anchorCommit sends one create-commit and reads its fate: "anchored", "already-set" (the key holds a commit), or
// "unconfirmed" / "refused" with the detail.
func (c *chain) anchorCommit(pos, flags []string) (string, string) {
	out, err := c.judgeTx("create-commit", pos, flags)
	if err != nil {
		return "unconfirmed", err.Error()
	}
	d, code, ok := transaction(out)
	if !ok {
		return "unconfirmed", "broadcast unreadable: " + sealedClip(strings.TrimSpace(out), 300)
	}
	phase := "broadcast"
	if code == 0 {
		phase = "block"
		d = c.judgeInclusion(d)
		if d == nil {
			return "unconfirmed", "broadcast accepted, inclusion not seen within the wait"
		}
		code, ok = zeroUint(d, "code")
		if !ok || code > 0xffffffff {
			return "unconfirmed", "included, execution code unreadable"
		}
		if code == 0 {
			return "anchored", ""
		}
	}
	raw := text(d["raw_log"])
	if strings.Contains(raw, "index already set") {
		return "already-set", raw
	}
	if phase == "broadcast" {
		for _, reason := range []string{"account sequence mismatch", "tx already exists in cache", "mempool is full"} {
			if strings.Contains(raw, reason) {
				return "unconfirmed", raw
			}
		}
	}
	return "refused", fmt.Sprintf("%s (code=%d, at %s)", raw, code, phase)
}

func (c *chain) judgeTx(sub string, pos, flags []string) (string, error) {
	out, err := c.txRetry(sub, pos, flags, judgeSequenceMismatch)
	// Verdicts keep reading the broadcast and checking the existing commit or seat.
	if _, failed := err.(*chaincli.TxProcessError); failed {
		err = nil
	}
	return out, err
}

func judgeSequenceMismatch(out string) bool {
	d, code, ok := transaction(out)
	return ok && code != 0 && strings.Contains(text(d["raw_log"]), "account sequence mismatch")
}

func (c *chain) judgeAdjudicate(id string) (string, string) {
	out, err := c.txRetry("adjudicate-dispute", nil, []string{"--job-id", id}, judgeSequenceMismatch)
	d, code, ok := transaction(out)
	if !ok {
		if err != nil {
			return "unconfirmed", err.Error()
		}
		return "unconfirmed", "broadcast unreadable"
	}
	if code == 0 {
		d = c.judgeInclusion(d)
		code, ok = zeroUint(d, "code")
		if d == nil || !ok || code > 0xffffffff {
			return "unconfirmed", "execution not confirmed at block"
		}
		if code == 0 {
			return "ok", ""
		}
	}
	raw := text(d["raw_log"])
	state, detail := "failed", fmt.Sprintf("%s (code=%d)", raw, code)
	for _, hint := range []string{"window", "quorum", "not disputed", "already", "resolved",
		"too early", "pending", "not yet", "defer", "does not conclude", "will decide", "no open dispute", "carries no stake"} {
		if strings.Contains(strings.ToLower(raw), hint) {
			state, detail = "deferred", raw
			break
		}
	}
	// A failed process can put a broadcast-shaped document on stderr.
	if _, failed := err.(*chaincli.TxProcessError); failed {
		detail = err.Error()
	}
	return state, detail
}
