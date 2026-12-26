package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Unknown is separate from either vote, including at the posting boundary.
type judgeTruth int

const (
	judgeUnknown judgeTruth = iota
	judgeFalse
	judgeTrue
)

type judgeResult struct {
	Verdict judgeTruth     `json:"verdict"`
	Stage   string         `json:"stage"`
	Trace   map[string]any `json:"trace"`
	// Bound: the judged answer opened the answer digest of the primary's commitment (judgePrompt, match-bound).
	// Not part of the trace; the sealed abstention reads it (judge_sealed.go::judgeAbstainVote).
	Bound bool `json:"-"`
	// Split records a reference split even when the memo has no room to keep it.
	Split bool `json:"-"`
}

// The worker supplies guarded model calls here so evidence checks keep their order. compare reads whether a
// candidate gives the same answer to the question as a reference; open reads whether the
// question alone admits several correct answers (decision 4); count gives the answer's length in tokens on the
// reference engine, or false when the engine gives no count (decision 5).
type judgeCalls struct {
	fields   func(string) (object, error)
	root     func(string) (string, error)
	embed    func(string) (string, error)
	coherent func(string) (judgeTruth, error)
	relevant func(string, string) (judgeTruth, error)
	compare  func(question, reference, candidate string) (judgeTruth, error)
	open     func(question string) (judgeTruth, error)
	count    func(string) (int, bool, error)
	generate func(string, *int, float64) (string, error)
	split    *judgeSplit
}

type judgeConfig struct {
	twoStage, relevance, selfConsist, multiOK, divergenceArmed, ambiguityVote bool
	genRetries                                                                int
	genDelay                                                                  time.Duration
	temperature                                                               float64
	// The segments read alone (at most segmentMax, of segmentMinWords words or more) and the samples
	// of the multiplicity step. The defaults are chosen values, not measured ones; the calibration run sets them.
	segmentMax, segmentMinWords, multiOKSamples int
	search                                      *judgeSearch // the envelope being judged (judge_search.go), or nil
}

func defaultJudgeConfig() judgeConfig {
	return judgeConfig{true, true, true, true, false, true, 3, 2 * time.Second, 0.7, 6, 4, 3, nil}
}

func judgeCommit(v judgeTruth) (string, error) {
	switch v {
	case judgeTrue:
		return "1", nil
	case judgeFalse:
		return "0", nil
	default:
		return "", errors.New("no verdict to encode")
	}
}

// judgeDivergence keeps an invalid verdict only while the divergence guard is armed (A12), whatever stage reached it:
// unarmed, it becomes a named abstention. The coherence stage is no exception. It reads the answer without its
// question, and an exact answer that is a list of values or a string of letters can read there as word salad.
func judgeDivergence(v judgeTruth, stage string, armed bool) (judgeTruth, string) {
	if v != judgeFalse {
		return v, stage
	}
	switch stage {
	case "coherence", "slash", "legacy":
		switch {
		case armed:
			return v, stage
		case stage == "coherence":
			return judgeUnknown, "coherence-held"
		}
		return judgeUnknown, "divergence-held"
	}
	return judgeUnknown, "invalid-unattributed"
}

func judgeAmbiguity(stage string, enabled bool) bool {
	return enabled && (stage == "sc-diverge" || stage == "multiok")
}

// judgeWords are the words of a reply after a leading think block (modea/judge.py::parse_verdict).
func judgeWords(raw string) []string {
	s := strings.ToLower(raw)
	t := strings.TrimLeftFunc(s, unicode.IsSpace)
	if strings.HasPrefix(t, "<think>") {
		if end := strings.Index(t, "</think>"); end >= 0 {
			s = t[end+len("</think>"):]
		}
	}
	// Python excludes decimal digits, but keeps the other numeric word characters.
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.In(r, unicode.Nl, unicode.No) })
}

// judgeWord reads one verdict word; the escaped bytes are the French words for yes, valid, no and invalid.
func judgeWord(s string) judgeTruth {
	switch s {
	case "yes", "valid", "\x6f\x75\x69", "\x76\x61\x6c\x69\x64\x65":
		return judgeTrue
	case "no", "invalid", "\x6e\x6f\x6e", "\x69\x6e\x76\x61\x6c\x69\x64\x65":
		return judgeFalse
	}
	return judgeUnknown
}

