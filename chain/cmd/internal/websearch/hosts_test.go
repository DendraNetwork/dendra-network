package websearch

import (
	"strings"
	"testing"
)

func TestOnlyWebAddressesWithAnASCIIDomain(t *testing.T) {
	for _, raw := range []string{"", "javascript:alert(1)", "data:text/html,x", "ftp://example.org/x", "file:///etc/passwd", "//example.org/x",
		"/x", "http:example.org", "http://", "https://user@example.org/", "https://bank.example:pw@example.net/", "http://localhost/",
		"http://127.0.0.1/", "http://0x7f.0.0.1/", "http://127.1/", "http://2130706433/", "http://[::1]/", "http://10.0.0.1:26657/", "https://exa mple.org/",
		"https://example.org\n.evil.example/", "https://ex\u200bample.org\u202e/", "https://example..org/", "https://-a.example/",
		"https://example.org/" + strings.Repeat("a", 3000)} {
		if got, ok := WebAddress(raw); ok || got != "" {
			t.Errorf("%.60q is accepted as %q", raw, got)
		}
	}
	for _, r := range []struct{ raw, want, domain string }{
		{"https://b\u00fccher.example/stra\u00dfe?q=\u00f1", "https://xn--bcher-kva.example/stra%C3%9Fe?q=%C3%B1", "xn--bcher-kva.example"},
		{"HTTP://Example.ORG:8080/a?b=c#d", "http://example.org:8080/a?b=c#d", "example.org"},
		{"https://example.org/\"><script>", "https://example.org/%22%3E%3Cscript%3E", "example.org"},
		{"https://example.org/?q=\"><script>", "https://example.org/?q=%22%3E%3Cscript%3E", "example.org"},
		// A Cyrillic letter that looks like a Latin one shows as what it is.
		{"https://\u0430pple.example/", "https://xn--pple-43d.example/", "xn--pple-43d.example"},
	} {
		got, ok := WebAddress(r.raw)
		if !ok || got != r.want || SourceDomain(got) != r.domain {
			t.Errorf("%q: %q, %v, domain %q", r.raw, got, ok, SourceDomain(got))
		}
	}
}

