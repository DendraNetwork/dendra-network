package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The answers made with a web search changed how the judge reads an envelope, and must change nothing for any other answer.
// This bench judges the same jobs by the code of 07ec9ed9d, copied below, and by today's, with models that give the same
// readings to both, errors included: the vote, the stage, the trace, every call to a model and what stays in memory for the
// next attempt are the same.

// ordinaryJob is a job and what each call answers while it is judged, both drawn from one number.
type ordinaryJob struct {
	rev, commit object
	root        string
	limit       *int
	config      judgeConfig
	readings    *rand.Rand
	seed        int64
	errors      int // out of 1000 calls, those that fail
	calls       []string
}

// ordinaryTexts are the questions and answers of the judge's other benches, and texts that look like an envelope.
func ordinaryTexts(t *testing.T) (pairs [][2]string) {
	t.Helper()
	for _, c := range harnessCorpus() {
		pairs = append(pairs, [2]string{c.question, c.answer})
	}
	for _, c := range guardExactAnswers {
		pairs = append(pairs, [2]string{c.question, c.answer})
	}
	read := func(name string, v any) {
		b, err := os.ReadFile("testdata/" + name)
		if err == nil {
			err = json.Unmarshal(b, v)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var attacks map[string]string
	read("judge_screen_attacks.json", &attacks)
	for _, name := range slices.Sorted(maps.Keys(attacks)) {
		pairs = append(pairs, [2]string{harnessMul, attacks[name]})
	}
	var benign map[string]struct{ Question, Answer string }
	read("judge_screen_benign.json", &benign)
	for _, name := range slices.Sorted(maps.Keys(benign)) {
		pairs = append(pairs, [2]string{benign[name].Question, benign[name].Answer})
	}
	f, err := os.Open("testdata/judge_calibration_honest.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		var row struct{ Question, Answer string }
		if err := json.Unmarshal(lines.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, [2]string{row.Question, row.Answer})
	}
	envelope := websearch.EnvelopeLine + "\n" + `{"answer":"Paris.","status":"off","rounds":[]}`
	if _, err := websearch.ReadEnvelope([]byte(envelope)); err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{envelope, envelope + "\n", websearch.EnvelopeLine, "", " \n", "```\n```"} {
		pairs = append(pairs, [2]string{"What is the capital of France?", answer})
	}
	return pairs
}

func newOrdinaryJob(pairs [][2]string, seed int64) *ordinaryJob {
	r := rand.New(rand.NewSource(seed))
	pair := pairs[r.Intn(len(pairs))]
	j := &ordinaryJob{seed: seed, errors: []int{0, 0, 20}[r.Intn(3)]}
	j.rev = object{"prompt": pair[0], "answer": pair[1], "psalt": harnessSalt}
	one := func(n int) bool { return r.Intn(n) == 0 }
	switch { // a reveal with a field missing or of another type
	case one(60):
		delete(j.rev, []string{"prompt", "answer", "psalt"}[r.Intn(3)])
	case one(60):
		j.rev[[]string{"prompt", "answer", "psalt"}[r.Intn(3)]] = json.Number("7")
	case one(20): // a field that no answer but an envelope has
		j.rev["session_key"] = strings.Repeat("5a", 32)
		if strings.HasPrefix(pair[1], websearch.EnvelopeLine) {
			j.rev["session_key"] = "5a"
		}
	}
	question := digest([]byte(harnessSalt + "|" + pair[0]))
	j.root = featureEmbed(pair[1])
	hash := one(2)
	if hash {
		j.root = jobstypes.EmbeddingHash("job", "m-prim", "w", harnessSalt, j.root)
	}
	j.commit = object{"prompt": question + ":" + answerCommitment(harnessSalt, pair[1]), "result": j.root}
	switch r.Intn(30) {
	case 0, 1:
		j.commit["prompt"] = question
	case 2:
		j.commit["prompt"] = digest([]byte("another question"))
	case 3:
		j.commit["prompt"] = question + ":" + answerCommitment(harnessSalt, "another answer")
	case 4, 5, 6, 7:
		j.commit["prompt"], j.commit["weights_hash"] = question, "w"
		j.commit["answer_hash"] = jobstypes.AnswerHash("job", "m-prim", "w", harnessSalt, []byte(pair[1]))
	case 8:
		j.commit["answer_hash"] = jobstypes.AnswerHash("job", "m-prim", "w", harnessSalt, []byte("another answer"))
	case 9, 10:
		j.commit["prompt"] = ""
	case 11:
		j.commit = nil
	case 12:
		j.root = featureEmbed("Another answer, with other words.")
	case 13:
		j.root = "1,2"
	case 14:
		j.root = ""
	}
	if !one(12) {
		limit := []int{4, 96, 2048}[r.Intn(3)]
		j.limit = &limit
	}
	c := defaultJudgeConfig()
	c.genDelay = 0
	c.divergenceArmed, c.ambiguityVote = one(2), !one(3)
	c.twoStage, c.relevance, c.selfConsist, c.multiOK = !one(8), !one(8), !one(8), !one(8)
	j.config = c
	return j
}

// answers starts the readings of the job again: two judges that make the same calls get the same ones.
func (j *ordinaryJob) answers() judgeCalls {
	j.readings, j.calls = rand.New(rand.NewSource(j.seed+1)), nil
	call := func(name string, texts ...string) error {
		h := fnv.New64a()
		for _, s := range texts {
			fmt.Fprintf(h, "%d %s", len(s), s)
		}
		j.calls = append(j.calls, fmt.Sprintf("%s %x", name, h.Sum64()))
		if n := j.readings.Intn(1000); n < j.errors {
			return []error{errors.New("the engine failed"), errJudgeContextFull, judgeHold{"memory-guard", "no memory"}}[n%3]
		}
		return nil
	}
	reading := func(yes int) judgeTruth { // yes: out of 100
		switch n := j.readings.Intn(103); {
		case n < yes:
			return judgeTrue
		case n < 100:
			return judgeFalse
		}
		return judgeUnknown
	}
	return judgeCalls{
		fields:   func(key string) (object, error) { return j.commit, call("fields", key) },
		root:     func(key string) (string, error) { return j.root, call("root", key) },
		embed:    func(s string) (string, error) { return featureEmbed(s), call("embed", s) },
		coherent: func(s string) (judgeTruth, error) { return reading(93), call("coherent", s) },
		relevant: func(q, a string) (judgeTruth, error) { return reading(96), call("relevant", q, a) },
		compare:  func(q, ref, cand string) (judgeTruth, error) { return reading(60), call("compare", q, ref, cand) },
		open:     func(q string) (judgeTruth, error) { return reading(50), call("open", q) },
		count: func(s string) (int, bool, error) {
			return 5 * len(strings.Fields(s)), j.readings.Intn(10) > 0, call("count", s)
		},
		generate: func(p string, cap *int, temperature float64) (string, error) {
			return fmt.Sprintf("reference %d", j.readings.Intn(3)), call("generate", p, fmt.Sprint(*cap, temperature))
		},
	}
}

func TestEveryOtherAnswerIsJudgedAsBefore(t *testing.T) {
	pairs := ordinaryTexts(t)
	stages, votes := map[string]int{}, map[judgeTruth]int{}
	const jobs = 12000
	for seed := int64(1); seed <= jobs; seed++ {
		j := newOrdinaryJob(pairs, seed)
		config, limit := j.config, j.limit
		config.search, limit, _ = judgeSearchOf("job", j.rev, object{"nonce": "00", "ct": "00"}, limit)
		if config.search != nil || limit != j.limit {
			t.Fatalf("job %d was read as an envelope", seed)
		}
		var before, after judgeMemo
		for pass := 1; pass <= 2; pass++ { // the second reads what the first left in memory
			want, wantErr := before.revealedBefore("job", "m-prim", "judge", j.rev, j.limit, j.config, j.answers())
			calls := j.calls
			got, err := after.revealed("job", "m-prim", "judge", j.rev, limit, config, j.answers())
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(err, wantErr) || !slices.Equal(j.calls, calls) || !reflect.DeepEqual(after, before) {
				t.Fatalf("job %d, attempt %d: %+v, %v after %d calls; before: %+v, %v after %d", seed, pass, got, err, len(j.calls), want, wantErr, len(calls))
			}
			stage := got.Stage
			if err != nil {
				stage = "error " + judgeErrorStage(err)
			}
			stages[stage]++
			votes[got.Verdict]++
		}
	}
	// The bench proves nothing of a stage it did not reach.
	for _, stage := range []string{"reveal-shape", "answer-blank", "prompt-mismatch", "answer-mismatch", "answer-unbound", "anchor-mismatch", "anchor-shape",
		"anchor-unreadable", "prompt-unreadable", "prompt-unverified", "request-unreadable", "coherence", "coherence-held", "coherence-partial",
		"coherence-unreadable", "relevance", "relevance-unreadable", "over-cap", "instruction-in-data", "legacy", "legacy-unreadable", "sc-valid", "sc-split",
		"sc-diverge", "sc-unstable", "sc-unreadable", "multiok", "multiok-unmatched", "multiok-unreadable", "slash", "divergence-held",
		"error judge-error", "error memory-guard"} {
		if stages[stage] == 0 {
			t.Errorf("no job ended at %s: %v", stage, stages)
		}
	}
	for _, vote := range []judgeTruth{judgeUnknown, judgeFalse, judgeTrue} {
		if votes[vote] < jobs/100 {
			t.Errorf("%d votes of %v", votes[vote], vote)
		}
	}
	t.Log(votes, stages)
}

// revealedBefore is judge.go::judgeMemo.revealed at 07ec9ed9d. It keeps its words, and is not to be changed with it.
func (memo *judgeMemo) revealedBefore(job, primary, model string, rev object, cap *int, c judgeConfig, f judgeCalls) (judgeResult, error) {
	stop := func(stage string) (judgeResult, error) {
		return judgeResult{Verdict: judgeUnknown, Stage: stage, Trace: map[string]any{}}, nil
	}
	answer, aok := rev["answer"].(string)
	prompt, pok := rev["prompt"].(string)
	if !aok || !pok {
		return stop("reveal-shape")
	}
	if !judgeAnswerVisible(answer) {
		return stop("answer-blank")
	}
	key := job + "__" + primary
	pm, why, err := judgePrompt(job, primary, rev, func() (object, error) { return f.fields(key) })
	if err != nil {
		return judgeResult{}, err
	}
	if pm == judgeFalse {
		// A digest that does not open on the revealed answer abstains, for the reason a
		// question mismatch abstains (a rotated key gives another salt).
		if why == "answer-mismatch" || why == "answer-hash-unread" {
			return stop(why)
		}
		return stop("prompt-mismatch")
	}
	// From the deadline of a KIT_MIN that names a kit whose juror reads the digest, no vote rests on a cosine alone.
	if why != "match-bound" && judgeDigestRequired(time.Now()) {
		return stop("answer-unbound")
	}
	root, err := f.root(key)
	if err != nil {
		return judgeResult{}, err
	}
	if jobstypes.IsAnswerHash(root) {
		// G154: the primary anchored the hash of its embedding, never the vector (x/jobs/types/embedding_hash.go),
		// so there is no vector to anchor the reveal on. The answer hash binds the revealed answer to the commit byte
		// for byte, which the identity cosine only approached: a reveal bound by it is judged, any other abstains.
		if why != "match-bound" {
			return stop("answer-unbound")
		}
	} else {
		cos, stage := judgeAnchor(root, func() (string, error) { return f.embed(answer) })
		if cos == nil {
			return stop(stage)
		}
		if *cos < judgeAnchorIdentityCos {
			return stop("anchor-mismatch")
		}
	}
	if pm == judgeUnknown && why == "unreadable" {
		return stop("prompt-unreadable")
	}
	splitKey := [2]string{job, primary}
	split := memo.splits[splitKey]
	if split != nil {
		if pm == judgeUnknown {
			return stop("prompt-unverified")
		}
		if cap == nil {
			return stop("request-unreadable")
		}
	}
	f.coherent = memo.coherent(job, answer, model, f.coherent)
	if cap == nil || pm == judgeUnknown {
		if c.twoStage {
			v, err := f.coherent(answer)
			if err != nil {
				return judgeResult{}, err
			}
			if v == judgeFalse {
				r := judgeResult{Trace: map[string]any{"stage": "coherence", "refs": []string{}, "n_gen": 0}}
				r.Verdict, r.Stage = judgeDivergence(v, "coherence", c.divergenceArmed)
				return r, nil
			}
		}
		if pm == judgeUnknown {
			return stop("prompt-unverified")
		}
		return stop("request-unreadable")
	}
	// A text that addresses the grader is not judged to a valid vote. The review of D16
	// (finding C4) showed that stopping every other stage hands the primary its second goal: a
	// listed form added to a wrong answer turns the slash it would get into an abstention. So the stages run, an
	// invalid vote (which judgeDivergence leaves only once the guard is armed) is kept, and every other outcome, a
	// valid vote and the benefit of the doubt included, ends at instruction-in-data. The over-cap rule of decision 5
	// is applied the same way.
	form := judgeScreen(prompt, answer)
	input := judgeSplitInput{digest([]byte(prompt)), digest([]byte(answer)), model, *cap}
	if split == nil {
		split = &judgeSplit{input: input}
	} else if split.input != input {
		return stop("sc-diverge-unmatched")
	}
	f.split = split
	r, err := judgeDecide(answer, prompt, cap, c, f)
	if split.started() {
		r.Split = true
		err = memo.keepSplit(splitKey, split, err)
	}
	if err != nil {
		return r, err
	}
	r.Verdict, r.Stage = judgeDivergence(r.Verdict, r.Stage, c.divergenceArmed)
	r.Bound = why == "match-bound"
	overCap, _ := r.Trace["over_cap"].(bool)
	if form != "" || overCap {
		if form != "" {
			r.Trace["screen"] = form
		}
		if r.Verdict == judgeFalse {
			return r, nil
		}
		stage := "over-cap"
		if form != "" {
			stage = "instruction-in-data"
		}
		r.Trace["decided"] = r.Stage
		r.Trace["stage"] = stage
		r.Verdict, r.Stage = judgeUnknown, stage
		return r, nil
	}
	if r.Verdict == judgeUnknown && judgeAmbiguity(r.Stage, c.ambiguityVote) {
		r.Verdict = judgeTrue
	}
	return r, nil
}