// judgeParseVerdict is modea/judge.py::parse_verdict: the first word, unless an opposite verdict word follows.
// The hardened stages read their replies with judgeParseStrict instead.
func judgeParseVerdict(raw string) judgeTruth {
	ws := judgeWords(raw)
	if len(ws) == 0 {
		return judgeUnknown
	}
	v := judgeWord(ws[0])
	for _, w := range ws[1:] {
		u := judgeWord(w)
		if u != judgeUnknown && u != v {
			return judgeUnknown
		}
	}
	return v
}

// judgePrompt opens the primary commit of job by primary (fields reads it) on the reveal rev: its question
// commitment on the revealed question and salt, then the answer, either by the answer hash the commit carries
// (F15) or by the kit's digest after a colon in the question commitment. "match-bound" says the revealed answer is
// the one committed; "answer-mismatch" says it is not, and the caller abstains.
func judgePrompt(job, primary string, rev object, fields func() (object, error)) (judgeTruth, string, error) {
	return judgeOpenPrimary(job, primary, rev, fields, true)
}

// judgeQuestion opens only the question commitment of the same commit: the redo juror re-executes the question and
// never reads the revealed answer, so an answer that does not open the commit's answer hash or the kit's digest
// (a primary that sealed another answer than the one it committed) must not keep it from re-executing, or the
// adjudication that slashes that primary would have no vector to count.
func judgeQuestion(job, primary string, rev object, fields func() (object, error)) (judgeTruth, string, error) {
	return judgeOpenPrimary(job, primary, rev, fields, false)
}

// judgeOpenPrimary is judgePrompt (bindAnswer) and judgeQuestion (not bindAnswer).
func judgeOpenPrimary(job, primary string, rev object, fields func() (object, error), bindAnswer bool) (judgeTruth, string, error) {
	salt, ok := rev["psalt"].(string)
	if !ok || salt == "" {
		return judgeUnknown, "no-salt", nil
	}
	question, ok := rev["prompt"].(string)
	if rev["prompt"] != nil && !ok {
		return judgeUnknown, "no-salt", nil
	}
	f, err := fields()
	if err != nil {
		return judgeUnknown, "", err
	}
	if len(f) == 0 {
		return judgeUnknown, "unreadable", nil
	}
	// F15: a commit that carries an answer hash binds the revealed answer to it, under the weights_hash the same
	// commit carries and the revealed salt (x/jobs/types/answer_hash.go::AnswerHash). An answer that does not open
	// it, by one byte, abstains whatever the question commitment says; a commit without one (an earlier kit) is read
	// as before.
	hashed := false
	h := text(f["answer_hash"])
	if bindAnswer && h == "" && commitAnswerUnread() {
		// The chain may carry the hash and this process's dendrad cannot show it (presence.CommitAnswerUnread): an
		// absent field is not read as an earlier kit's commit, whose path judges by the embedding alone.
		return judgeFalse, "answer-hash-unread", nil
	}
	if bindAnswer && h != "" {
		answer, _ := rev["answer"].(string)
		if h != jobstypes.AnswerHash(job, primary, text(f["weights_hash"]), salt, []byte(answer)) {
			return judgeFalse, "answer-mismatch", nil
		}
		hashed = true
	}
	pc, rc := text(f["prompt"]), text(f["result"])
	if pc == "" {
		return judgeUnknown, "no-prompt-commit", nil
	}
	if rc != "" && pc == rc {
		return judgeUnknown, "legacy", nil
	}
	// The question commitment, then, in the new form, the answer digest after a colon.
	qc, ad, bound := judgeOpenCommit(pc)
	if qc != digest([]byte(salt+"|"+question)) {
		return judgeFalse, "mismatch", nil
	}
	if !bound || !bindAnswer {
		if hashed {
			return judgeTrue, "match-bound", nil
		}
		return judgeTrue, "match", nil
	}
	answer, _ := rev["answer"].(string)
	if ad != answerCommitment(salt, answer) {
		return judgeFalse, "answer-mismatch", nil
	}
	return judgeTrue, "match-bound", nil
}

// The identity threshold belongs to judge_worker.py::anchor_reading and
// judge_revealed. A low cosine abstains because embedder differences are possible.
const judgeAnchorIdentityCos = 0.98

