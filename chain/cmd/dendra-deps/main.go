// Command dendra-deps compares the versions that go.mod pins with the versions published on the Go
// module proxy, and says which of the newer ones the dependency policy admits.
//
// The policy (deps-policy.json next to go.mod) names the tracked modules. A published version is
// admitted when all of these hold:
//   - it is a release: no pre-release suffix (alpha, beta, rc), no pseudo-version, no +incompatible;
//   - it is not the first release of its line (a "line" is v0.MINOR for a v0 module and vMAJOR or
//     vMAJOR.MINOR above, as the policy says per module): the line has had at least one later fix;
//   - it was published at least min_age_days ago, by the time the proxy records;
//   - its author has not retracted it, the policy does not deny it, and its line is not one the
//     policy sets aside (skip_lines: a line abandoned upstream, or one no pilot release is built on).
//
// A direct requirement pinned at a pre-release or a pseudo-version is refused too, unless a pilot
// release requires exactly that version in its own go.mod (a companion we cannot choose).
//
// A security advisory does not wait for the delay: it is assessed by hand within the policy's window,
// and an admitted fix is added to the policy's "allow" list with the advisory that justifies it.
//
// The command never reads a failed lookup as "nothing newer": a module whose versions could not be
// fetched is printed with "?" and the exit code is 2. Exit 1 means at least one admitted version is
// newer than the pin, or a pin is itself outside the policy; exit 0 means every tracked pin is the
// newest admitted version.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// toolchainModule is the pseudo-path the policy uses for the Go toolchain of the toolchain line.
const toolchainModule = "toolchain"

// toolchainProxyPath is the module under which the Go project publishes its toolchains on the proxy.
const toolchainProxyPath = "golang.org/toolchain"

// toolchainPlatform selects one build of each toolchain; every platform of a release shares its date.
const toolchainPlatform = ".linux-amd64"

// Policy is the content of deps-policy.json.
type Policy struct {
	MinAgeDays int            `json:"min_age_days"`
	Modules    []PolicyModule `json:"modules"`
	// Companions are modules whose version a tracked module's own go.mod decides; the report prints
	// the version that each admitted target requires, so that the pair is the one upstream released.
	Companions []string `json:"companions"`
	Deny       []Entry  `json:"deny"`
	Allow      []Entry  `json:"allow"`
	// Untagged are modules whose authors publish no tagged release at all, so that a pseudo-version
	// is the only way to require them; each one carries its reason.
	Untagged []Untagged `json:"untagged"`
}

// Untagged names a module that is only ever published as pseudo-versions.
type Untagged struct {
	Module string `json:"module"`
	Reason string `json:"reason"`
}

// PolicyModule is one tracked module and the granularity of its release line.
type PolicyModule struct {
	Path string `json:"path"`
	Line string `json:"line"` // "minor" or "major"
	// SkipLines are lines the policy does not follow, each with its reason: a line its maintainers
	// abandoned, or one no pilot release is built on yet. A toolchain line is written v1.27 or go1.27.
	SkipLines []SkipLine `json:"skip_lines"`
}

// SkipLine is one release line set aside, with the reason.
type SkipLine struct {
	Line   string `json:"line"`
	Reason string `json:"reason"`
}

// PinIssue is a direct requirement pinned at a pre-release or a pseudo-version.
type PinIssue struct {
	Path, Version, Why string
	ImposedBy          string // why it stands: a pilot release requires exactly this version, or the module has no tag
}

// Entry names one version with the reason it is denied or allowed before the delay.
type Entry struct {
	Module  string `json:"module"`
	Version string `json:"version"`
	Reason  string `json:"reason"`
}

// Release is one published version with the time the proxy records for it.
type Release struct {
	Version string
	Time    time.Time
}

// Verdict is the policy's answer for one published version.
type Verdict struct {
	Version  string
	Admitted bool
	Reason   string
}

// Retraction is one retract directive of a module's go.mod.
type Retraction struct {
	Low, High, Rationale string
}

// Source answers the three questions the report asks of the proxy.
type Source interface {
	List(path string) ([]string, error)
	Time(path, version string) (time.Time, error)
	Mod(path, version string) ([]byte, error)
}

