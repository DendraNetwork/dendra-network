package kit

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netinfo"
)

// CheckEvery is how often the health task reads the kit the network publishes.
const CheckEvery = time.Hour

// NetworkInfoKeys lists the version, floor and deadline fields from the network announcement.
var NetworkInfoKeys = []string{"KIT_VERSION", "KIT_MIN", "KIT_DEADLINE"}

// Status compares this installation with the network's minimum version.
type Status struct {
	Version  *uint64 `json:"kit_version"`
	Latest   *string `json:"kit_latest"`
	Behind   *bool   `json:"kit_behind"`
	Min      *string `json:"kit_min"`
	Deadline *string `json:"kit_deadline"`
	ReadAt   *int64  `json:"kit_read_at"`
	Why      string  `json:"kit_why"`
}

// InfoURLPrefixes are the schemes network-info is read under: TLS and nothing else.
var InfoURLPrefixes = []string{"https://"}

func optional(m map[string]string, k string) *string {
	if v, ok := m[k]; ok {
		return &v
	}
	return nil
}

// StatusOf compares mine with the network-info at url, read by fetch.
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
	info, invalid := netinfo.Read(text, NetworkInfoKeys...)
	for _, key := range invalid {
		if key != "KIT_VERSION" && info[key] == "" {
			st.Why = "invalid " + key + " in network-info"
			return st
		}
	}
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

// Refuse redirects that would leave TLS.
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
// with invalid UTF-8 replaced.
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
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := wire.ReadBounded(resp.Body, 65536)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(b), string(utf8.RuneError)), nil
}

// Banner returns a warning while the kit is behind, "" otherwise.
func Banner(st Status, hint string) string {
	if st.Behind == nil || !*st.Behind || st.Version == nil || st.Latest == nil {
		return ""
	}
	if hint == "" {
		hint = "run " + hostcmd.Update("") + " or check the automatic update log if enabled"
	}
	version := strconv.FormatUint(*st.Version, 10)
	lines := []string{"[daemon] Update available: kit " + *st.Latest + " is published, this machine runs kit " + version + ".",
		"[daemon] Update: " + hint}
	if st.Min != nil && *st.Min != "" && st.Deadline != nil && *st.Deadline != "" {
		lines = append(lines, "[daemon] Update before "+*st.Deadline+": the network publishes minimum kit version "+*st.Min+" from that date.")
	}
	return strings.Join(lines, "\n")
}

// FloorReading evaluates KIT_MIN and KIT_DEADLINE together. Below stays unknown if the policy
// or version cannot be read. A dormant policy or a future deadline excludes no kit.
type FloorReading struct {
	Floor    *uint64 `json:"floor"`
	Deadline *string `json:"deadline"`
	Error    string  `json:"error"`
	InForce  *uint64 `json:"floor_in_force"`
	Below    *bool   `json:"below_floor"`
}

func Floor(st Status, now time.Time) FloorReading {
	var r FloorReading
	if st.Latest == nil && st.Why != "" {
		r.Error = st.Why
		return r
	}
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
