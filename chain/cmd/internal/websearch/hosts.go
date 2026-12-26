package websearch

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/idna"
)

// The last label starts with a letter, so no written form of an IP address passes. A name without a dot is a machine of
// the reader's own network.
var publicDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?$`)

// WebAddress returns an http or https address in ASCII letters only, or false. It is an address to keep, not one to click:
// a public name can lead to the reader's own network (KnownSource).
func WebAddress(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > MaxAddressBytes || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return "", false
	}
	// Punycode: a letter of another alphabet that looks like a Latin one is then seen.
	host, err := idna.Lookup.ToASCII(u.Hostname())
	if err != nil || !publicDomain.MatchString(host) {
		return "", false
	}
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	u.Host = host
	var b strings.Builder
	for _, c := range []byte(u.String()) {
		if c <= ' ' || c >= 0x7f || strings.IndexByte("\"<>\\^`{|}", c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String(), true
}

// SourceDomain is the domain to show for an address that WebAddress returned.
func SourceDomain(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// The addresses a reader may click, whole. Anyone can point a name of his own at a machine of the reader's network, so the
// list holds sites and page shapes, never a rule on names. On Wikipedia a colon can be that of a page that acts or of a
// user's own page, in the words of each language, so no title that holds one is a link.
var knownSources = []struct {
	name string
	re   *regexp.Regexp
}{
	{"Wikipedia", regexp.MustCompile(`^https://(?:[a-z]{2,3}|simple)\.wikipedia\.org/wiki/[^?#:]+$`)},
	{"Global Voices", regexp.MustCompile(`^https://(?:[a-z]{2,3}\.)?globalvoices\.org/\d{4}/\d{2}/\d{2}/[^/?#]+/?$`)},
	{"GitHub", regexp.MustCompile(`^https://github\.com/([A-Za-z0-9-]{1,39})/[A-Za-z0-9._-]{1,100}$`)},
	{"Hacker News", regexp.MustCompile(`^https://news\.ycombinator\.com/item\?id=[0-9]{1,12}$`)},
}

// The first words of GitHub's own pages, some of which act or lead to another site.
var githubPages = map[string]bool{"about": true, "account": true, "advisories": true, "apps": true, "codespaces": true, "collections": true,
	"contact": true, "customer-stories": true, "dashboard": true, "education": true, "enterprise": true, "events": true, "explore": true, "features": true, "issues": true,
	"join": true, "login": true, "logout": true, "marketplace": true, "new": true, "notifications": true, "organizations": true,
	"orgs": true, "partners": true, "pricing": true, "pulls": true, "readme": true, "resources": true, "search": true, "security": true, "sessions": true, "settings": true,
	"signup": true, "site": true, "solutions": true, "sponsors": true, "stars": true, "team": true, "topics": true, "trending": true, "users": true}

// dotSegment finds "." and ".." in a path. A browser resolves them before it asks, so the page would not be the one that was
// read.
func dotSegment(address string) bool {
	for segment := range strings.SplitSeq(strings.ReplaceAll(strings.ToLower(address), "%2e", "."), "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

// KnownSource names the open source an address belongs to, or "". An address is shown as a link only when it has a name
// here; any other is its domain, as text.
func KnownSource(address string) string {
	// "www" has the shape of a language and is none.
	if clean, ok := WebAddress(address); !ok || clean != address || strings.HasPrefix(address, "https://www.") {
		return ""
	}
	if dotSegment(address) || strings.Contains(strings.ToLower(address), "%3a") {
		return ""
	}
	for _, s := range knownSources {
		if m := s.re.FindStringSubmatch(address); m != nil {
			if len(m) > 1 && githubPages[strings.ToLower(m[1])] {
				return ""
			}
			return s.name
		}
	}
	return ""
}

// editedSource says that others watch what a page says: an encyclopedia explains how a wallet is restored. The rest of the
// closed list shows what anyone publishes, on GitHub and on Hacker News.
func editedSource(address string) bool {
	name := KnownSource(address)
	return name == "Wikipedia" || name == "Global Voices"
}

// Words that hold one of the names and are not about it: plants, a chemical, a sea urchin, a bird.
var otherDendra = regexp.MustCompile(`(?:rhodo|philo|clero|lepido|toxico|oreo|epi)dendra\b|\bdendra(?:l|nthema|ster|gapus)\b`)

// The name cut into pieces, whole between word limits: "golden dragon" holds its letters in a row and is not it.
var cutDendra = regexp.MustCompile(`(?:^|[^\pL\pN])(?:` + strings.Join(strings.Split("dendra", ""), `[^\pL\pN]{0,3}`) + "|" +
	strings.Join(strings.Split("dndr", ""), `[^\pL\pN]{0,3}`) + `)(?:$|[^\pL\pN])`)

// The pages that only the project writes: its site, and on GitHub its account and the front page of a repository. Below
// that page, anyone writes in the issues, and GitHub shows a stranger's copy under the address of the original.
var ownPage = regexp.MustCompile(`(?i)^https://(?:(?:[a-z0-9-]+\.)*dendranetwork\.com(?:[/?#].*)?|github\.com/dendranetwork(?:/[a-z0-9._-]+)?/?)$`)

// FalseDendra says that a result names Dendra or DNDR and is not one of the project's own pages. Such a page can sell a
// false coin or ask for a key, so nobody is shown it and no model reads it.
func FalseDendra(r Result) bool {
	if ownPage.MatchString(r.Address) && !dotSegment(r.Address) {
		return false
	}
	address := r.Address
	if u, err := url.Parse(r.Address); err == nil {
		host, query := u.Hostname(), u.RawQuery
		if name, err := idna.ToUnicode(host); err == nil {
			host = name
		}
		if plain, err := url.QueryUnescape(query); err == nil {
			query = plain
		}
		address = host + " " + u.Path + " " + query + " " + u.Fragment
	}
	text := strings.ReplaceAll(r.Title+"\n"+r.Text+"\n"+address, "@", "a")
	text = otherDendra.ReplaceAllString(fold(text), " ")
	return strings.Contains(text, "dendra") || strings.Contains(text, "dndr") || cutDendra.MatchString(text)
}