// lineOf returns the release line of a canonical semver version.
func lineOf(v, line string) string {
	if line == "major" && semver.Major(v) != "v0" {
		return semver.Major(v)
	}
	return semver.MajorMinor(v)
}

// isRelease reports whether v is a final release the policy can consider at all, and why not.
func isRelease(v string) (bool, string) {
	switch {
	case !semver.IsValid(v):
		return false, "not a semantic version"
	case module.IsPseudoVersion(v):
		return false, "pseudo-version"
	case semver.Build(v) != "":
		return false, "build suffix (" + semver.Build(v) + ")"
	case semver.Prerelease(v) != "":
		return false, "pre-release (" + strings.TrimPrefix(semver.Prerelease(v), "-") + ")"
	}
	return true, ""
}

// retracted returns the rationale of the retraction that covers v, or "".
func retracted(v string, rs []Retraction) (string, bool) {
	for _, r := range rs {
		if semver.Compare(v, r.Low) >= 0 && semver.Compare(v, r.High) <= 0 {
			if r.Rationale == "" {
				return "retracted by its author", true
			}
			return "retracted by its author: " + r.Rationale, true
		}
	}
	return "", false
}

// Classify gives the policy's verdict on every published version, newest first.
func Classify(path string, rels []Release, line string, now time.Time, minAge time.Duration,
	rs []Retraction, deny, allow, skip map[string]string) []Verdict {
	first := map[string]string{} // line -> its first release
	for _, r := range rels {
		if ok, _ := isRelease(r.Version); !ok {
			continue
		}
		l := lineOf(r.Version, line)
		if f, seen := first[l]; !seen || semver.Compare(r.Version, f) < 0 {
			first[l] = r.Version
		}
	}
	out := make([]Verdict, 0, len(rels))
	for _, r := range rels {
		v := Verdict{Version: r.Version}
		key := path + "@" + r.Version
		if ok, why := isRelease(r.Version); !ok {
			v.Reason = why
		} else if why, ok := skip[lineOf(r.Version, line)]; ok {
			v.Reason = "line " + lineOf(r.Version, line) + " not followed by the policy: " + why
		} else if why, ok := retracted(r.Version, rs); ok {
			v.Reason = why
		} else if why, ok := deny[key]; ok {
			v.Reason = "denied by the policy: " + why
		} else if why, ok := allow[key]; ok {
			v.Admitted, v.Reason = true, "allowed by the policy before the delay: "+why
		} else if r.Version == first[lineOf(r.Version, line)] {
			v.Reason = "first release of line " + lineOf(r.Version, line) + ", no fix on it yet"
		} else if age := now.Sub(r.Time); age < minAge {
			v.Reason = fmt.Sprintf("published %s, %d days ago, the policy waits %d",
				r.Time.UTC().Format("2006-01-02"), int(age.Hours()/24), int(minAge.Hours()/24))
		} else {
			v.Admitted, v.Reason = true, "admitted"
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return semver.Compare(out[i].Version, out[j].Version) > 0 })
	return out
}

// Row is one line of the report.
type Row struct {
	Module, Pinned, Newest, Admitted, Status string
	PinNote                                  string
	Held                                     []Verdict // newer than the admitted target, refused
	Requires                                 []string  // companions the admitted target requires
	NextMajor                                string
	Failed                                   bool
}

// toolchainSemver maps "go1.26.10" to "v1.26.10" and "go1.27rc2" to "v1.27.0-rc2".
func toolchainSemver(name string) (string, bool) {
	s, ok := strings.CutPrefix(name, "go")
	if !ok {
		return "", false
	}
	pre := ""
	for _, tag := range []string{"rc", "beta"} {
		if i := strings.Index(s, tag); i >= 0 {
			pre, s = "-"+s[i:], s[:i]
			break
		}
	}
	parts := strings.Split(s, ".")
	for len(parts) < 3 {
		parts = append(parts, "0")
	}
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil {
			return "", false
		}
	}
	v := "v" + strings.Join(parts, ".") + pre
	return v, semver.IsValid(v)
}