func judgeAnchor(root string, embed func() (string, error)) (*float64, string) {
	if root == "" {
		return nil, "anchor-unreadable"
	}
	mine, err := embed()
	if err != nil {
		return nil, "anchor-unreadable"
	}
	vector := func(s string) ([]float64, error) {
		v := []float64{}
		for _, part := range strings.Split(s, ",") {
			if strings.TrimSpace(part) == "" {
				continue
			}
			x, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
			if err != nil {
				return nil, err
			}
			v = append(v, x)
		}
		return v, nil
	}
	a, ea := vector(root)
	b, eb := vector(mine)
	if ea != nil || eb != nil || len(a) == 0 || len(b) == 0 {
		return nil, "anchor-unreadable"
	}
	if len(a) != len(b) {
		return nil, "anchor-shape"
	}
	var na, nb, dot float64
	for i, x := range a {
		na += x * x
		nb += b[i] * b[i]
		dot += x * b[i]
	}
	if na == 0 || nb == 0 {
		return nil, "anchor-unreadable"
	}
	c := dot / (math.Sqrt(na) * math.Sqrt(nb))
	return &c, ""
}

func judgeDecide(answer, prompt string, cap *int, c judgeConfig, f judgeCalls) (judgeResult, error) {
	if f.split != nil && f.split.started() {
		return f.split.resume(answer, prompt, cap, c, f)
	}
	refs := []string{}
	result := func(v judgeTruth, stage string) judgeResult {
		return judgeResult{Verdict: v, Stage: stage, Trace: map[string]any{"stage": stage, "refs": append([]string{}, refs...), "n_gen": len(refs)}}
	}
	fail := func(err error) (judgeResult, error) { return judgeResult{}, err }
	notes := map[string]any{}
	noted := func(r judgeResult) judgeResult {
		for k, v := range notes {
			r.Trace[k] = v
		}
		return r
	}
	if c.twoStage {
		v, err := f.coherent(answer)
		if err != nil {
			return fail(err)
		}
		if v == judgeFalse {
			return result(judgeFalse, "coherence"), nil
		}
		// Every stage abstains on a reply that is not one verdict word.
		if v == judgeUnknown {
			return result(judgeUnknown, "coherence-unreadable"), nil
		}
		// A salad followed by a readable sentence reads coherent as a whole: each segment is also read alone,
		// and one salad among them abstains, never a valid vote.
		if segments := judgeSegments(answer, c.segmentMinWords); len(segments) >= 2 {
			picked, err := judgePick(segments, c.segmentMax)
			if err != nil {
				return fail(err)
			}
			notes["segments"] = len(picked)
			for _, s := range picked {
				v, err := f.coherent(s)
				if err != nil {
					return fail(err)
				}
				if v == judgeFalse {
					return noted(result(judgeUnknown, "coherence-partial")), nil
				}
				if v == judgeUnknown {
					return noted(result(judgeUnknown, "coherence-unreadable")), nil
				}
			}
		}
	}
	// An answer longer than the request's cap allows is never upheld. The rule is noted
	// here and applied by judgeMemo.revealed, which keeps an invalid vote and stops only what could become a
	// valid one. Where the engine gives no count the rule is skipped, and the trace says so.
	if cap != nil && f.count != nil {
		n, counted, err := f.count(answer)
		if err != nil || !counted {
			notes["over_cap"] = "skipped: the engine gave no token count"
		} else {
			notes["answer_tokens"] = n
			if judgeOverCap(n, *cap) {
				notes["over_cap"] = true
			}
		}
	}
	if c.relevance {
		v, err := f.relevant(prompt, answer)
		if err != nil {
			return fail(err)
		}
		if v == judgeFalse {
			return noted(result(judgeUnknown, "relevance")), nil
		}
		if v == judgeUnknown {
			return noted(result(judgeUnknown, "relevance-unreadable")), nil
		}
	}
	var contextErr error
	gen := func() (string, bool) {
		for i := 0; i < c.genRetries; i++ {
			out, err := f.generate(prompt, cap, c.temperature)
			if err == nil {
				refs = append(refs, out)
				return out, true
			}
			if errors.Is(err, errJudgeContextFull) || errors.Is(err, errJudgeContextUnreadable) || errors.Is(err, errJudgeOutOfTime) {
				contextErr = err
				break
			}
			if i+1 < c.genRetries {
				time.Sleep(c.genDelay)
			}
		}
		return "", false
	}
	r1, ok := gen()
	if !c.selfConsist {
		if !ok {
			return noted(result(judgeUnknown, "legacy")), contextErr
		}
		same, err := f.compare(prompt, r1, answer)
		if err != nil {
			return fail(err)
		}
		if same == judgeUnknown {
			return noted(result(same, "legacy-unreadable")), nil
		}
		return noted(result(same, "legacy")), nil
	}
	if !ok {
		return noted(result(judgeUnknown, "gen-fail")), contextErr
	}
	r2, ok := gen()
	if !ok {
		return noted(result(judgeUnknown, "gen-fail")), contextErr
	}
	same, err := f.compare(prompt, r1, r2)
	if err != nil {
		return fail(err)
	}
	if same == judgeUnknown {
		return noted(result(judgeUnknown, "sc-unreadable")), nil
	}
	if same == judgeFalse {
		split := f.split
		if split == nil {
			split = &judgeSplit{}
		}
		split.refs, split.notes = refs, notes
		return split.resume(answer, prompt, cap, c, f)
	}
	same, err = f.compare(prompt, r1, answer)
	if err != nil {
		return fail(err)
	}
	if same == judgeUnknown {
		return noted(result(judgeUnknown, "sc-unreadable")), nil
	}
	if same == judgeTrue {
		// A valid vote needs the answer read the same as two references, each in its own
		// call, so that one steered call does not buy it.
		again, err := f.compare(prompt, r2, answer)
		if err != nil {
			return fail(err)
		}
		switch again {
		case judgeTrue:
			return noted(result(judgeTrue, "sc-valid")), nil
		case judgeFalse:
			return noted(result(judgeUnknown, "sc-split")), nil
		default:
			return noted(result(judgeUnknown, "sc-unreadable")), nil
		}
	}
	r3, ok := gen()
	if !ok {
		return noted(result(judgeUnknown, "gen-fail")), contextErr
	}
	same, err = f.compare(prompt, r1, r3)
	if err != nil {
		return fail(err)
	}
	// The reference treats an unreadable third comparison as instability.
	if same != judgeTrue {
		return noted(result(judgeUnknown, "sc-unstable")), nil
	}
	if c.multiOK {
		// The question alone, with no answer and no reference shown; on a yes, the answer
		// earns the benefit of the doubt only if the same-fact step reads it the same as one of further samples.
		open, err := f.open(prompt)
		if err != nil {
			return fail(err)
		}
		if open == judgeUnknown {
			return noted(result(judgeUnknown, "multiok-unreadable")), nil
		}
		if open == judgeTrue {
			drawn, unread := 0, false
			for i := 0; i < c.multiOKSamples; i++ {
				sample, ok := gen()
				if contextErr != nil {
					return fail(contextErr)
				}
				if !ok {
					continue
				}
				drawn++
				same, err := f.compare(prompt, sample, answer)
				if err != nil {
					return fail(err)
				}
				if same == judgeTrue {
					return noted(result(judgeUnknown, "multiok")), nil
				}
				if same == judgeUnknown {
					unread = true
				}
			}
			switch {
			case drawn == 0 && c.multiOKSamples > 0:
				return noted(result(judgeUnknown, "gen-fail")), nil
			case unread:
				return noted(result(judgeUnknown, "multiok-unreadable")), nil
			}
			return noted(result(judgeUnknown, "multiok-unmatched")), nil
		}
	}
	return noted(result(judgeFalse, "slash")), nil
}

