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
	var jobs []judgeJob
	// The live voting pass needs the primary. A withdrawal at a fixed height
	// checks only the anchored committees for each disputed job.
	withdrawalSnapshot := len(flags) == 2 && flags[0] == "--height"
	pageKey := ""
	for range 400 {
		args := []string{"query", "jobs", "list-job", "--page-limit", "500", "--output", "json"}
		if pageKey != "" {
			args = append(args, "--page-key", pageKey)
		}
		d, err := c.read(append(args, flags...)...)
		if err != nil || len(d) == 0 {
			return nil, errors.New("list-job unreadable")
		}
		if d["job"] == nil && d["Job"] == nil && d["pagination"] == nil {
			return nil, errors.New("list-job page unreadable")
		}
		raw := firstField(d, "job", "Job")
		rows, ok := raw.([]any)
		if raw != nil && !ok {
			return nil, errors.New("list-job rows unreadable")
		}
		for _, item := range rows {
			row := obj(item)
			id, _ := firstField(row, "job_id", "jobId").(string)
			state, _ := firstField(row, "state", "State").(string)
			if id == "" || state == "" {
				return nil, errors.New("list-job row unreadable")
			}
			var disputed, resolved bool
			for _, marker := range strings.Split(state, "+") {
				disputed = disputed || marker == "disputed"
				resolved = resolved || marker == "resolved"
			}
			primary, _ := firstField(row, "miner_id", "minerId").(string)
			if disputed && !resolved && !withdrawalSnapshot && !judgeJobID.MatchString(primary) {
				return nil, errors.New("disputed job has no readable primary")
			}
			height, _ := pythonInt(firstField(row, "dispute_height", "disputeHeight"))
			jobs = append(jobs, judgeJob{id: id, primary: primary, state: state, height: height, disputed: disputed && !resolved, resolved: resolved})
		}
		page := obj(d["pagination"])
		if d["pagination"] != nil && page == nil {
			return nil, errors.New("pagination response unreadable")
		}
		key := page["next_key"]
		if key == nil || key == "" {
			key = page["nextKey"]
		}
		pageKey, ok = key.(string)
		if key != nil && !ok {
			return nil, errors.New("pagination key unreadable")
		}
		if pageKey == "" {
			return jobs, nil
		}
	}
	return nil, errors.New("job pagination limit reached")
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
		return "unconfirmed", "broadcast unreadable"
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