// toolchainReleases lists the Go toolchains the proxy serves, as semver versions.
func toolchainReleases(src Source) ([]Release, map[string]string, error) {
	vs, err := src.List(toolchainProxyPath)
	if err != nil {
		return nil, nil, err
	}
	var rels []Release
	names := map[string]string{} // semver -> proxy version
	for _, pv := range vs {
		if !strings.HasSuffix(pv, toolchainPlatform) {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(pv, "v0.0.1-"), toolchainPlatform)
		sv, ok := toolchainSemver(name)
		if !ok {
			continue
		}
		r := Release{Version: sv}
		if ok, _ := isRelease(sv); ok {
			if r.Time, err = src.Time(toolchainProxyPath, pv); err != nil {
				return nil, nil, err
			}
		}
		names[sv] = name
		rels = append(rels, r)
	}
	return rels, names, nil
}

// moduleReleases lists the published versions of a module with their dates.
func moduleReleases(src Source, path string) ([]Release, error) {
	vs, err := src.List(path)
	if err != nil {
		return nil, err
	}
	rels := make([]Release, 0, len(vs))
	for _, v := range vs {
		r := Release{Version: v}
		// Only a release is ever judged on its age; a pre-release is refused whatever its date.
		if ok, _ := isRelease(v); ok {
			if r.Time, err = src.Time(path, v); err != nil {
				return nil, err
			}
		}
		rels = append(rels, r)
	}
	return rels, nil
}

// retractions reads the retract directives of the newest release's go.mod (the author's last word).
func retractions(src Source, path string, rels []Release) ([]Retraction, error) {
	newest := ""
	for _, r := range rels {
		if ok, _ := isRelease(r.Version); ok && semver.Compare(r.Version, newest) > 0 {
			newest = r.Version
		}
	}
	if newest == "" {
		return nil, nil
	}
	data, err := src.Mod(path, newest)
	if err != nil {
		return nil, err
	}
	f, err := modfile.ParseLax(path+"@"+newest+"/go.mod", data, nil)
	if err != nil {
		return nil, err
	}
	var rs []Retraction
	for _, r := range f.Retract {
		rs = append(rs, Retraction{Low: r.Low, High: r.High, Rationale: r.Rationale})
	}
	return rs, nil
}

// nextMajor returns the newest release of path's next major version path, or "".
func nextMajor(src Source, path string) (string, error) {
	prefix, major, ok := module.SplitPathVersion(path)
	if !ok {
		return "", fmt.Errorf("bad module path %s", path)
	}
	if strings.HasPrefix(path, "gopkg.in/") {
		return "", nil // gopkg.in carries its major in the path differently; not probed
	}
	n := 1
	if major != "" {
		v, err := strconv.Atoi(strings.TrimPrefix(major, "/v"))
		if err != nil {
			return "", fmt.Errorf("bad major suffix in %s", path)
		}
		n = v
	}
	next := fmt.Sprintf("%s/v%d", prefix, n+1)
	vs, err := src.List(next)
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	best := ""
	for _, v := range vs {
		if ok, _ := isRelease(v); ok && semver.Compare(v, best) > 0 {
			best = v
		}
	}
	if best == "" {
		return "", nil
	}
	return next + " " + best, nil
}

// lineKey normalises a skipped line as the policy writes it ("go1.27" for the toolchain) to lineOf's form.
func lineKey(l string) string {
	if strings.HasPrefix(l, "go") {
		if sv, ok := toolchainSemver(l); ok {
			return semver.MajorMinor(sv)
		}
	}
	return l
}

