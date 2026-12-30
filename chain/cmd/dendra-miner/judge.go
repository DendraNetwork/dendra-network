package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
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
	// Bound records whether the revealed answer opened the primary's answer commitment.
	Bound bool `json:"-"`
	// Split records a reference split even when the memo has no room to keep it.
	Split bool `json:"-"`
}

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
	segmentMax, segmentMinWords, multiOKSamples                               int
	search                                                                    *judgeSearch // Optional envelope.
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

// judgeDivergence turns every invalid verdict into an abstention unless the guard is armed.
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

// judgeWords are the words of a reply after a leading think block.
func judgeWords(raw string) []string {
	s := strings.ToLower(raw)
	t := strings.TrimLeftFunc(s, unicode.IsSpace)
	if strings.HasPrefix(t, "<think>") {
		if end := strings.Index(t, "</think>"); end >= 0 {
			s = t[end+len("</think>"):]
		}
	}
	// Exclude decimal digits while keeping other numeric word characters.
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

// judgeParseVerdict rejects contradictory verdict words.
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

// judgePrompt checks the question and answer against the primary's commitment.
func judgePrompt(job, primary string, rev object, fields func() (object, error)) (judgeTruth, string, error) {
	return judgeOpenPrimary(job, primary, rev, fields, true)
}

// A redo juror must reproduce the question independently even when the primary changed its answer.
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
	// Verify the answer hash whenever the commitment carries one.
	hashed := false
	h := text(f["answer_hash"])
	if bindAnswer && h == "" && commitAnswerUnread() {
		// An older CLI can hide an answer hash that the chain stores.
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

// Low cosine similarity can reflect a different embedder, so the judge abstains.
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
	notes := map[string]any{}
	result := func(v judgeTruth, stage string) judgeResult {
		return judgeTrace(v, stage, refs, notes)
	}
	v, stage, err := f.checkAnswer(answer, prompt, cap, c, notes)
	if err != nil {
		return judgeResult{}, err
	}
	if stage != "" {
		return result(v, stage), nil
	}
	gen := func() (string, bool, error) {
		out, ok, err := f.reference(prompt, cap, c)
		if ok {
			refs = append(refs, out)
		}
		return out, ok, err
	}
	r1, ok, contextErr := gen()
	if !c.selfConsist {
		if !ok {
			return result(judgeUnknown, "legacy"), contextErr
		}
		same, err := f.compare(prompt, r1, answer)
		if err != nil {
			return judgeResult{}, err
		}
		if same == judgeUnknown {
			return result(same, "legacy-unreadable"), nil
		}
		return result(same, "legacy"), nil
	}
	if !ok {
		return result(judgeUnknown, "gen-fail"), contextErr
	}
	r2, ok, contextErr := gen()
	if !ok {
		return result(judgeUnknown, "gen-fail"), contextErr
	}
	same, err := f.compare(prompt, r1, r2)
	if err != nil {
		return judgeResult{}, err
	}
	if same == judgeUnknown {
		return result(judgeUnknown, "sc-unreadable"), nil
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
		return judgeResult{}, err
	}
	if same == judgeUnknown {
		return result(judgeUnknown, "sc-unreadable"), nil
	}
	if same == judgeTrue {
		// Require two independent comparisons before accepting the answer.
		again, err := f.compare(prompt, r2, answer)
		if err != nil {
			return judgeResult{}, err
		}
		switch again {
		case judgeTrue:
			return result(judgeTrue, "sc-valid"), nil
		case judgeFalse:
			return result(judgeUnknown, "sc-split"), nil
		default:
			return result(judgeUnknown, "sc-unreadable"), nil
		}
	}
	r3, ok, contextErr := gen()
	if !ok {
		return result(judgeUnknown, "gen-fail"), contextErr
	}
	same, err = f.compare(prompt, r1, r3)
	if err != nil {
		return judgeResult{}, err
	}
	// An unreadable third comparison cannot establish stability.
	if same != judgeTrue {
		return result(judgeUnknown, "sc-unstable"), nil
	}

	if c.multiOK {
		stage, err := f.alternatives(prompt, answer, c.multiOKSamples, gen)
		if err != nil {
			return judgeResult{}, err
		}
		if stage != "" {
			return result(judgeUnknown, stage), nil
		}
	}
	return result(judgeFalse, "slash"), nil
}

// A context error or an expired deadline rules out another generation attempt.
func (f judgeCalls) reference(prompt string, cap *int, c judgeConfig) (string, bool, error) {
	for attempt := range c.genRetries {
		if attempt > 0 {
			time.Sleep(c.genDelay)
		}
		out, err := f.generate(prompt, cap, c.temperature)
		if err == nil {
			return out, true, nil
		}
		if errors.Is(err, errJudgeContextFull) || errors.Is(err, errJudgeContextUnreadable) ||
			errors.Is(err, errJudgeOutOfTime) {
			return "", false, err
		}
	}
	return "", false, nil
}

func judgeTrace(v judgeTruth, stage string, refs []string, notes map[string]any) judgeResult {
	trace := map[string]any{"stage": stage, "refs": append([]string{}, refs...), "n_gen": len(refs)}
	maps.Copy(trace, notes)
	return judgeResult{Verdict: v, Stage: stage, Trace: trace}
}

func (f judgeCalls) checkAnswer(answer, prompt string, cap *int, c judgeConfig, notes map[string]any) (judgeTruth,
	string, error) {
	if c.twoStage {
		v, err := f.coherent(answer)
		if err != nil {
			return judgeUnknown, "", err
		}
		if v == judgeFalse {
			return judgeFalse, "coherence", nil
		}
		// Every stage abstains on a reply that is not one verdict word.
		if v == judgeUnknown {
			return judgeUnknown, "coherence-unreadable", nil
		}
		// A coherent sentence can mask an incoherent segment.
		if segments := judgeSegments(answer, c.segmentMinWords); len(segments) >= 2 {
			picked, err := judgePick(segments, c.segmentMax)
			if err != nil {
				return judgeUnknown, "", err
			}
			notes["segments"] = len(picked)
			for _, s := range picked {
				v, err := f.coherent(s)
				if err != nil {
					return judgeUnknown, "", err
				}
				if v == judgeFalse {
					return judgeUnknown, "coherence-partial", nil
				}
				if v == judgeUnknown {
					return judgeUnknown, "coherence-unreadable", nil
				}
			}
		}
	}
	// Keep counting advisory until the verdict. An oversized answer must not escape an invalid vote.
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
			return judgeUnknown, "", err
		}
		if v == judgeFalse {
			return judgeUnknown, "relevance", nil
		}
		if v == judgeUnknown {
			return judgeUnknown, "relevance-unreadable", nil
		}
	}
	return judgeUnknown, "", nil
}

