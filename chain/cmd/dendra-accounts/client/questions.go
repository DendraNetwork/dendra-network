package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	prng "math/rand/v2"
	"slices"
	"strings"
	"time"
)

const questionSecretSize = 32

// A shared question compares the miners of a class. A short window keeps one draw from filling an hour.
const sharedQuestionWindow = 10 * time.Minute

// questionMark opens the mark that makes a question unique. It comes last, so that a model does not read it as data.
const questionMark = "\n[ref "

// questionInputTokens bounds the input tokens of any question, mark included. The host build reads it to price the
// escrow ceiling (workload_exception.sh::quote_inputs), and an update whose bound differs from the installed one
// reprices that ceiling (workload_exception.sh::update_worker): it stays at the value the ceiling was approved with.
// TestRequestsStayWithinTheEscrowBound holds every question under it.
const questionInputTokens = 186

// requestFamily is the family recorded with every job: the questions are free requests with no expected answer.
const requestFamily = "free"

// A request asks for two or three short sentences of plain prose. Nothing in a form asks for a format, a single
// value, a list, a number or code: a reply is always ordinary sentences, whatever the model.
var requestCounts = [...]string{"two", "three"}

// requestForms are the shapes of a request. {subject}, {other}, {audience} and {count} are filled when the question
// is rendered.
var requestForms = []prompt{
	{ID: "explain", Prompt: "Explain {subject} to {audience} in {count} short sentences."},
	{ID: "advice", Prompt: "Give {audience} friendly advice about {subject} in {count} short sentences."},
	{ID: "story", Prompt: "Tell a story about {audience} who learns about {subject}, in {count} short sentences."},
	{ID: "summary", Prompt: "Summarise what {audience} should know about {subject} in {count} short sentences."},
	{ID: "compare", Prompt: "Compare {subject} with {other} for {audience} in {count} short sentences."},
	{ID: "moment", Prompt: "Describe an everyday moment when {audience} meets {subject}, in {count} short sentences."},
	{ID: "note", Prompt: "Write a friendly note to {audience} about {subject} in {count} short sentences."},
	{ID: "surprise", Prompt: "Tell {audience} something surprising about {subject} in {count} short sentences."},
}

var requestSubjects = [...]string{
	"lighthouses", "the water cycle", "bicycle gears", "vegetable soup", "weather and climate", "libraries",
	"flat tyres", "the colour of the sky", "compasses", "tomato plants", "saving energy at home", "volcanoes",
	"honey bees", "tides", "solar panels", "bread baking", "recycling plastic", "paper maps", "rainbows",
	"wind turbines", "composting", "the night sky", "first aid for small cuts", "postal services",
	"electric kettles", "bridges", "ice skating", "river boats", "chess openings", "mountain hiking",
	"bird migration", "coffee brewing", "street markets", "seed saving", "cloud types", "home insulation",
	"fire safety", "earthquakes", "photosynthesis", "the moon's phases", "sailing knots", "clocks", "telescopes",
	"fresh water wells", "pottery", "orchards", "snowfall", "radio waves", "hand washing", "tree rings",
	"deserts", "lightning", "bus networks", "soap making", "ocean currents", "walking in the rain",
}

var requestAudiences = [...]string{
	"a ten-year-old", "a retired engineer", "a new gardener", "a tourist", "a nurse", "a farmer",
	"a first-year student", "a shop owner", "a librarian", "a bus driver", "a grandparent", "a sailor",
}

func (s *state) saveQuestionSecret(path string) error {
	if len(s.QuestionSecret) != 0 {
		return nil
	}
	key := make([]byte, questionSecretSize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return errors.New("cannot generate the private question secret")
	}
	s.QuestionSecret = key
	return saveState(path, *s)
}

func questionEntropy(key []byte, domain string) [32]byte {
	h := hmac.New(sha256.New, key)
	_, _ = io.WriteString(h, domain)
	var seed [32]byte
	h.Sum(seed[:0])
	return seed
}

// selectQuestion renders the question of a job. Three jobs in four share the question of their class for one window,
// so that the miners of a class can be compared; the others get a question of their own. A form set aside for the model
// (absent from allowed) is never shared.
func selectQuestion(path string, s *state, p prompt, allowed, all []prompt, seed int64, class, jobID string, now time.Time) (prompt, error) {
	if err := s.saveQuestionSecret(path); err != nil {
		return prompt{}, err
	}
	if seed&3 != 0 {
		window := fmt.Sprintf("class/%q/window/%d", class, now.UTC().Truncate(sharedQuestionWindow).Unix())
		pick := questionEntropy(s.QuestionSecret, "pick/"+window)
		if shared := drawPrompt(all, int64(binary.BigEndian.Uint64(pick[:8]))); slices.Contains(allowed, shared) {
			return renderQuestion(shared, s.QuestionSecret, window), nil
		}
	}
	return renderQuestion(p, s.QuestionSecret, "job/"+jobID), nil
}

// renderQuestion fills a form from the secret and the domain, then marks it.
func renderQuestion(p prompt, key []byte, domain string) prompt {
	r := prng.New(prng.NewChaCha8(questionEntropy(key, fmt.Sprintf("render/%q/%q", p.ID, domain))))
	tag := questionEntropy(key, "case/"+domain)
	subject := r.IntN(len(requestSubjects))
	other := (subject + 1 + r.IntN(len(requestSubjects)-1)) % len(requestSubjects)
	text := strings.NewReplacer(
		"{subject}", requestSubjects[subject],
		"{other}", requestSubjects[other],
		"{audience}", requestAudiences[r.IntN(len(requestAudiences))],
		"{count}", requestCounts[r.IntN(len(requestCounts))],
	).Replace(p.Prompt)
	p.Prompt = text + questionMark + hex.EncodeToString(tag[:4]) + "]"
	return p
}
