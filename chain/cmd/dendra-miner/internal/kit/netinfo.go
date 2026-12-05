package kit

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// CheckEvery is how often the health task reads the kit the network publishes (miner.py::KIT_CHECK_S).
const CheckEvery = time.Hour

// NetworkInfoKeys are the kit keys a network-info text carries (miner.py::NETWORK_INFO_KIT_KEYS):
// the kit the latest release carries, and the floor and the instant from which the network refuses a kit below it.
var NetworkInfoKeys = []string{"KIT_VERSION", "KIT_MIN", "KIT_DEADLINE"}

// infoValue is the character set of a value (miner.py::_NETWORK_INFO_VALUE, deploy/join.sh::_load_config_url).
var infoValue = regexp.MustCompile(`^[A-Za-z0-9:/._@,-]+$`)

// splitLines is Python's str.splitlines: every line boundary Python knows, not only "\n".
func splitLines(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			return true
		}
		return false
	})
}

func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}

// ParseNetworkInfo is miner.py::parse_network_info: the kit keys of a network-info text, as strings.
// A line that is not KEY=VALUE, a key outside the three, or a value outside the character set is dropped;
// nothing is interpreted, and a later line wins.
func ParseNetworkInfo(text string) map[string]string {
	out := map[string]string{}
	for _, line := range splitLines(text) {
		line = pyStrip(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		k, v = pyStrip(k), pyStrip(v)
		for _, known := range NetworkInfoKeys {
			if k == known && v != "" && infoValue.MatchString(v) {
				out[k] = v
			}
		}
	}
	return out
}

// Status is the comparison of this kit with the network's (miner.py::kit_status), with the field
// names the Python heartbeat carries. Behind is nil until both numbers are known, and Why says which one
// was not: nil is never false, a miner that could not read the network is not a miner that is current.
type Status struct {
	Version  *uint64 `json:"kit_version"`
	Latest   *string `json:"kit_latest"`
	Behind   *bool   `json:"kit_behind"`
	Min      *string `json:"kit_min"`
	Deadline *string `json:"kit_deadline"`
	ReadAt   *int64  `json:"kit_read_at"`
	Why      string  `json:"kit_why"`
}

// InfoURLPrefixes are the schemes network-info is read under: TLS and nothing else
// (miner.py::KIT_INFO_URL_PREFIXES).
var InfoURLPrefixes = []string{"https://"}

func optional(m map[string]string, k string) *string {
	if v, ok := m[k]; ok {
		return &v
	}
	return nil
}

// StatusOf is miner.py::kit_status: mine against the network-info at url, read by fetch.
func StatusOf(mine *uint64, url string, fetch func(string) (string, error), now time.Time) Status {
	st := Status{Version: mine}
	if url == "" {
		st.Why = "DENDRA_CONFIG_URL is unset: the kit the network publishes is not read"
		return st
	}
	https := false
	for _, p := range InfoURLPrefixes {
		https = https || strings.HasPrefix(strings.ToLower(url), p)
	}
	if !https {
		st.Why = "DENDRA_CONFIG_URL is not https:// (" + url + "): the published kit is read over TLS only, so nothing is compared"
		return st
	}
	text, err := fetch(url)
	if err != nil {
		st.Why = "network-info unreadable at " + url + " (" + err.Error() + ")"
		return st
	}
	info := ParseNetworkInfo(text)
	at := now.Unix()
	st.ReadAt = &at
	st.Min, st.Deadline = optional(info, "KIT_MIN"), optional(info, "KIT_DEADLINE")
	latest, ok := info["KIT_VERSION"]
	if !ok || strings.Trim(latest, "0123456789") != "" {
		st.Why = "the network-info names no KIT_VERSION: whether this kit is current is not checked"
		return st
	}
	st.Latest = &latest
	if mine == nil {
		st.Why = "this kit's KIT_VERSION file is unreadable: nothing to compare with the network's"
		return st
	}
	l, _ := new(big.Int).SetString(latest, 10)
	behind := new(big.Int).SetUint64(*mine).Cmp(l) < 0
	st.Behind = &behind
	return st
}

// fetchClient follows a redirect only to https (G33): StatusOf reads an https config URL only, and a redirect
// must not take the read off TLS.
var fetchClient = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return errors.New("redirected to a URL that is not https: the network-info file is read over TLS only")
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}}

// Fetch reads a network-info text over HTTPS: at most 64 KiB, within ten seconds
// (miner.py::fetch_text), invalid UTF-8 replaced.
func Fetch(url string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	resp, err := fetchClient.Do(r)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", &httpError{resp.StatusCode}
	}
	b, err := wire.ReadBounded(resp.Body, 65536)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(b), string(utf8.RuneError)), nil
}

type httpError struct{ code int }

func (e *httpError) Error() string { return "HTTPError " + http.StatusText(e.code) }

// Banner is miner.py::kit_banner: the lines said while the kit is behind, "" otherwise.
func Banner(st Status, hint string) string {
	if st.Behind == nil || !*st.Behind {
		return ""
	}
	if hint == "" {
		hint = "run bash deploy/mainnet-miner/kit_update.sh or check the automatic update log if enabled"
	}
	version := "None"
	if st.Version != nil {
		version = uintText(*st.Version)
	}
	lines := []string{"[daemon] Update available: kit " + *st.Latest + " is published, this machine runs kit " + version + ".",
		"[daemon] Update: " + hint}
	if st.Min != nil && *st.Min != "" && st.Deadline != nil && *st.Deadline != "" {
		lines = append(lines, "[daemon] Update before "+*st.Deadline+": the network publishes minimum kit version "+*st.Min+" from that date.")
	}
	return strings.Join(lines, "\n")
}

func uintText(n uint64) string { return new(big.Int).SetUint64(n).String() }

// FloorReading is the floor the published policy holds this kit to at a given instant (R151's hook, G73
// section 4): the policy read from KIT_MIN and KIT_DEADLINE with modea/kit_floor.py's rules, the floor in
// force, and whether this kit is below it. Below is nil when it cannot be known (an unread policy, an unread
// kit); a dormant policy, or one before its deadline, holds no kit below it.
type FloorReading struct {
	Floor    *uint64 `json:"floor"`
	Deadline *string `json:"deadline"`
	Error    string  `json:"error"`
	InForce  *uint64 `json:"floor_in_force"`
	Below    *bool   `json:"below_floor"`
}

// Floor reads the floor of st at now.
func Floor(st Status, now time.Time) FloorReading {
	var r FloorReading
	text := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	p, err := PolicyOf(text(st.Min), text(st.Deadline))
	if err != nil {
		r.Error = err.Error()
		return r
	}
	no := false
	if p.Floor == 0 {
		r.Below = &no
		return r
	}
	f, d := p.Floor, p.Deadline.UTC().Format("2006-01-02T15:04:05Z")
	r.Floor, r.Deadline = &f, &d
	in := p.InForce(now)
	if in == 0 {
		r.Below = &no
		return r
	}
	r.InForce = &in
	if st.Version != nil {
		below := *st.Version < in
		r.Below = &below
	}
	return r
}
