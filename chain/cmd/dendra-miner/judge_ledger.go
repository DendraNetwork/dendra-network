package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type judgeLedger struct {
	path           string
	plain, changed bool
	since          int64
	seats          map[string]map[string]bool
	// anchored: the votes seen on the chain, "1" valid, "0" invalid, and "abstain" once an abstention was revealed on a
	// sealed jury (judge_sealed.go::revealedName).
	anchored, attempts, abstentions map[string]int
	pending                         map[string]string
	said                            map[[2]string]bool
	refused, oomSeen                int
	lastRefusal, lastLoad           object
	tally                           *judgeTally // the counts by stage that outlive this process (judge_tally.go)
}

func newJudgeLedger(model, source string, plain bool) judgeLedger {
	path := os.Getenv("DENDRA_JUDGE_STATE_FILE")
	if path == "" {
		path = "/tmp/dendra-judge-state.json"
	}
	l := judgeLedger{
		path: path, plain: plain, since: time.Now().Unix(),
		seats:    map[string]map[string]bool{"seated": {}, "unknown": {}, "not-seated": {}, "already": {}},
		anchored: map[string]int{"0": 0, "1": 0}, attempts: map[string]int{}, abstentions: map[string]int{},
		pending: map[string]string{}, said: map[[2]string]bool{},
	}
	var start any
	if b, err := os.ReadFile("/proc/self/stat"); err == nil {
		s := string(b)
		if i := strings.LastIndexByte(s, ')'); i >= 0 {
			fields := strings.Fields(s[i+1:])
			if len(fields) > 19 {
				if n, err := strconv.ParseUint(fields[19], 10, 64); err == nil {
					start = n
				}
			}
		}
	}
	l.write(object{"schema": 1, "pid": os.Getpid(), "starttime": start, "model": model, "source": source, "written_at": l.since})
	return l
}

func (l *judgeLedger) write(d object) {
	if err := writeJudgeState(l.path, d); err != nil {
		fmt.Fprintln(os.Stderr, "[judge] judge state could not be written")
	}
}

func writeJudgeState(path string, d object) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".dendra-status.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(d)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (l *judgeLedger) flush(force bool) {
	if !force && !l.changed {
		return
	}
	l.changed = false
	d, err := readObject(l.path, true)
	pid, ok := uintValue(d["pid"])
	if err != nil || !ok || pid != uint64(os.Getpid()) {
		return
	}
	d["counters"] = l.counters()
	d["written_at"] = time.Now().Unix()
	l.write(d)
}

func (l *judgeLedger) counters() object {
	return object{
		"since": l.since, "seats_seen": len(l.seats["seated"]), "seats_unread": len(l.seats["unknown"]),
		"not_seated": len(l.seats["not-seated"]), "verdicts_anchored": l.anchored, "verdicts_already_on_chain": len(l.seats["already"]),
		"verdicts_refused": l.refused, "abstentions": l.abstentions, "abstention_attempts": l.attempts,
		"last_refusal": l.lastRefusal, "last_load": l.lastLoad, "oom_seen": l.oomSeen,
	}
}

func (l *judgeLedger) seat(id, state string) {
	if state == "not-seated" {
		l.answered(id)
	}
	if bucket := l.seats[state]; bucket != nil && !bucket[id] {
		bucket[id] = true
		l.changed = true
	}
}

func (l *judgeLedger) already(id string) { l.answered(id); l.seat(id, "already") }

func (l *judgeLedger) abstain(id, stage string) bool {
	l.attempts[stage]++
	l.pending[id] = stage
	l.changed = true
	pair := [2]string{id, stage}
	first := !l.said[pair]
	l.said[pair] = true
	return first
}

func (l *judgeLedger) answered(id string) { delete(l.pending, id) }

// takeLoad takes in what a model load noted on a ledger of its own (judgeEngine.beforeAudit run beside the sealed
// duties, judgeWorker.whileEngine): the last load and the out-of-memory events.
func (l *judgeLedger) takeLoad(load judgeLedger) {
	if load.lastLoad != nil {
		l.lastLoad = load.lastLoad
	}
	l.oomSeen += load.oomSeen
	l.changed = l.changed || load.changed
}

func (l *judgeLedger) conclude(id string) {
	if stage, ok := l.pending[id]; ok {
		l.abstentions[stage]++
		l.answered(id)
		l.changed = true
	}
}

func (l *judgeLedger) closeOutside(jobs []judgeJob) {
	open := map[string]bool{}
	for _, job := range jobs {
		if job.disputed {
			open[job.id] = true
		}
	}
	for id := range l.pending {
		if !open[id] {
			l.conclude(id)
		}
	}
}

func (l *judgeLedger) refusal(id, reason string) {
	l.refused++
	why := []rune(strings.Join(strings.Fields(reason), " "))
	l.lastRefusal = object{"at": time.Now().Unix(), "job": id, "why": string(why[:min(240, len(why))])}
	l.changed = true
}

func (w *judgeWorker) writeTrace(o judgeObservation, r judgeResult) {
	if w.trace == "" {
		return
	}
	vote := "abstain"
	if v, err := judgeCommit(r.Verdict); err == nil {
		vote = v
	}
	doc := object{"ts": time.Now().Unix(), "job_id": o.id, "verdict": vote, "stage": r.Stage, "n_gen": 0}
	if r.Stage != "no-reveal" {
		hash := func(s string) string { return digest([]byte(s))[:16] }
		refs, _ := r.Trace["refs"].([]string)
		hashes := make([]string, 0, len(refs))
		for _, ref := range refs {
			hashes = append(hashes, hash(ref))
		}
		doc["n_gen"] = len(refs)
		doc["refs_sha"] = hashes
		for _, key := range []string{"prompt", "answer"} {
			s := ""
			if v, ok := o.reveal[key]; ok {
				s = judgeTraceString(v)
			}
			doc[key+"_sha"] = hash(s)
			if w.ledger.plain {
				doc[key] = o.reveal[key]
			}
		}
		if w.ledger.plain {
			doc["refs"] = append([]string{}, refs...)
		}
	}
	if err := judgeTraceAppend(w.trace, doc); err != nil {
		fmt.Fprintln(os.Stderr, "[judge] trace could not be written")
	}
}

func judgeTraceString(v any) string {
	switch v {
	case nil:
		return "None"
	case true:
		return "True"
	case false:
		return "False"
	default:
		return fmt.Sprint(v)
	}
}
