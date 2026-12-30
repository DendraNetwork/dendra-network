package kit

import (
	"slices"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netinfo"
)

// The lines of the network file about the web search. The file opens the web engines and closes the open sources, and can do
// nothing else: it adds no source, and a line that cannot be read opens nothing.
const (
	searchSiteKey = "WEB_SEARCH_SITE" // the account that pays for the questions of the public site, or "none"
	searchOffKey  = "WEB_SEARCH_OFF"  // open sources to leave out: "none", or their names
)

type SearchInfo struct {
	Engines []netinfo.Engine
	Site    string
	Off     []string

	// OffWhole says that Off is the whole list: the line was there, and each of its names is one that this kit knows. Without
	// it, a source that was closed before stays closed.
	OffWhole bool
}

// ParseSearch keeps versioned sources disabled when the installed version is unknown.
func ParseSearch(text string, known, sources []string, mine *uint64) (SearchInfo, bool) {
	lines := netinfo.Parse(text, "KIT_VERSION", netinfo.WebSearchKey, searchSiteKey, searchOffKey)
	if lines["KIT_VERSION"] == "" {
		return SearchInfo{}, false
	}
	info := SearchInfo{Site: lines[searchSiteKey]}
	if info.Site == "none" {
		info.Site = ""
	}
	info.Engines = slices.DeleteFunc(netinfo.Engines(lines[netinfo.WebSearchKey], known), func(e netinfo.Engine) bool {
		return e.Kit > 0 && (mine == nil || *mine < e.Kit)
	})
	info.OffWhole = lines[searchOffKey] != ""
	for name := range strings.SplitSeq(lines[searchOffKey], ",") {
		switch {
		case name == "" || name == "none":
		case !slices.Contains(sources, name):
			info.OffWhole = false // a later kit's, or cut
		case !slices.Contains(info.Off, name):
			info.Off = append(info.Off, name)
		}
	}
	return info, true
}
