package main

import "strings"

// answerGiven says whether a reply holds an answer. A request has no expected result: any text that is not blank
// counts, and what the text says is the judges' concern, not the driver's.
func answerGiven(answer string) bool {
	return strings.TrimSpace(answer) != ""
}
