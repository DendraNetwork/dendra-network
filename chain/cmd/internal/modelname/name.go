// Package modelname separates registry IDs from the names shown to readers.
package modelname

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keep the grammar of x/modelregistry/types/model.go::ValidateModelId.
const MaxIDLen = 128

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

func ValidID(id string) bool {
	return len(id) <= MaxIDLen && idPattern.MatchString(id)
}

var (
	word  = regexp.MustCompile(`^[a-zA-Z]{3}`)
	build = regexp.MustCompile(`(?i)^(it|instruct|chat|qat|q[0-9].*|unquantized|abliterated|uncensored|gguf)$`)
)

// FromRepo follows sites/app/index.html::modelName on the weights repository.
func FromRepo(repo string) string {
	cut := strings.LastIndexByte(repo, '/')
	org, _, _ := strings.Cut(repo[:max(cut, 0)], "-")
	parts := strings.Split(repo[cut+1:], "-")
	if len(parts) > 1 && strings.EqualFold(org, parts[0]) && word.MatchString(parts[1]) {
		parts = parts[1:]
	}
	kept := parts[:0]
	for _, part := range parts {
		if build.MatchString(part) {
			break
		}
		if part != "" {
			kept = append(kept, part)
		}
	}
	name := strings.Join(kept, " ")
	first, n := utf8.DecodeRuneInString(name)
	if n == 0 {
		return ""
	}
	return string(unicode.ToUpper(first)) + name[n:]
}