type judgeMemo struct {
	values     map[string]judgeTruth
	order      []string
	splits     map[[2]string]*judgeSplit
	splitOrder [][2]string
}

func (m *judgeMemo) coherent(job, answer, model string, read func(string) (judgeTruth, error)) func(string) (judgeTruth, error) {
	key := job + "\x00" + digest([]byte(answer)) + "\x00" + model
	return func(s string) (judgeTruth, error) {
		if s != answer {
			return read(s)
		}
		if v, ok := m.values[key]; ok {
			return v, nil
		}
		v, err := read(s)
		if err == nil && v != judgeUnknown {
			if m.values == nil {
				m.values = map[string]judgeTruth{}
			}
			if len(m.order) >= 4096 {
				delete(m.values, m.order[0])
				m.order = m.order[1:]
			}
			m.order = append(m.order, key)
			m.values[key] = v
		}
		return v, err
	}
}

var (
	judgeMarkdownMarkers = regexp.MustCompile(`^[ \t]*(?:\x60{3,}|~{3,})`)
	judgeQuoteMarkers    = regexp.MustCompile(`^[ \t]*(?:>[ \t]+)+`)
	judgeBackticks       = regexp.MustCompile(`\x60+`)
)

func judgeFenceCloses(line, fence string) bool {
	line = strings.Trim(line, " \t\r")
	return strings.HasPrefix(line, fence) && strings.TrimLeft(line, fence[:1]) == ""
}

