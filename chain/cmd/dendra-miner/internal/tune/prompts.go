package tune

import (
	"encoding/json"
	"errors"
)

// Leave enough tokens for differences between candidate answers to appear.
const AnswerTokens = 512

// DefaultPrompts exercise long answers across several subjects.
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
