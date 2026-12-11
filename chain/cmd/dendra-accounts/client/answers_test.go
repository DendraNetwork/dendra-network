package main

import "testing"

func TestAnswerGiven(t *testing.T) {
	for answer, want := range map[string]bool{
		"Lighthouses guide ships at night. Their light can be seen far away.": true,
		"42":      true,
		"":        false,
		" ":       false,
		"\n\t\r ": false,
	} {
		if got := answerGiven(answer); got != want {
			t.Errorf("%q is %v, want %v", answer, got, want)
		}
	}
}