// Report builds one row per tracked module, then checks the direct requirements pinned at a
// pre-release or a pseudo-version: each one is either imposed by a pilot release (its own go.mod
// requires exactly that version) or a choice of ours that the policy refuses.
func Report(src Source, mf *modfile.File, pol Policy, now time.Time) ([]Row, []PinIssue) {
	pinned := map[string]string{}
	for _, r := range mf.Require {
		pinned[r.Mod.Path] = r.Mod.Version
	}
	// What each pilot's admitted target and current pin require, keyed "path version".
	imposedBy := map[string]string{}
	noteRequires := func(by string, reqs map[string]string) {
		for p, v := range reqs {
			if _, seen := imposedBy[p+" "+v]; !seen {
				imposedBy[p+" "+v] = by
			}
		}
	}
	deny, allow := map[string]string{}, map[string]string{}
	for _, e := range pol.Deny {
		deny[e.Module+"@"+e.Version] = e.Reason
	}
	for _, e := range pol.Allow {
		allow[e.Module+"@"+e.Version] = e.Reason
	}
	minAge := time.Duration(pol.MinAgeDays) * 24 * time.Hour
	var rows []Row
	for _, pm := range pol.Modules {
		row := Row{Module: pm.Path}
		var rels []Release
		var rs []Retraction
		var names map[string]string
		var err error
		if pm.Path == toolchainModule {
			if mf.Toolchain == nil {
				row.Pinned = "(no toolchain line)"
			} else if sv, ok := toolchainSemver(mf.Toolchain.Name); ok {
				row.Pinned = sv
			} else {
				row.Pinned = mf.Toolchain.Name
			}
			rels, names, err = toolchainReleases(src)
		} else {
			row.Pinned = pinned[pm.Path]
			if row.Pinned == "" {
				row.Pinned = "(not required)"
			}
			rels, err = moduleReleases(src, pm.Path)
			if err == nil {
				rs, err = retractions(src, pm.Path, rels)
			}
		}
		if err != nil {
			row.Failed, row.Newest, row.Admitted = true, "?", "?"
			row.Status = "lookup failed: " + err.Error()
			rows = append(rows, row)
			continue
		}
		skip := map[string]string{}
		for _, s := range pm.SkipLines {
			skip[lineKey(s.Line)] = s.Reason
		}
		vs := Classify(pm.Path, rels, pm.Line, now, minAge, rs, deny, allow, skip)
		row.Newest, row.Admitted = "-", "-"
		for _, v := range vs {
			if ok, _ := isRelease(v.Version); ok && row.Newest == "-" {
				row.Newest = v.Version
			}
			if v.Admitted && row.Admitted == "-" {
				row.Admitted = v.Version
			}
		}
		for _, v := range vs {
			if v.Version == row.Pinned && !v.Admitted {
				row.PinNote = v.Reason
			}
			// Releases newer than both the pin and the admitted target, refused: what the delay holds back.
			if ok, _ := isRelease(v.Version); ok && !v.Admitted &&
				semver.Compare(v.Version, row.Admitted) > 0 && semver.Compare(v.Version, row.Pinned) > 0 {
				row.Held = append(row.Held, v)
			}
		}
		switch {
		case row.Admitted == "-":
			row.Status = "no admitted version"
		case !semver.IsValid(row.Pinned):
			row.Status = "not pinned"
		case semver.Compare(row.Admitted, row.Pinned) > 0:
			row.Status = "behind: admitted " + goName(row.Admitted, names)
		case row.PinNote != "":
			row.Status = "pin outside the policy"
		default:
			row.Status = "up to date"
		}
		if pm.Path != toolchainModule && row.Admitted != "-" {
			req, all, err := companions(src, pm.Path, row.Admitted, pol.Companions, pinned)
			if err != nil {
				row.Failed = true
				row.Status += "; companions lookup failed: " + err.Error()
			}
			row.Requires = req
			noteRequires(pm.Path+" "+row.Admitted, all)
			if semver.IsValid(row.Pinned) && row.Pinned != row.Admitted {
				_, all, err := companions(src, pm.Path, row.Pinned, nil, pinned)
				if err != nil {
					row.Failed = true
					row.Status += "; lookup of the pin's go.mod failed: " + err.Error()
				}
				noteRequires(pm.Path+" "+row.Pinned, all)
			}
			nm, err := nextMajor(src, pm.Path)
			if err != nil {
				row.Failed = true
				row.Status += "; next major lookup failed: " + err.Error()
			}
			row.NextMajor = nm
		}
		if pm.Path == toolchainModule {
			row.Pinned, row.Newest, row.Admitted = goName(row.Pinned, names), goName(row.Newest, names), goName(row.Admitted, names)
			for i := range row.Held {
				row.Held[i].Version = goName(row.Held[i].Version, names)
			}
		}
		rows = append(rows, row)
	}
	untagged := map[string]string{}
	for _, u := range pol.Untagged {
		untagged[u.Module] = u.Reason
	}
	var issues []PinIssue
	for _, r := range mf.Require {
		if r.Indirect {
			continue
		}
		if ok, why := isRelease(r.Mod.Version); !ok {
			by := ""
			if x := imposedBy[r.Mod.Path+" "+r.Mod.Version]; x != "" {
				by = "imposed by " + x
			}
			if reason, ok := untagged[r.Mod.Path]; ok && by == "" && module.IsPseudoVersion(r.Mod.Version) {
				by = "no tagged release upstream (" + reason + ")"
			}
			issues = append(issues, PinIssue{Path: r.Mod.Path, Version: r.Mod.Version, Why: why, ImposedBy: by})
		}
	}
	return rows, issues
}

