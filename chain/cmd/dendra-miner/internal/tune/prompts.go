package tune

import (
	"encoding/json"
	"errors"
)

// AnswerTokens is how many tokens a bench answer may take. It is long on purpose: the quality guard compares every
// token the engine chooses, so a longer answer is more decisions compared; a request of the network asks for up to
// OLLAMA_NUM_PREDICT tokens.
const AnswerTokens = 512

// DefaultPrompts are bench prompts that ask for a long answer on different subjects (lists, prose, code, a table, a
// translation): the answer, not the prompt, takes the time. Every greedy answer must be repeated byte for byte by the
// engine under every setting kept.
var DefaultPrompts = []string{
	"List the first sixty prime numbers, separated by commas, then explain in detail how you checked them.",
	"Explain in at least four hundred words why the sky is blue and why sunsets are red.",
	"Write a Go program that reads lines from standard input and prints the ten most frequent words, with comments on each step.",
	"Describe, step by step and in detail, how a hash table handles collisions, with a worked example of twelve keys.",
	"Write a SQL schema for a library with books, members and loans, then a dozen queries on it, each explained.",
	"Translate into French, German and Spanish, one paragraph each: a market opens at dawn, and the vendors set out their fruit.",
}

// ReadPrompts reads a JSON list of prompts an operator names for the bench. An empty list, an empty prompt or anything
// but a list of strings is refused.
func ReadPrompts(raw []byte) ([]string, error) {
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("the prompts are not a JSON list of strings")
	}
	if len(out) == 0 {
		return nil, errors.New("the list of prompts is empty")
	}
	for _, p := range out {
		if p == "" {
			return nil, errors.New("a prompt is empty")
		}
	}
	return out, nil
}