func judgeAnswerVisible(answer string) bool {
	if !strings.ContainsAny(answer, "`~>") {
		return judgeVisibleText(answer, false)
	}
	var fence string
	var goLabel bool
	for answer != "" {
		var line string
		line, answer, _ = strings.Cut(answer, "\n")
		if fence != "" {
			if judgeFenceCloses(line, fence) {
				fence = ""
			} else if judgeVisibleText(line, true) {
				return true
			}
			continue
		}
		if marker := judgeMarkdownMarkers.FindString(line); marker != "" {
			opening := strings.TrimLeft(marker, " \t")
			info := strings.TrimRight(line[len(marker):], " \t\r")
			next, _, _ := strings.Cut(answer, "\n")
			// An attached Go label counts as text if the block never closes.
			attachedGo := info == "go" && answer != "" && !judgeFenceCloses(next, opening)
			// A backtick fence cannot have a backtick in its info string.
			backtickInfo := opening[0] == '`' && strings.ContainsRune(info, '`')
			if !backtickInfo && (attachedGo || (!judgeVisibleText(info, false) && !judgeInlineCodeVisible(info))) {
				fence = opening
				goLabel = attachedGo
				continue
			}
		}
		line = judgeQuoteMarkers.ReplaceAllString(line, "")
		if judgeVisibleText(line, false) || judgeInlineCodeVisible(line) {
			return true
		}
	}
	return fence != "" && goLabel
}

func judgeInlineCodeVisible(line string) bool {
	// An inline span opens and closes with runs of the same length.
	start, width := 0, 0
	for _, marker := range judgeBackticks.FindAllStringIndex(line, -1) {
		size := marker[1] - marker[0]
		if width == 0 {
			start, width = marker[1], size
		} else if size == width {
			if judgeVisibleText(line[start:marker[0]], true) {
				return true
			}
			width = 0
		}
	}
	return false
}

func judgeVisibleText(text string, code bool) bool {
	return strings.IndexFunc(text, func(r rune) bool {
		return (unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSymbol(r) || code && unicode.IsPunct(r)) &&
			(code || r != '`') && r != '\u2800' && !unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
	}) >= 0
}

func (memo *judgeMemo) revealed(job, primary, model string, rev object, cap *int, c judgeConfig, f judgeCalls) (judgeResult, error) {
	stop := func(stage string) (judgeResult, error) {
		return judgeResult{Verdict: judgeUnknown, Stage: stage, Trace: map[string]any{}}, nil
	}
	answer, aok := rev["answer"].(string)
	prompt, pok := rev["prompt"].(string)
	if !aok || !pok {
		return stop("reveal-shape")
	}
	answer, f = c.search.read(answer, f)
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
	r = c.search.settled(r)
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

func judgeDecodeHex(s string) ([]byte, error) {
	var out []byte
	// bytes.fromhex accepts ASCII whitespace between pairs, never inside a pair.
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(" \t\r\n\v\f", r) }) {
		b, err := hex.DecodeString(part)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// Same envelope and reveal-specific HKDF domain as reveal_helpers.open_reveal.
// Malformed, missing and unauthenticated evidence all remain unreadable.
func judgeOpenReveal(sk []byte, envelope object) any {
	decode := func(k string) ([]byte, error) { return judgeDecodeHex(text(envelope[k])) }
	pk, err := decode("client_eph_pk")
	if err != nil {
		return nil
	}
	nonce, err := decode("nonce")
	if err != nil {
		return nil
	}
	ct, err := decode("ct")
	if err != nil {
		return nil
	}
	k, err := sessionKey(sk, pk, "dendra/reveal/v1")
	if err != nil {
		return nil
	}
	defer clear(k)
	block, err := aes.NewCipher(k)
	if err != nil || len(nonce) < 8 || len(nonce) > 128 {
		return nil
	}
	a, err := cipher.NewGCMWithNonceSize(block, len(nonce))
	if err != nil {
		return nil
	}
	plain, err := a.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil
	}
	defer clear(plain)
	if !utf8.Valid(plain) {
		return nil
	}
	plain = bytes.TrimPrefix(plain, []byte{0xef, 0xbb, 0xbf})
	var out any
	if json.Unmarshal(plain, &out) != nil {
		return nil
	}
	return out
}
