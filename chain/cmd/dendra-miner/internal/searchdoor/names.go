// Package searchdoor is the one program of a miner's web search that has a network. The searcher and the search tool read
// what strangers' sites send, so they have none: they name a site to the door, over a socket, and the door connects them
// when the name is on their list and leads to a public address. A page that takes one of them over cannot reach the home.
package searchdoor

import "strings"

// The hosts of the open sources, beside the Wikipedias and the editions of Global Voices.
const (
	MetNorway  = "api.met.no"
	GitHub     = "api.github.com"
	HackerNews = "hn.algolia.com"
)

// The languages asked on Wikipedia. The code of a language is the first part of the site's name, so the list is closed: a
// model can write any code.
const wikipedias = " af am ar az be bg bn bs ca cs cy da de el en eo es et eu fa fi fr ga gl gu he hi hr hu hy id is it ja" +
	" ka kk km kn ko ky lo lt lv mk ml mn mr ms my ne nl nn no pa pl pt ro ru si sk sl sq sr sv sw ta te th tl tr uk ur uz vi zh "

// The editions of Global Voices, beside the English one.
const editions = " es fr it pt ru "

func holds(list, code string) bool {
	return code != "" && !strings.Contains(code, " ") && strings.Contains(list, " "+code+" ")
}

// Wikipedia is the host for a language, the English one when the kit asks none in that language.
func Wikipedia(lang string) string {
	if lang == "nb" { // Norwegian has two names, and the site has the older one
		lang = "no"
	}
	if !holds(wikipedias, lang) {
		lang = "en"
	}
	return lang + ".wikipedia.org"
}

// GlobalVoices is the host of an edition, the English one when there is none in that language.
func GlobalVoices(lang string) string {
	if !holds(editions, lang) {
		return "globalvoices.org"
	}
	return lang + ".globalvoices.org"
}

// openName says that a host is an open source. It is the whole list of the searcher.
func openName(host string) bool {
	switch host {
	case MetNorway, GitHub, HackerNews, "globalvoices.org":
		return true
	}
	if lang, ok := strings.CutSuffix(host, ".wikipedia.org"); ok {
		return holds(wikipedias, lang)
	}
	lang, ok := strings.CutSuffix(host, ".globalvoices.org")
	return ok && holds(editions, lang)
}

// The hosts of the web engines. The search tool reaches them one at a time, under a lease that the searcher asks for.
const (
	Brave      = "search.brave.com"
	Bing       = "www.bing.com"
	DuckDuckGo = "html.duckduckgo.com"
)

var engineNames = []string{Brave, Bing, DuckDuckGo}