// goName prints a toolchain semver back under its Go name.
func goName(v string, names map[string]string) string {
	if n, ok := names[v]; ok {
		return n
	}
	return v
}

// companions lists what the target's go.mod requires of the companion modules, with the pins that
// differ, and returns every requirement of that go.mod.
func companions(src Source, path, version string, comp []string, pinned map[string]string) ([]string, map[string]string, error) {
	data, err := src.Mod(path, version)
	if err != nil {
		return nil, nil, err
	}
	f, err := modfile.ParseLax(path+"@"+version+"/go.mod", data, nil)
	if err != nil {
		return nil, nil, err
	}
	want := map[string]bool{}
	for _, c := range comp {
		want[c] = true
	}
	var out []string
	all := map[string]string{}
	if f.Go != nil {
		out = append(out, "go "+f.Go.Version)
	}
	for _, r := range f.Require {
		all[r.Mod.Path] = r.Mod.Version
		if !want[r.Mod.Path] {
			continue
		}
		note := ""
		if p := pinned[r.Mod.Path]; p != "" && p != r.Mod.Version {
			note = " (pinned " + p + ")"
		}
		out = append(out, r.Mod.Path+" "+r.Mod.Version+note)
	}
	return out, all, nil
}

var errNotFound = errors.New("not found on the proxy")

// proxySource reads a server of the Go module proxy protocol.
type proxySource struct {
	base   string
	client *http.Client
}

func (p proxySource) get(path, suffix string) ([]byte, error) {
	ep, err := module.EscapePath(path)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(p.base, "/") + "/" + ep + "/@v/" + suffix
	resp, err := p.client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("%s: %w", url, errNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return body, nil
}

func (p proxySource) List(path string) ([]string, error) {
	body, err := p.get(path, "list")
	if err != nil {
		return nil, err
	}
	var vs []string
	for _, l := range strings.Split(string(body), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			vs = append(vs, l)
		}
	}
	if len(vs) == 0 {
		return nil, fmt.Errorf("%s: empty version list", path)
	}
	return vs, nil
}

func (p proxySource) Time(path, version string) (time.Time, error) {
	ev, err := module.EscapeVersion(version)
	if err != nil {
		return time.Time{}, err
	}
	body, err := p.get(path, ev+".info")
	if err != nil {
		return time.Time{}, err
	}
	var info struct {
		Version string
		Time    time.Time
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return time.Time{}, fmt.Errorf("%s@%s: bad .info: %w", path, version, err)
	}
	if info.Time.IsZero() {
		return time.Time{}, fmt.Errorf("%s@%s: .info has no time", path, version)
	}
	return info.Time, nil
}

func (p proxySource) Mod(path, version string) ([]byte, error) {
	ev, err := module.EscapeVersion(version)
	if err != nil {
		return nil, err
	}
	return p.get(path, ev+".mod")
}

