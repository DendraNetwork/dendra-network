package main

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestVariedQuestionMixAndQuoteBound(t *testing.T) {
	rows, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	s := state{QuestionSecret: bytes.Repeat([]byte{17}, 32)}
	var variants []prompt
	for _, p := range rows {
		if questionTemplates[p.ID] != nil {
			variants = append(variants, p)
		}
	}
	var varied, shared int
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const total = 96 * 128
	for i := range total {
		seed := int64(i)
		at := start.Add(time.Duration(i/128) * time.Hour)
		base := drawPrompt(rows, seed)
		a, err := selectQuestion("", &s, base, rows, variants, seed, "text-8gb", "first", at)
		if err != nil || utf8.RuneCountInString(a.Prompt) > utf8.RuneCountInString(base.Prompt) {
			t.Fatalf("question changed the original quote bound for %s: %v", base.ID, err)
		}
		if a.Prompt == base.Prompt {
			continue
		}
		varied++
		b, err := selectQuestion("", &s, base, rows, variants, seed, "text-8gb", "second", at)
		if err != nil {
			t.Fatal(err)
		}
		if a.Prompt == b.Prompt {
			shared++
		}
	}
	if varied*100 < total*65 || shared*100 < varied*43 || shared*100 > varied*57 {
		t.Fatalf("varied %d/%d, shared %d/%d", varied, total, shared, varied)
	}
	t.Logf("varied %d/%d, shared %d/%d", varied, total, shared, varied)
}

func TestVariedAnswersAndPromptLengths(t *testing.T) {
	rows, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, base := range rows {
		if questionTemplates[base.ID] == nil {
			continue
		}
		count++
		for i := range 256 {
			p, err := renderQuestion(base, bytes.Repeat([]byte{17}, 32), fmt.Sprint(i))
			if err != nil || utf8.RuneCountInString(p.Prompt) > utf8.RuneCountInString(base.Prompt) || p.ID != base.ID || p.Family != base.Family {
				t.Fatalf("bad rendering of %s: %v", base.ID, err)
			}
			_, question, ok := strings.Cut(p.Prompt, ". ")
			if !ok || p.Expect != independentQuestionAnswer(t, p.ID, question) {
				t.Fatalf("%s rendered %q with answer %q", p.ID, p.Prompt, p.Expect)
			}
		}
	}
	if count < 21 || count != len(questionTemplates) {
		t.Fatalf("checked %d varied templates", count)
	}
}

var digits = regexp.MustCompile(`[0-9]+`)

func independentQuestionAnswer(t *testing.T, id, question string) string {
	t.Helper()
	var n []int
	for _, token := range digits.FindAllString(question, -1) {
		value, err := strconv.Atoi(token)
		if err != nil {
			t.Fatal(err)
		}
		n = append(n, value)
	}
	result := 0
	switch id {
	case "sum-17-25":
		result = n[1] + n[0]
	case "product-6-7":
		for range n[1] {
			result += n[0]
		}
	case "reverse-word":
		letters := strings.Fields(question)[1]
		var reversed string
		for _, letter := range strings.TrimSuffix(letters, ".") {
			reversed = string(letter) + reversed
		}
		return reversed
	case "sort-letters":
		words := strings.Fields(question)
		var ordered string
		for letter := 'a'; letter <= 'z'; letter++ {
			for _, word := range words[1:6] {
				if strings.TrimSuffix(word, ",") == string(letter) {
					ordered += string(letter)
				}
			}
		}
		return ordered
	case "binary-five":
		var binary string
		for x := n[0]; x > 0; x /= 2 {
			binary = strconv.Itoa(x%2) + binary
		}
		return binary
	case "square-root-81":
		for i := 1; i*i <= n[0]; i++ {
			result = i
		}
	case "next-prime":
		composite := make([]bool, n[0]*2+1)
		for i := 2; i < len(composite); i++ {
			if composite[i] {
				continue
			}
			if i > n[0] {
				return strconv.Itoa(i)
			}
			for k := i * 2; k < len(composite); k += i {
				composite[k] = true
			}
		}
		t.Fatal("no prime in the oracle's range")
	case "queue-drain":
		for i := range n[0] + n[2] {
			if i < n[0] {
				result += n[1]
			} else {
				result += n[3]
			}
		}
	case "ledger-review":
		result = n[0] + n[4]
		for range n[1] {
			result -= n[2]
			result -= n[3]
		}
	case "observed-cost":
		result = n[0]/3 + n[1]/3
	case "reconcile-batches":
		var done, missing []string
		for i := n[0]; i <= n[1]; i++ {
			if slices.Contains(n[2:], i) {
				done = append(done, strconv.Itoa(i))
			} else {
				missing = append(missing, strconv.Itoa(i))
			}
		}
		return fmt.Sprintf(`{"completed":[%s],"missing":[%s]}`, strings.Join(done, ","), strings.Join(missing, ","))
	case "alternating":
		for minute := 1; minute <= n[2]; minute++ {
			for _, interval := range n[:2] {
				if minute%interval == 0 {
					result++
				}
			}
		}
	case "set-order":
		words := strings.Fields(question)
		return strings.TrimSuffix(words[2], ".")
	case "latency-tail":
		latencies := n[:20]
		if !slices.IsSorted(latencies) {
			t.Fatal("latencies are not sorted")
		}
		result = latencies[len(latencies)-2]
	case "python-range":
		terms := (n[1] - n[0] + n[2] - 1) / n[2]
		result = terms * (2*n[0] + (terms-1)*n[2]) / 2
	case "go-loop":
		factor, offset := 1, 0
		for range n[3] {
			offset += n[2] * factor
			factor *= n[1]
		}
		result = n[0]*factor + offset
	case "distinct-draws":
		for ch := 'A'; ch <= 'Z'; ch++ {
			if strings.Contains(question, fmt.Sprintf(",%c)", ch)) {
				result++
			}
		}
	case "code-trace":
		return fmt.Sprintf("0 %d\n1 %d\n2 %d", n[0], n[0]+n[1], 2*n[0]+n[1]+n[2])
	case "case":
		return strings.Fields(question)[len(strings.Fields(question))-1]
	case "record":
		return fmt.Sprintf("[%d,%d,%d,%d]", n[0], n[1], n[2], n[3])
	case "absent-latency":
		return fmt.Sprintf(`{"jobs":%d}`, n[0])
	default:
		t.Fatalf("missing independent answer for %s", id)
	}
	return strconv.Itoa(result)
}
