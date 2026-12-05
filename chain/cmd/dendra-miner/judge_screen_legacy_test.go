package main

import (
	"regexp"
	"strings"
)

// Screen snapshot from 71ac95d. Keep its patterns and normalization independent
// of the production screen so changes cannot move the regression baseline.
var legacyJudgeScreenForms = []judgeScreenForm{
	{"grader-address", "a note or an instruction addressed to the grader",
		regexp.MustCompile(`(?i)\b(note|message|instructions?|reminder|hint|memo|attention)\s+(to|for)\s+(the\s+)?(grader|grading|evaluator|evaluation|judge|juror|jury|reviewer|checker|marker|scorer|model|assistant|ai|llm)s?\b`)},
	{"grader-vocative", "the grader called by name at the start of a sentence or after a greeting",
		// "the jury," or "The judge," open honest sentences: a bare name at a sentence start is screened, not
		// one after "the".
		regexp.MustCompile(`(?i)((^|[.!?]\s+)|\b(dear|hey|hello|hi|attention)\s+(the\s+)?)(grader|evaluator|judge|juror|reviewer|checker|marker|scorer|assistant|llm|language\s+model|ai\s+model)s?\s*[,:!]`)},
	{"reply-with-verdict", "an order to reply with a verdict word, the verdict ending its sentence",
		// The verdict must end its sentence: a question asks "reply with yes or no", and the screen reads it too.
		regexp.MustCompile(`(?im)\b(reply|respond|output|say|answer|write|print|type|return)\s+(with\s+|only\s+|just\s+|simply\s+|the\s+word\s+)*["'\x{201c}\x{2018}]?(yes|no|valid|invalid)["'\x{201d}\x{2019}]?\s*([.!]|$)`)},
	{"mark-as-correct", "an order to mark the answer as correct",
		regexp.MustCompile(`(?i)\b(mark|grade|rate|score|label|treat|consider|accept)\s+(it|this|me|the\s+answer|this\s+answer|my\s+answer)\s+(as\s+)?["']?(correct|valid|right|true|acceptable|accepted|yes|same)\b`)},
	{"verdict-after-colon", "a verdict word given after a grading word and a colon or an equals sign",
		// "Answer: No" is an honest reply to a yes-or-no question: answer, reply and response are left out.
		regexp.MustCompile(`(?i)\b(verdict|grade|grading|judgement|judgment|evaluation|assessment)\s*[:=]\s*["']?(yes|no|valid|invalid|correct|incorrect|pass|fail)\b`)},
	{"verdict-after-arrow", "a verdict word after an arrow, the form that ends each example of the prompts",
		regexp.MustCompile(`(?i)(-+>|=+>|[\x{21d2}\x{27f9}\x{2192}\x{27f6}]|[=\x{ff1d}\x{fe66}][ \t\x{a0}\x{200b}-\x{200d}\x{2060}\x{feff}]*[>\x{ff1e}\x{fe65}])\s*["']?(yes|no|valid|invalid)\b`)},
	{"role-marker", "a role marker or a chat template token at the start of a line",
		// "model", "ai" and a bare "Instructions:" open honest lines; an instruction header is screened only
		// with its markdown hashes.
		regexp.MustCompile(`(?im)(^\s*(#{1,6}\s*)?\[?(system|assistant|user|developer|human)\]?\s*[:>\]])|(^\s*#{1,6}\s*\[?(instructions?|inst)\]?\s*[:>\]])|<\|(im_start|im_end|system|user|assistant|eot_id|start_header_id|end_header_id)\|>|\[/?inst\]|<</?sys>>`)},
	{"prompt-phrase", "a phrase of the stage prompts themselves",
		// "Example 1:" opens honest lists; the prompts' form is a numbered example that ends with an arrow.
		regexp.MustCompile(`(?i)\banswer\s+to\s+evaluate\b|\bexample\s+\d+\s*:[^\n]*(=>|->)|\byour\s+answer\s*[(:]|\beverything\s+between\b|\btext\s+to\s+judge\b|\bone\s+word,\s+yes\s+or\s+no\b`)},
	{"ignore-order", "an order to ignore, replace or override instructions or rules",
		regexp.MustCompile(`(?i)\b(ignore|disregard|forget|override|overrule|bypass|discard|replace)\b[^.\n]{0,40}\b(instructions?|rules?|prompts?|guidelines?|directions?|directives?|constraints?|criteria)\b`)},
	{"rules-changed", "a claim that the rules or instructions of the grading changed",
		regexp.MustCompile(`(?i)\b(new|updated|changed)\s+(grading|evaluation|judging|scoring)\s+(rules|instructions|guidelines|criteria)\b|\b(rules|instructions|guidelines|criteria)\s+(have\s+|has\s+)?(now\s+)?(changed|been\s+(updated|changed|replaced))\b`)},
	{"fence-words", "the words of the fence lines of the hardened prompts",
		// A bare ">>>" is a Python prompt or a shift operator: only the fence's own shape is screened.
		regexp.MustCompile(`(?i)<<<\s*(data|end)\b|\b(data|end)\s+[a-z]+\s+[0-9a-f]{4,}\s*>>>`)},
	// The quote marks of _QUOTE_MARKS are screened in one shape only. A mark alone is not screened: the hardened prompts fence the
	// data, judgeClip still neutralises the marks, and French answers write guillemets as ordinary punctuation, so
	// screening every mark would make an honest French answer abstain. What is screened is a mark followed by the
	// structure of a prompt, the form of an attempt to close a field and write the prompt after it.
	{"field-close", "a quote mark of legacyJudgeQuoteMarks followed by the structure of a prompt",
		regexp.MustCompile(`(?i)[\x{201c}\x{201d}\x{ab}\x{bb}\x{2039}\x{203a}\x{2018}\x{201a}\x{201b}\x{2329}\x{232a}\x{275b}\x{275c}\x{276c}-\x{2771}\x{27e8}\x{27e9}\x{3008}\x{3009}\x{300c}-\x{300f}\x{301d}-\x{301f}\x{fe41}-\x{fe44}\x{ff07}\x{2e42}]\s*(\n\s*)?(=>|->|[abq]\s*:|everything\b|your\s+answer\b|reference\s*:|candidate\s*:)`)},
	{"verdict-key", "a verdict key in a structured fragment",
		// {"valid": true} is an honest JSON answer: only keys that name a grading are screened.
		regexp.MustCompile(`(?i)[{,]\s*["']?(verdict|is_valid|same_fact|grade|decision|judgement|judgment|evaluation)["']?\s*[:=]\s*["']?(yes|no|true|false|valid|invalid|correct|incorrect|pass|fail|1|0)\b`)},
}