// LoadPolicy reads and checks deps-policy.json.
func LoadPolicy(path string) (Policy, error) {
	var pol Policy
	data, err := os.ReadFile(path)
	if err != nil {
		return pol, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&pol); err != nil {
		return pol, fmt.Errorf("%s: %w", path, err)
	}
	if pol.MinAgeDays <= 0 || pol.MinAgeDays > 365 {
		return pol, fmt.Errorf("%s: min_age_days must be in 1..365, got %d", path, pol.MinAgeDays)
	}
	if len(pol.Modules) == 0 {
		return pol, fmt.Errorf("%s: no module tracked", path)
	}
	for _, m := range pol.Modules {
		if m.Line != "minor" && m.Line != "major" {
			return pol, fmt.Errorf("%s: module %s: line must be minor or major, got %q", path, m.Path, m.Line)
		}
		for _, s := range m.SkipLines {
			if !semver.IsValid(lineKey(s.Line)) || strings.TrimSpace(s.Reason) == "" {
				return pol, fmt.Errorf("%s: module %s: a skipped line needs a line like v1.0 and a reason", path, m.Path)
			}
		}
	}
	for _, e := range append(append([]Entry{}, pol.Deny...), pol.Allow...) {
		if e.Module == "" || !semver.IsValid(e.Version) || strings.TrimSpace(e.Reason) == "" {
			return pol, fmt.Errorf("%s: every deny or allow entry needs a module, a version and a reason", path)
		}
	}
	return pol, nil
}

// Print writes the report and returns the exit code.
func Print(w io.Writer, rows []Row, issues []PinIssue, now time.Time, pol Policy) int {
	fmt.Fprintf(w, "dependency report, %s, policy: releases only, not the first of a line, %d days after publication\n",
		now.UTC().Format("2006-01-02T15:04Z"), pol.MinAgeDays)
	code := 0
	for _, r := range rows {
		fmt.Fprintf(w, "\n%s\n  pinned %s | newest release %s | newest admitted %s | %s\n", r.Module, r.Pinned, r.Newest, r.Admitted, r.Status)
		if r.PinNote != "" {
			fmt.Fprintf(w, "  pin: %s\n", r.PinNote)
		}
		for _, h := range r.Held {
			fmt.Fprintf(w, "  held %s: %s\n", h.Version, h.Reason)
		}
		if len(r.Requires) > 0 {
			fmt.Fprintf(w, "  %s requires: %s\n", r.Admitted, strings.Join(r.Requires, ", "))
		}
		if r.NextMajor != "" {
			fmt.Fprintf(w, "  next major published: %s (a migration, never automatic)\n", r.NextMajor)
		}
		switch {
		case r.Failed:
			code = 2
		case code == 0 && r.Status != "up to date":
			code = 1
		}
	}
	if len(issues) > 0 {
		fmt.Fprintf(w, "\ndirect requirements that are not releases\n")
	}
	for _, i := range issues {
		if i.ImposedBy != "" {
			fmt.Fprintf(w, "  %s %s: %s, %s\n", i.Path, i.Version, i.Why, i.ImposedBy)
			continue
		}
		fmt.Fprintf(w, "  %s %s: %s, chosen here, refused by the policy\n", i.Path, i.Version, i.Why)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func main() {
	modPath := flag.String("modfile", "go.mod", "go.mod to read")
	polPath := flag.String("policy", "", "policy file (default: deps-policy.json next to -modfile)")
	proxy := flag.String("proxy", "https://proxy.golang.org", "Go module proxy to read")
	nowFlag := flag.String("now", "", "RFC 3339 time to judge the delay at (default: the current time)")
	flag.Parse()
	if *polPath == "" {
		*polPath = filepath.Join(filepath.Dir(*modPath), "deps-policy.json")
	}
	now := time.Now().UTC()
	if *nowFlag != "" {
		t, err := time.Parse(time.RFC3339, *nowFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "dendra-deps: -now:", err)
			os.Exit(2)
		}
		now = t
	}
	pol, err := LoadPolicy(*polPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dendra-deps:", err)
		os.Exit(2)
	}
	data, err := os.ReadFile(*modPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dendra-deps:", err)
		os.Exit(2)
	}
	mf, err := modfile.Parse(*modPath, data, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dendra-deps:", err)
		os.Exit(2)
	}
	src := proxySource{base: *proxy, client: &http.Client{Timeout: 30 * time.Second}}
	rows, issues := Report(src, mf, pol, now)
	os.Exit(Print(os.Stdout, rows, issues, now, pol))
}