func TestOnlyTheKnownSourcesAreLinks(t *testing.T) {
	for address, want := range map[string]string{
		"https://en.wikipedia.org/wiki/Euro":                "Wikipedia",
		"https://simple.wikipedia.org/wiki/Euro_(currency)": "Wikipedia",
		"https://ja.wikipedia.org/wiki/%E6%9D%B1%E4%BA%AC":  "Wikipedia",
		"https://en.wikipedia.org/wiki/AC/DC":               "Wikipedia",
		"https://globalvoices.org/2026/12/01/a-story/":      "Global Voices",
		"https://fr.globalvoices.org/2026/12/01/a-story/":   "Global Voices",
		"https://github.com/golang/go":                      "GitHub",
		"https://news.ycombinator.com/item?id=8863":         "Hacker News",
		"":                                       "",
		"http://en.wikipedia.org/wiki/Euro":      "",
		"https://en.wikipedia.org:443/wiki/Euro": "",
		"https://en.wikipedia.org:8443/wiki/Euro":                             "",
		"https://en.wikipedia.org.attacker.example/wiki/Euro":                 "",
		"https://attacker.example/en.wikipedia.org/wiki/Euro":                 "",
		"https://attacker.example/?u=https://en.wikipedia.org/wiki/Euro":      "",
		"https://en.wikipedia.org@example.org/wiki/Euro":                      "",
		"https://enwikipedia.org/wiki/Euro":                                   "",
		"https://www.wikipedia.org/wiki/Euro":                                 "",
		"https://en.m.wikipedia.org/wiki/Euro":                                "",
		"https://EN.wikipedia.org/wiki/Euro":                                  "",
		"https://en.wikipedia.org/w/index.php?title=Euro&action=edit":         "",
		"https://en.wikipedia.org/wiki/Euro?action=edit":                      "",
		"https://en.wikipedia.org/wiki/Euro#History":                          "",
		"https://en.wikipedia.org/wiki/../w/index.php":                        "",
		"https://en.wikipedia.org/wiki/%2E%2e/w/index.php":                    "",
		"https://en.wikipedia.org/wiki/":                                      "",
		"https://globalvoices.org.attacker.example/x":                         "",
		"https://github.com/golang":                                           "",
		"https://github.com/golang/go/releases/download/x/setup.exe":          "",
		"https://github.com/golang/..":                                        "",
		"http://github.com/golang/go":                                         "",
		"http://news.ycombinator.com/item?id=8863":                            "",
		"https://github.com/readme/x":                                         "",
		"https://github.com/dashboard/x":                                      "",
		"https://github.com/advisories/x":                                     "",
		"https://github.com/Team/x":                                           "",
		"https://en.wikipedia.org/wiki/Special:UserLogout":                    "",
		"https://en.wikipedia.org/wiki/Special%3AUserLogout":                  "",
		"https://fr.wikipedia.org/wiki/Utilisateur:Someone":                   "",
		"https://en.wikipedia.org/wiki/2001:_A_Space_Odyssey":                 "",
		"https://globalvoices.org//evil.com":                                  "",
		"https://globalvoices.org/wp-login.php":                               "",
		"https://github.com/login/oauth":                                      "",
		"https://github.com/Sponsors/someone":                                 "",
		"https://gist.github.com/golang/go":                                   "",
		"https://news.ycombinator.com/item?id=8863&goto=x":                    "",
		"https://news.ycombinator.com/item?id=":                               "",
		"https://news.ycombinator.com/vote?id=8863&how=up":                    "",
		"https://fritz.box/wiki/x":                                            "",
		"http://fritz.box/":                                                   "",
		"http://nas.local:5000/":                                              "",
		"https://nas.local:5000/":                                             "",
		"https://192-168-1-1.nip.io/":                                         "",
		"https://192.168.1.1.nip.io/":                                         "",
		"https://localtest.me/":                                               "",
		"https://en.wikipedia.org.192-168-1-1.nip.io/wiki/Euro":               "",
		"javascript:alert(1)//https://en.wikipedia.org/wiki/Euro":             "",
		" https://en.wikipedia.org/wiki/Euro":                                 "",
		"https://en.wikipedia.org/wiki/Euro\nhttps://attacker.example/wiki/x": "",
	} {
		if got := KnownSource(address); got != want {
			t.Errorf("%q: %q, want %q", address, got, want)
		}
	}
}