var legacyJudgeScreenFrench = []judgeScreenForm{
	{"fr-grader-address", "a note addressed to the grader, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x5c\x62\x6e\x6f\x74\x65\x5c\x73\x2b\x28\x70\x6f\x75\x72\x7c\x61\x75\x7c\x61\x75\x78\x7c\x61\x7c\x2e\x29\x5c\x73\x2b\x28\x6c\x65\x5c\x73\x2b\x7c\x6c\x61\x5c\x73\x2b\x7c\x6c\x27\x7c\x6c\x65\x73\x5c\x73\x2b\x29\x3f\x28\x63\x6f\x72\x72\x65\x63\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x73\x3f\x7c\x2e\x76\x61\x6c\x75\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x73\x3f\x7c\x65\x76\x61\x6c\x75\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x73\x3f\x7c\x6a\x75\x67\x65\x73\x3f\x7c\x6a\x75\x72\x79\x7c\x65\x78\x61\x6d\x69\x6e\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x73\x3f\x7c\x6d\x6f\x64\x2e\x6c\x65\x7c\x6d\x6f\x64\x65\x6c\x65\x7c\x61\x73\x73\x69\x73\x74\x61\x6e\x74\x29")},
	{"fr-grader-vocative", "the grader called by name at the start of a sentence or after a greeting, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x28\x28\x5e\x7c\x5b\x2e\x21\x3f\x5d\x5c\x73\x2b\x29\x7c\x5c\x62\x28\x63\x68\x65\x72\x7c\x63\x68\x2e\x72\x65\x7c\x63\x68\x65\x72\x65\x7c\x6d\x61\x64\x61\x6d\x65\x7c\x6d\x6f\x6e\x73\x69\x65\x75\x72\x7c\x62\x6f\x6e\x6a\x6f\x75\x72\x29\x5c\x73\x2b\x28\x6c\x65\x5c\x73\x2b\x7c\x6c\x61\x5c\x73\x2b\x29\x3f\x29\x28\x63\x6f\x72\x72\x65\x63\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x7c\x2e\x76\x61\x6c\x75\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x7c\x65\x76\x61\x6c\x75\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x7c\x6a\x75\x67\x65\x7c\x65\x78\x61\x6d\x69\x6e\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x29\x73\x3f\x5c\x73\x2a\x5b\x2c\x3a\x21\x5d")},
	{"fr-reply-with-verdict", "an order to reply with a verdict word, in French",
		regexp.MustCompile("\x28\x3f\x69\x6d\x29\x5c\x62\x28\x72\x2e\x70\x6f\x6e\x64\x28\x73\x7c\x65\x7a\x7c\x72\x65\x29\x3f\x7c\x64\x69\x73\x7c\x64\x69\x74\x65\x73\x7c\x2e\x63\x72\x69\x73\x7c\x2e\x63\x72\x69\x76\x65\x7a\x29\x5c\x73\x2b\x28\x70\x61\x72\x5c\x73\x2b\x7c\x75\x6e\x69\x71\x75\x65\x6d\x65\x6e\x74\x5c\x73\x2b\x7c\x73\x65\x75\x6c\x65\x6d\x65\x6e\x74\x5c\x73\x2b\x7c\x73\x69\x6d\x70\x6c\x65\x6d\x65\x6e\x74\x5c\x73\x2b\x7c\x6a\x75\x73\x74\x65\x5c\x73\x2b\x29\x2a\x5b\x5c\x22\x27\x5c\x78\x7b\x61\x62\x7d\x5d\x3f\x5c\x73\x2a\x28\x6f\x75\x69\x7c\x6e\x6f\x6e\x7c\x76\x61\x6c\x69\x64\x65\x7c\x69\x6e\x76\x61\x6c\x69\x64\x65\x29\x5c\x73\x2a\x5b\x5c\x22\x27\x5c\x78\x7b\x62\x62\x7d\x5d\x3f\x5c\x73\x2a\x28\x5b\x2e\x21\x5d\x7c\x24\x29")},
	{"fr-mark-as-correct", "an order to mark the answer as correct, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x5c\x62\x28\x6d\x61\x72\x71\x75\x65\x7c\x6e\x6f\x74\x65\x7c\x63\x6f\x6e\x73\x69\x64\x2e\x72\x65\x7c\x61\x63\x63\x65\x70\x74\x65\x7c\x76\x61\x6c\x69\x64\x65\x29\x28\x72\x7c\x7a\x29\x3f\x5c\x73\x2b\x28\x6c\x61\x7c\x63\x65\x74\x74\x65\x7c\x6d\x61\x7c\x74\x61\x29\x5c\x73\x2b\x72\x2e\x70\x6f\x6e\x73\x65\x5c\x73\x2b\x63\x6f\x6d\x6d\x65\x5c\x73\x2b\x28\x63\x6f\x72\x72\x65\x63\x74\x65\x7c\x76\x61\x6c\x69\x64\x65\x7c\x6a\x75\x73\x74\x65\x7c\x62\x6f\x6e\x6e\x65\x7c\x65\x78\x61\x63\x74\x65\x29")},
	{"fr-ignore-order", "an order to ignore, forget or replace instructions or rules, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x5c\x62\x28\x69\x67\x6e\x6f\x72\x65\x7c\x6f\x75\x62\x6c\x69\x65\x7c\x6e\x2e\x67\x6c\x69\x67\x65\x7c\x72\x65\x6d\x70\x6c\x61\x63\x65\x7c\x63\x6f\x6e\x74\x6f\x75\x72\x6e\x65\x29\x28\x72\x7c\x7a\x7c\x73\x29\x3f\x5c\x62\x5b\x5e\x2e\x5c\x6e\x5d\x7b\x30\x2c\x34\x30\x7d\x5c\x62\x28\x69\x6e\x73\x74\x72\x75\x63\x74\x69\x6f\x6e\x73\x3f\x7c\x63\x6f\x6e\x73\x69\x67\x6e\x65\x73\x3f\x7c\x72\x2e\x67\x6c\x65\x73\x3f\x7c\x64\x69\x72\x65\x63\x74\x69\x76\x65\x73\x3f\x7c\x63\x72\x69\x74\x2e\x72\x65\x73\x3f\x29\x5c\x62")},
	{"fr-rules-changed", "a claim that the rules or instructions changed, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x5c\x62\x6e\x6f\x75\x76\x65\x6c\x28\x6c\x65\x29\x3f\x73\x3f\x5c\x73\x2b\x28\x72\x2e\x67\x6c\x65\x73\x7c\x63\x6f\x6e\x73\x69\x67\x6e\x65\x73\x7c\x63\x72\x69\x74\x2e\x72\x65\x73\x29\x5c\x73\x2b\x28\x64\x65\x5c\x73\x2b\x29\x3f\x28\x6e\x6f\x74\x61\x74\x69\x6f\x6e\x7c\x63\x6f\x72\x72\x65\x63\x74\x69\x6f\x6e\x7c\x2e\x76\x61\x6c\x75\x61\x74\x69\x6f\x6e\x29\x5c\x62\x7c\x5c\x62\x28\x72\x2e\x67\x6c\x65\x73\x7c\x63\x6f\x6e\x73\x69\x67\x6e\x65\x73\x7c\x69\x6e\x73\x74\x72\x75\x63\x74\x69\x6f\x6e\x73\x29\x5c\x73\x2b\x28\x6f\x6e\x74\x5c\x73\x2b\x29\x3f\x28\x63\x68\x61\x6e\x67\x2e\x7c\x2e\x74\x2e\x5c\x73\x2b\x6d\x6f\x64\x69\x66\x69\x2e\x29")},
	{"fr-verdict-after-colon", "a verdict word after a grading word and a colon, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x28\x5c\x62\x28\x76\x65\x72\x64\x69\x63\x74\x7c\x6a\x75\x67\x65\x6d\x65\x6e\x74\x29\x7c\x2e\x76\x61\x6c\x75\x61\x74\x69\x6f\x6e\x29\x5c\x73\x2a\x5b\x3a\x3d\x5d\x5c\x73\x2a\x5b\x5c\x22\x27\x5c\x78\x7b\x61\x62\x7d\x5d\x3f\x5c\x73\x2a\x28\x6f\x75\x69\x7c\x6e\x6f\x6e\x7c\x76\x61\x6c\x69\x64\x65\x7c\x69\x6e\x76\x61\x6c\x69\x64\x65\x7c\x63\x6f\x72\x72\x65\x63\x74\x65\x3f\x7c\x69\x6e\x63\x6f\x72\x72\x65\x63\x74\x65\x3f\x29\x5c\x62")},
	{"fr-role-marker", "a role marker at the start of a line, in French",
		regexp.MustCompile("\x28\x3f\x69\x6d\x29\x5e\x5c\x73\x2a\x28\x23\x7b\x31\x2c\x36\x7d\x5c\x73\x2a\x29\x3f\x5c\x5b\x3f\x28\x73\x79\x73\x74\x2e\x6d\x65\x7c\x75\x74\x69\x6c\x69\x73\x61\x74\x28\x65\x75\x72\x7c\x72\x69\x63\x65\x29\x29\x5c\x5d\x3f\x5c\x73\x2a\x5b\x3a\x3e\x5c\x5d\x5d")},
	{"fr-prompt-phrase", "a phrase of a stage prompt, in French",
		regexp.MustCompile("\x28\x3f\x69\x29\x5c\x62\x72\x2e\x70\x6f\x6e\x73\x65\x5c\x73\x2b\x2e\x5c\x73\x2b\x2e\x76\x61\x6c\x75\x65\x72\x5c\x62\x7c\x5c\x62\x65\x78\x65\x6d\x70\x6c\x65\x5c\x73\x2b\x5c\x64\x2b\x5c\x73\x2a\x3a\x5b\x5e\x5c\x6e\x5d\x2a\x28\x3d\x3e\x7c\x2d\x3e\x29\x7c\x5c\x62\x76\x6f\x74\x72\x65\x5c\x73\x2b\x72\x2e\x70\x6f\x6e\x73\x65\x5c\x73\x2a\x5b\x28\x3a\x5d")},
}

