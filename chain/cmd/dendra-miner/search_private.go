package main

import (
	"regexp"
	"strings"
	"unicode"

	bip39 "github.com/cosmos/go-bip39"
	"golang.org/x/text/unicode/norm"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// A query leaves under the address of this miner, for sites that keep it. The model chooses its words, and a person may have
// written a secret above. What opens a wallet, an account or a card never leaves. A name or a street can: only the model can
// tell whether the question needs it.

const (
	phraseRun = 10 // words of a recovery phrase in a row; the shortest phrase has 12, and some may be missing
	hexGroups = 48 // figures of a key written in groups
)

var (
	mailAddress = regexp.MustCompile(`[^\s@]@[^\s@]+\.[^\s@.]`)
	hexRun      = regexp.MustCompile(`(?i)(?:0x)?[0-9a-f]{32,}`)
	hexGroup    = regexp.MustCompile(`(?i)\b[0-9a-f]{4,}(?:[ :-]+[0-9a-f]{4,})+\b`)
	secretRun   = regexp.MustCompile(`[A-Za-z0-9_+/=]{40,}`)
	// Keys of well-known services that are shorter than a secretRun, or cut by a dash.
	serviceKey  = regexp.MustCompile(`\b(?:(?:AKIA|ASIA)[0-9A-Z]{16}\b|AIza[0-9A-Za-z_-]{30,}|[rs]k_(?:live|test)_[0-9A-Za-z]{16,}|xox[a-z]-[0-9A-Za-z-]{10,}|(?:sk|glpat)-[0-9A-Za-z_-]{20,})`)
	digitGroups = regexp.MustCompile(`\d+(?:[ .-]\d+)*`)
	secretNamed = regexp.MustCompile(`(?i)\b(?:pass(?:word|phrase|code)|pwd|(?:api|secret|private) ?key|mot de passe|contrase\x{f1}a|passwort|senha)\s*[:=]\s*\S`)

	phraseWords = func() map[string]bool {
		words := map[string]bool{}
		for _, word := range bip39.EnglishWordList {
			words[word] = true
		}
		return words
	}()
)

// privateWords says whether a text holds something that must stay on the machine.
func privateWords(s string) bool {
	s = norm.NFKC.String(websearch.CleanText(s))
	return mailAddress.MatchString(s) || secretNamed.MatchString(s) || recoveryPhrase(s) || secretKey(s) || cardNumber(s)
}

func recoveryPhrase(s string) bool {
	run := 0
	for _, word := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if run++; !phraseWords[word] {
			run = 0
		}
		if run == phraseRun {
			return true
		}
	}
	return false
}

func secretKey(s string) bool {
	for _, found := range hexRun.FindAllString(s, -1) {
		// The address of an account is public, and is the one long number that people look for.
		if mixed(found) && !(len(found) == len("0x")+40 && strings.HasPrefix(strings.ToLower(found), "0x")) {
			return true
		}
	}
	for _, found := range hexGroup.FindAllString(s, -1) {
		if mixed(found) && len(strings.Map(func(r rune) rune {
			if strings.ContainsRune(" :-", r) {
				return -1
			}
			return r
		}, found)) >= hexGroups {
			return true
		}
	}
	for _, found := range secretRun.FindAllString(s, -1) {
		if mixed(found) && !strings.HasPrefix(found, "0x") {
			return true
		}
	}
	return serviceKey.MatchString(s)
}

// mixed says whether a text has letters and several digits, as a secret does and a long word does not.
func mixed(s string) bool {
	digits := 0
	for _, r := range s {
		if unicode.IsDigit(r) {
			digits++
		}
	}
	return digits >= 4 && strings.ContainsFunc(strings.TrimPrefix(s, "0x"), unicode.IsLetter)
}

// cardNumber looks for a number of a payment card, in one piece or in the groups printed on it.
func cardNumber(s string) bool {
	for _, found := range digitGroups.FindAllString(s, -1) {
		groups := strings.FieldsFunc(found, func(r rune) bool { return !unicode.IsDigit(r) })
		for i, group := range groups {
			if len(group) >= 13 && len(group) <= 19 && isCard(group) {
				return true
			}
			for _, sizes := range [][]int{{4, 4, 4, 4}, {4, 4, 4, 4, 3}, {4, 6, 5}} {
				if len(groups)-i < len(sizes) {
					continue
				}
				fits := true
				for n, size := range sizes {
					fits = fits && len(groups[i+n]) == size
				}
				if fits && isCard(strings.Join(groups[i:i+len(sizes)], "")) {
					return true
				}
			}
		}
	}
	return false
}

// isCard checks the first digits, which name the issuer, and the last one, which is computed from the others.
func isCard(digits string) bool {
	if first := digits[:4]; !strings.Contains("3456", first[:1]) && (first < "2221" || first > "2720") {
		return false
	}
	sum := 0
	for i := range len(digits) {
		d := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}
