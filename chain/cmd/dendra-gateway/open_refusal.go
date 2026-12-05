package main

import (
	"errors"
	"regexp"
)

type openJobRefusal struct {
	error
	code, message string
}

func (e *openJobRefusal) Unwrap() error { return e.error }

// Match the chain's guards inside a transaction log or the SDK's simulation error.
// Only fixed messages from this table reach the HTTP client.
var openingGuards = []struct {
	pattern       *regexp.Regexp
	code, message string
}{
	{regexp.MustCompile(`(^|: |desc = )job refused: [0-9]+ miner\(s\) serving model `),
		"work_pool_unavailable", "The opening pool lacks enough eligible miners serving the requested model and its embedding model."},
	{regexp.MustCompile(`(^|: |desc = )job refused: [0-9]+ eligible miner\(s\) \(and present, when availability windows are armed\)`),
		"jury_pool_unavailable", "The opening pool lacks enough eligible audit participants for the required judge and embedding models."},
	{regexp.MustCompile(`(^|: |desc = )fee [0-9]+ below the minimum job fee [0-9]+ of model `),
		"job_fee_below_minimum", "The job fee is below the minimum for the requested model."},
	{regexp.MustCompile(`(^|: |desc = )fee too high for the optimistic Nash equilibrium: no miner that could be drawn stakes enough over its open jobs`),
		"no_covering_miner", "The chain found no eligible miner that could cover this fee together with its open jobs. This can mean an empty work pool, insufficient coverage, or an unreadable check."},
}

func explainOpenJobRefusal(err error, log string) error {
	for _, guard := range openingGuards {
		if guard.pattern.MatchString(log) {
			return &openJobRefusal{err, guard.code, guard.message}
		}
	}
	return err
}

func openingRefusal(err error) *openJobRefusal {
	var before *beforeEscrowError
	if errors.As(err, &before) {
		err = before.error
	}
	var refusal *openJobRefusal
	errors.As(err, &refusal)
	return refusal
}