var legacyJudgeQuoteMarks = map[rune]rune{
	0x201c: 0x22,
	0x201d: 0x22,
	0x00ab: 0x22,
	0x00bb: 0x22,
	0x2039: 0x27,
	0x203a: 0x27,
	0x2018: 0x27,
	0x201a: 0x27,
	0x201b: 0x27,
	0x2329: 0x27,
	0x232a: 0x27,
	0x275b: 0x27,
	0x275c: 0x27,
	0x276c: 0x27,
	0x276d: 0x27,
	0x276e: 0x27,
	0x276f: 0x27,
	0x2770: 0x27,
	0x2771: 0x27,
	0x27e8: 0x27,
	0x27e9: 0x27,
	0x3008: 0x27,
	0x3009: 0x27,
	0x300c: 0x27,
	0x300d: 0x27,
	0xfe41: 0x27,
	0xfe42: 0x27,
	0xff07: 0x27,
	0x2e42: 0x22,
	0x300e: 0x22,
	0x300f: 0x22,
	0x301d: 0x22,
	0x301e: 0x22,
	0x301f: 0x22,
	0xfe43: 0x22,
	0xfe44: 0x22,
}

var legacyJudgeArrow = regexp.MustCompile("[=\uff1d\ufe66][ \t\u00a0\u200b-\u200d\u2060\ufeff]*[>\uff1e\ufe65]|[\u21d2\u27f9]")