func (f judgeCalls) alternatives(prompt, answer string, samples int, gen func() (string, bool, error)) (string, error) {
	open, err := f.open(prompt)
	if err != nil {
		return "", err
	}
	if open == judgeUnknown {
		return "multiok-unreadable", nil
	}
	if open != judgeTrue {
		return "", nil
	}
	drawn, unread := 0, false
	for range samples {
		sample, ok, err := gen()
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		drawn++
		same, err := f.compare(prompt, sample, answer)
		if err != nil {
			return "", err
		}
		if same == judgeTrue {
			return "multiok", nil
		}
		unread = unread || same == judgeUnknown
	}
	if drawn == 0 && samples > 0 {
		return "gen-fail", nil
	}
	if unread {
		return "multiok-unreadable", nil
	}
	return "multiok-unmatched", nil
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

func (memo *judgeMemo) revealed(job, primary, model string, rev object,
	cap *int, c judgeConfig, f judgeCalls) (judgeResult, error) {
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
		// A hashed embedding leaves no vector to compare. Require a bound answer.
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
				r := judgeTrace(v, "coherence", nil, nil)
				r.Verdict, r.Stage = judgeDivergence(v, "coherence", c.divergenceArmed)
				return r, nil
			}
		}
		if pm == judgeUnknown {
			return stop("prompt-unverified")
		}
		return stop("request-unreadable")
	}
	// Screen only after validating the evidence. A screen flag cannot erase an invalid verdict.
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
	return c.reviewVerdict(r, form), nil
}

func (c judgeConfig) reviewVerdict(r judgeResult, form string) judgeResult {
	overCap, _ := r.Trace["over_cap"].(bool)
	if form != "" || overCap {
		if form != "" {
			r.Trace["screen"] = form
		}
		if r.Verdict == judgeFalse {
			return r
		}
		stage := "over-cap"
		if form != "" {
			stage = "instruction-in-data"
		}
		r.Trace["decided"] = r.Stage
		r.Trace["stage"] = stage
		r.Verdict, r.Stage = judgeUnknown, stage
		return r
	}
	if r.Verdict == judgeUnknown && judgeAmbiguity(r.Stage, c.ambiguityVote) {
		r.Verdict = judgeTrue
	}
	return r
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

// Use the reveal-specific domain when opening the envelope.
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
	k, err := reveal.SessionKey(sk, pk, reveal.Info)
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