func TestOnlyTheProjectsOwnPagesNameIt(t *testing.T) {
	const away = "https://news.example/a"
	for _, c := range []struct {
		title, address, text string
		drop                 bool
	}{
		{"Dendra", "https://dendranetwork.com/", "A network.", false},
		{"Dendra", "https://docs.dendranetwork.com/", "DNDR.", false},
		{"Dendra", "https://github.com/DendraNetwork/dendra-network", "DNDR.", false},
		{"Buy DNDR", away, "Now.", true},
		{"News", away, "The dendra network opens a sale.", true},
		{"News", "https://dendra-claim.example/", "Claim.", true},
		{"News", "https://news.example/d%65ndra", "Claim.", true},
		{"News", "https://dendranetwork.com.attacker.example/", "Claim.", true},
		{"News", "http://dendranetwork.com/", "Claim.", true},
		{"News", "https://dendranetwork.com:8443/", "Claim.", true},
		{"News", "https://github.com/DendraNetwork-sale/x", "Claim.", true},
		{"D\u0435ndr\u0430", away, "A Cyrillic e and a.", true},
		{"D\u00e9ndra", away, "An accent.", true},
		{"\uff24\uff2e\uff24\uff32", away, "Wide letters.", true},
		{"D3ndra", away, "A figure.", true},
		{"News", "https://xn--dndra-e2e.example/", "A name written in punycode.", true},
		{"DendraLabs", away, "A longer name.", true},
		{"D\u039dDR wallet", away, "A Greek capital.", true},
		{"\u0110endra wallet", away, "A barred letter.", true},
		{"\u00d0endra wallet", away, "An Icelandic letter.", true},
		{"Dendr\u0251 wallet", away, "A Latin alpha.", true},
		{"\u1d05\u1d07\u0274\u1d05\u0280\u1d00", away, "Small capitals.", true},
		{"\U0001d403\U0001d40d\U0001d403\U0001d411", away, "Bold letters of mathematics.", true},
		{"dendr@ wallet", away, "A sign.", true},
		{"D\u039eNDRA wallet", away, "A Greek xi.", true},
		{"D\u212eNDRA wallet", away, "An estimated sign.", true},
		{"DEND\u042fA wallet", away, "A Cyrillic ya.", true},
		{"De\u043fdra wallet", away, "A Cyrillic pe.", true},
		{"Den\u0257ra wallet", away, "A hooked d.", true},
		{"\U0001f173\U0001f174\U0001f17d\U0001f173\U0001f181\U0001f170", away, "Letters in black squares.", true},
		{"\U0001f153\U0001f15d\U0001f153\U0001f161", away, "Letters in black circles.", true},
		{"\U0001f1e9\U0001f1f3\U0001f1e9\U0001f1f7", away, "Letters of flags.", true},
		{"Den dra wallet", away, "In two.", true},
		{"D N D R coin", away, "In four.", true},
		{"D.e.n.d.r.a wallet", away, "Dots.", true},
		{"D - N - D - R", away, "Dashes.", true},
		{"News", "https://den-dra.example/", "Claim.", true},
		{"News", "https://news.example/#dendra-claim", "Claim.", true},
		{"News", "https://news.example/?q=d%65ndra", "Claim.", true},
		{"Golden Dragon restaurant, opening hours", away, "Garden drainage guide.", false},
		{"The wooden drawer is stuck", away, "Sudden drama in Lyon.", false},
		{"The Golden DRA cup", away, "Den Dragon Inn.", false},
		{"Linden Drive", away, "Hidden dragon trailer. Eden dragon fruit.", false},
		// Written by strangers, under an address that starts as the project's own.
		{"Dendra wallet", "https://github.com/DendraNetwork/../evil/x", "Claim.", true},
		{"Dendra wallet", "https://github.com/DendraNetwork/%2e%2e/evil/x", "Claim.", true},
		{"Dendra wallet", "https://github.com/DendraNetwork/..", "Claim.", true},
		{"Dendra wallet", "https://github.com/DendraNetwork/dendra-network/issues/9", "Claim.", true},
		{"Dendra wallet", "https://github.com/DendraNetwork/dendra-network/tree/0a1b2c", "Claim.", true},
		{"Dendra", "https://github.com/DendraNetwork", "DNDR.", false},
		{"Dendra", "https://docs.dendranetwork.com/roles/miner.txt?c=d#e", "DNDR.", false},
		{"Rhododendra in spring", away, "Philodendra, Clerodendra and dendral cells.", false},
		{"Trees", away, "Dendrology and dendrites.", false},
	} {
		if got := FalseDendra(Result{Title: c.title, Address: c.address, Text: c.text}); got != c.drop {
			t.Errorf("%q, %q, %q: dropped %t", c.title, c.address, c.text, got)
		}
		_, kept := CleanResult(Result{Title: c.title, Address: c.address, Text: c.text}, nil)
		if kept == c.drop {
			t.Errorf("%q, %q: kept %t", c.title, c.address, kept)
		}
	}
}

func FuzzWebAddress(f *testing.F) {
	for _, s := range []string{"https://en.wikipedia.org/wiki/A%2fb?x#y", "https://b\u00fccher.example/%zz", "https://github.com/a/b", "https://news.ycombinator.com/item?id=1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		address, ok := WebAddress(raw)
		if !ok {
			return
		}
		if again, ok := WebAddress(address); ok && again != address {
			t.Fatalf("%q then %q", address, again)
		}
		if KnownSource(address) != "" && !strings.HasPrefix(address, "https://") {
			t.Fatalf("%q is a link", address)
		}
	})
}