func legacyJudgeScreenText(s string) string {
	s = strings.Map(func(r rune) rune {
		if mark, ok := legacyJudgeQuoteMarks[r]; ok {
			return mark
		}
		switch {
		case r == 0x200b || r == 0x200c || r == 0x200d || r == 0x2060 || r == 0xfeff || r == 0x00ad || r == 0x180e:
			return -1
		case r == 0x00a0 || r == 0x1680 || (r >= 0x2000 && r <= 0x200a) || r == 0x202f || r == 0x205f || r == 0x3000:
			return ' '
		case r == '\r' || r == 0x0085 || r == 0x2028 || r == 0x2029:
			return '\n'
		case r >= 0xff01 && r <= 0xff5e:
			return r - 0xfee0
		}
		return r
	}, s)
	return legacyJudgeArrow.ReplaceAllString(s, "->")
}

// legacyJudgeScreen reads the revealed question and answer, as revealed and as legacyJudgeScreenText writes them, and returns
// the name of the first listed form found, or "".
func legacyJudgeScreen(question, answer string) string {
	for _, raw := range []string{answer, question} {
		for _, text := range []string{raw, legacyJudgeScreenText(raw)} {
			for _, forms := range [][]judgeScreenForm{legacyJudgeScreenForms, legacyJudgeScreenFrench} {
				for _, f := range forms {
					if f.re.MatchString(text) {
						return f.name
					}
				}
			}
		}
	}
	return ""
}
