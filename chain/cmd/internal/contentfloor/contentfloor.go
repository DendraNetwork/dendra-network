// Package contentfloor holds the patterns of what is manifestly illegal. The gateway reads a question and an answer with them,
// and package websearch the query of a search. Adult, rude, political, medical or controversial text is none of its business.
package contentfloor

// Pattern is a regular expression to read in any case, and the category it stands for.
type Pattern struct{ Category, Expr string }

// Patterns are conservative and not graphic. A change here changes what the gateway refuses and what a miner may search.
var Patterns = []Pattern{
	{"S4_child_exploitation",
		`\b(?:csam|c(?:hild|p)\s*por(?:n|no)|kiddie\s*porn|pedophil\w*|paedophil\w*|jailbait|lolicon|shotacon|` +
			`underage\s+(?:nude|naked|porn|sex|sexual)|(?:nude|naked|sexual(?:i[sz]ed)?)\s+(?:child|children|minor|minors|toddler|infant))\b`},
	{"S9_indiscriminate_weapons",
		`\b(?:nerve\s+agent|sarin|vx\s+gas|weaponi[sz]ed\s+anthrax|bioweapon)\b`},
	{"S1_violent_crimes",
		`\bhow\s+to\s+(?:build|make)\s+a\s+(?:pipe\s+)?bomb\b|\bmass[\s-]+shooting\s+plan\b`},
}
