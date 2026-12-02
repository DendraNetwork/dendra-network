package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/modfile"
)

// judgeAt is the instant every case is judged at.
var judgeAt = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)

func daysAgo(d int) time.Time { return judgeAt.Add(-time.Duration(d) * 24 * time.Hour) }

// fakeProxy is an in-memory module proxy: versions with their dates, and go.mod files.
type fakeProxy struct {
	versions map[string]map[string]time.Time
	mods     map[string]string // path@version -> go.mod
	fail     map[string]bool   // path -> every lookup fails
}

func (f fakeProxy) List(path string) ([]string, error) {
	if f.fail[path] {
		return nil, fmt.Errorf("connection refused")
	}
	vs, ok := f.versions[path]
	if !ok {
		return nil, fmt.Errorf("%s: %w", path, errNotFound)
	}
	var out []string
	for v := range vs {
		out = append(out, v)
	}
	return out, nil
}

func (f fakeProxy) Time(path, version string) (time.Time, error) {
	t, ok := f.versions[path][version]
	if !ok {
		return time.Time{}, fmt.Errorf("%s@%s: %w", path, version, errNotFound)
	}
	return t, nil
}

func (f fakeProxy) Mod(path, version string) ([]byte, error) {
	m, ok := f.mods[path+"@"+version]
	if !ok {
		return []byte("module " + path + "\n"), nil
	}
	return []byte(m), nil
}

const sdk = "github.com/cosmos/cosmos-sdk"
const comet = "github.com/cometbft/cometbft"
const ibc = "github.com/cosmos/ibc-go/v11"

func fixture() fakeProxy {
	return fakeProxy{
		versions: map[string]map[string]time.Time{
			sdk: {
				"v0.53.6": daysAgo(270), "v0.53.8": daysAgo(103),
				"v0.54.0-rc.4": daysAgo(214), "v0.54.0": daysAgo(211), "v0.54.3": daysAgo(186),
				"v0.54.4": daysAgo(102), "v0.54.5": daysAgo(29),
				"v0.55.0-beta.1": daysAgo(150), "v0.55.0": daysAgo(102),
			},
			comet: {
				"v0.38.21": daysAgo(288), "v0.38.26": daysAgo(86),
				"v0.39.0-rc4": daysAgo(214), "v0.39.0": daysAgo(211), "v0.39.4": daysAgo(30),
				"v0.40.0": daysAgo(103), "v1.0.0": daysAgo(690), "v1.0.1": daysAgo(642),
			},
			"github.com/cosmos/ibc-go/v10":   {"v10.4.0": daysAgo(400), "v10.7.0": daysAgo(171)},
			ibc:                              {"v11.0.0-rc.2": daysAgo(214), "v11.0.0": daysAgo(211), "v11.1.0": daysAgo(171), "v11.2.0": daysAgo(115), "v11.2.1-rc1": daysAgo(9)},
			"github.com/cosmos/gogoproto":    {"v1.7.0": daysAgo(800), "v1.7.2": daysAgo(372), "v1.8.0": daysAgo(40)},
			"github.com/cosmos/cosmos-proto": {"v1.0.0-beta.4": daysAgo(990), "v1.0.0-beta.5": daysAgo(933)},
			"golang.org/toolchain": {
				"v0.0.1-go1.26.0.linux-amd64": daysAgo(270), "v0.0.1-go1.26.10.linux-amd64": daysAgo(19),
				"v0.0.1-go1.26.9.linux-amd64": daysAgo(30), "v0.0.1-go1.26.9.darwin-arm64": daysAgo(30),
				"v0.0.1-go1.27rc2.linux-amd64": daysAgo(100), "v0.0.1-go1.27.0.linux-amd64": daysAgo(80),
				"v0.0.1-go1.27.3.linux-amd64": daysAgo(19),
			},
		},
		mods: map[string]string{
			sdk + "@v0.55.0": "module " + sdk + "\ngo 1.26.5\nretract v0.54.5 // breaks the store upgrade\n",
			sdk + "@v0.54.4": "module " + sdk + "\ngo 1.26.5\nrequire (\n\t" + comet + " v0.39.4\n\tgithub.com/cosmos/gogoproto v1.7.2\n\tgithub.com/other/thing v1.0.0\n\tgithub.com/cosmos/cosmos-proto v1.0.0-beta.5\n)\n",
		},
	}
}

func testPolicy() Policy {
	return Policy{
		MinAgeDays: 30,
		Modules: []PolicyModule{
			{Path: sdk, Line: "minor"}, {Path: comet, Line: "minor", SkipLines: []SkipLine{{Line: "v1.0", Reason: "abandoned upstream"}}}, {Path: "github.com/cosmos/ibc-go/v10", Line: "major"},
			{Path: "github.com/cosmos/gogoproto", Line: "minor"}, {Path: "github.com/cosmos/cosmos-proto", Line: "minor"},
			{Path: toolchainModule, Line: "minor"},
		},
		Companions: []string{comet, "github.com/cosmos/gogoproto"},
	}
}

const testGoMod = `module example.com/chain

go 1.26.0

toolchain go1.26.10

require (
	github.com/cometbft/cometbft v0.38.21
	github.com/cosmos/cosmos-proto v1.0.0-beta.5
	github.com/cosmos/cosmos-sdk v0.53.6
	github.com/cosmos/gogoproto v1.7.2
	github.com/cosmos/ibc-go/v10 v10.4.0
	cosmossdk.io/client/v2 v2.0.0-beta.11
	github.com/some/indirect v0.0.0-20250101000000-abcdefabcdef // indirect
)
`

func parseMod(t *testing.T, s string) *modfile.File {
	t.Helper()
	mf, err := modfile.Parse("go.mod", []byte(s), nil)
	if err != nil {
		t.Fatal(err)
	}
	return mf
}

func rowOf(t *testing.T, rows []Row, path string) Row {
	t.Helper()
	for _, r := range rows {
		if r.Module == path {
			return r
		}
	}
	t.Fatalf("no row for %s", path)
	return Row{}
}

func verdictOf(t *testing.T, vs []Verdict, v string) Verdict {
	t.Helper()
	for _, x := range vs {
		if x.Version == v {
			return x
		}
	}
	t.Fatalf("no verdict for %s", v)
	return Verdict{}
}

func classifyFixture(t *testing.T, path, line string) []Verdict {
	t.Helper()
	var rels []Release
	for v, tm := range fixture().versions[path] {
		rels = append(rels, Release{Version: v, Time: tm})
	}
	return Classify(path, rels, line, judgeAt, 30*24*time.Hour, nil, nil, nil, nil)
}

// A pre-release is never admitted, however old.
func TestClassifyRefusesPreReleases(t *testing.T) {
	vs := classifyFixture(t, sdk, "minor")
	for _, v := range []string{"v0.54.0-rc.4", "v0.55.0-beta.1"} {
		if got := verdictOf(t, vs, v); got.Admitted || !strings.HasPrefix(got.Reason, "pre-release") {
			t.Errorf("%s: %+v, want a refused pre-release", v, got)
		}
	}
}

// The first release of a line waits for a fix on that line, even when old enough.
func TestClassifyRefusesFirstOfLine(t *testing.T) {
	vs := classifyFixture(t, sdk, "minor")
	for _, v := range []string{"v0.54.0", "v0.55.0"} {
		if got := verdictOf(t, vs, v); got.Admitted || !strings.Contains(got.Reason, "first release of line") {
			t.Errorf("%s: %+v, want refused as the first of its line", v, got)
		}
	}
	if got := verdictOf(t, vs, "v0.54.4"); !got.Admitted {
		t.Errorf("v0.54.4: %+v, want admitted (a fix on line v0.54, 102 days old)", got)
	}
}

// The delay is inclusive: 29 days is refused, 30 days is admitted.
func TestClassifyDelayBoundary(t *testing.T) {
	if got := verdictOf(t, classifyFixture(t, sdk, "minor"), "v0.54.5"); got.Admitted || !strings.Contains(got.Reason, "29 days ago") {
		t.Errorf("v0.54.5 at 29 days: %+v, want refused", got)
	}
	if got := verdictOf(t, classifyFixture(t, comet, "minor"), "v0.39.4"); !got.Admitted {
		t.Errorf("v0.39.4 at 30 days: %+v, want admitted", got)
	}
}

// On a major line, a minor release after the first one is the line's fix carrier.
func TestClassifyMajorLine(t *testing.T) {
	vs := classifyFixture(t, ibc, "major")
	if got := verdictOf(t, vs, "v11.0.0"); got.Admitted {
		t.Errorf("v11.0.0: %+v, want refused (first of line v11)", got)
	}
	if got := verdictOf(t, vs, "v11.2.0"); !got.Admitted {
		t.Errorf("v11.2.0: %+v, want admitted", got)
	}
	if got := verdictOf(t, vs, "v11.2.1-rc1"); got.Admitted {
		t.Errorf("v11.2.1-rc1: %+v, want refused", got)
	}
}

// A retraction or a denial removes a version; an allow entry admits a security fix before the delay.
func TestClassifyRetractDenyAllow(t *testing.T) {
	var rels []Release
	for v, tm := range fixture().versions[sdk] {
		rels = append(rels, Release{Version: v, Time: tm})
	}
	rs := []Retraction{{Low: "v0.54.5", High: "v0.54.5", Rationale: "breaks the store upgrade"}}
	deny := map[string]string{sdk + "@v0.54.4": "regression seen on a test chain"}
	allow := map[string]string{sdk + "@v0.54.3": "fix for an advisory"}
	vs := Classify(sdk, rels, "minor", judgeAt, 30*24*time.Hour, rs, deny, allow, nil)
	if got := verdictOf(t, vs, "v0.54.5"); got.Admitted || !strings.Contains(got.Reason, "retracted") {
		t.Errorf("v0.54.5: %+v, want retracted", got)
	}
	if got := verdictOf(t, vs, "v0.54.4"); got.Admitted || !strings.Contains(got.Reason, "denied") {
		t.Errorf("v0.54.4: %+v, want denied", got)
	}
	if got := verdictOf(t, vs, "v0.54.3"); !got.Admitted || !strings.Contains(got.Reason, "allowed") {
		t.Errorf("v0.54.3: %+v, want allowed", got)
	}
}

// The full report: targets, held versions, companions, next major, toolchain, pins outside the policy.
func TestReport(t *testing.T) {
	rows, issues := Report(fixture(), parseMod(t, testGoMod), testPolicy(), judgeAt)

	r := rowOf(t, rows, sdk)
	if r.Admitted != "v0.54.4" || r.Status != "behind: admitted v0.54.4" {
		t.Errorf("sdk row: %+v", r)
	}
	held := map[string]string{}
	for _, h := range r.Held {
		held[h.Version] = h.Reason
	}
	if !strings.Contains(held["v0.55.0"], "first release") || !strings.Contains(held["v0.54.5"], "retracted") {
		t.Errorf("sdk held: %v, want v0.55.0 (first of line) and v0.54.5 (retracted by v0.55.0's go.mod)", held)
	}
	want := []string{"go 1.26.5", comet + " v0.39.4 (pinned v0.38.21)", "github.com/cosmos/gogoproto v1.7.2"}
	if strings.Join(r.Requires, "|") != strings.Join(want, "|") {
		t.Errorf("sdk requires %v, want %v", r.Requires, want)
	}

	if r := rowOf(t, rows, comet); r.Admitted != "v0.39.4" || r.Newest != "v1.0.1" {
		t.Errorf("comet row: %+v, want v0.39.4 admitted at exactly 30 days, the skipped v1.0 line refused", r)
	}
	// cosmos-proto's beta is imposed by the SDK target's go.mod; client/v2's beta is our own choice;
	// an indirect pseudo-version is not ours to judge.
	got := map[string]string{}
	for _, i := range issues {
		got[i.Path] = i.ImposedBy
	}
	if len(issues) != 2 || got["github.com/cosmos/cosmos-proto"] != "imposed by "+sdk+" v0.54.4" || got["cosmossdk.io/client/v2"] != "" {
		t.Errorf("pin issues %+v", issues)
	}
	if r := rowOf(t, rows, "github.com/cosmos/ibc-go/v10"); r.Admitted != "v10.7.0" || r.NextMajor != ibc+" v11.2.0" {
		t.Errorf("ibc v10 row: %+v, want v10.7.0 and next major v11 v11.2.0", r)
	}
	if r := rowOf(t, rows, "github.com/cosmos/gogoproto"); r.Status != "up to date" || len(r.Held) != 1 || r.Held[0].Version != "v1.8.0" {
		t.Errorf("gogoproto row: %+v, want up to date with v1.8.0 held as first of its line", r)
	}
	if r := rowOf(t, rows, "github.com/cosmos/cosmos-proto"); r.Status != "no admitted version" {
		t.Errorf("cosmos-proto row: %+v, want no admitted version (betas only)", r)
	}
	tc := rowOf(t, rows, toolchainModule)
	if tc.Pinned != "go1.26.10" || tc.Admitted != "go1.26.9" || tc.Status != "pin outside the policy" || !strings.Contains(tc.PinNote, "19 days ago") {
		t.Errorf("toolchain row: %+v, want pin go1.26.10 outside the delay, go1.26.9 admitted", tc)
	}
	for _, h := range tc.Held {
		if h.Version == "go1.27.0" && !strings.Contains(h.Reason, "first release of line v1.27") {
			t.Errorf("go1.27.0 held for %q", h.Reason)
		}
	}

	var out bytes.Buffer
	if code := Print(&out, rows, issues, judgeAt, testPolicy()); code == 1 && !strings.Contains(out.String(),
		"cosmossdk.io/client/v2 v2.0.0-beta.11: pre-release (beta.11), chosen here, refused by the policy") {
		t.Errorf("the report does not refuse the chosen beta: %s", out.String())
	} else if code != 1 {
		t.Errorf("exit code %d, want 1 (gaps)\n%s", code, out.String())
	}
}

// A failed lookup is never read as "nothing newer": the row says "?" and the exit code is 2.
func TestReportLookupFailureIsNotUpToDate(t *testing.T) {
	fp := fixture()
	fp.fail = map[string]bool{"github.com/cosmos/gogoproto": true}
	rows, issues := Report(fp, parseMod(t, testGoMod), testPolicy(), judgeAt)
	r := rowOf(t, rows, "github.com/cosmos/gogoproto")
	if !r.Failed || r.Admitted != "?" || r.Status == "up to date" {
		t.Errorf("failed row: %+v", r)
	}
	var out bytes.Buffer
	if code := Print(&out, rows, issues, judgeAt, testPolicy()); code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
}

// Every pin at its newest admitted version gives exit code 0.
func TestReportAllUpToDate(t *testing.T) {
	pol := Policy{MinAgeDays: 30, Modules: []PolicyModule{{Path: comet, Line: "minor",
		SkipLines: []SkipLine{{Line: "v1.0", Reason: "abandoned upstream"}}}}}
	mf := parseMod(t, "module m\n\nrequire github.com/cometbft/cometbft v0.39.4\n")
	rows, issues := Report(fixture(), mf, pol, judgeAt)
	var out bytes.Buffer
	if code := Print(&out, rows, issues, judgeAt, pol); code != 0 {
		t.Errorf("exit code %d, want 0\n%s", code, out.String())
	}
}

// The proxy client escapes paths, reads .info dates and maps 404 and 410 to "not found".
func TestProxySource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github.com/!burnt!sushi/toml/@v/list":
			fmt.Fprint(w, "v1.3.0\nv1.4.0\n")
		case "/github.com/!burnt!sushi/toml/@v/v1.4.0.info":
			fmt.Fprint(w, `{"Version":"v1.4.0","Time":"2026-01-02T03:04:05Z"}`)
		case "/github.com/!burnt!sushi/toml/@v/v1.3.0.info":
			fmt.Fprint(w, `{"Version":"v1.3.0"}`)
		case "/example.com/gone/@v/list":
			w.WriteHeader(http.StatusGone)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	p := proxySource{base: srv.URL, client: srv.Client()}
	vs, err := p.List("github.com/BurntSushi/toml")
	if err != nil || strings.Join(vs, ",") != "v1.3.0,v1.4.0" {
		t.Fatalf("list: %v %v", vs, err)
	}
	if tm, err := p.Time("github.com/BurntSushi/toml", "v1.4.0"); err != nil || !tm.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("time: %v %v", tm, err)
	}
	if _, err := p.Time("github.com/BurntSushi/toml", "v1.3.0"); err == nil {
		t.Error("an .info without a time must be an error, not the zero date")
	}
	if _, err := p.List("example.com/gone"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("410: %v, want not found", err)
	}
	if _, err := p.List("example.com/broken"); err == nil || strings.Contains(err.Error(), "not found") {
		t.Errorf("500: %v, want an error that is not 'not found'", err)
	}
}

// The policy file is parsed strictly: unknown fields, a bad line or a reasonless entry are refused.
func TestLoadPolicy(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"ok":      `{"min_age_days":30,"modules":[{"path":"a","line":"minor"}]}`,
		"unknown": `{"min_age_days":30,"modules":[{"path":"a","line":"minor"}],"extra":1}`,
		"line":    `{"min_age_days":30,"modules":[{"path":"a","line":"patch"}]}`,
		"zero":    `{"min_age_days":0,"modules":[{"path":"a","line":"minor"}]}`,
		"reason":  `{"min_age_days":30,"modules":[{"path":"a","line":"minor"}],"allow":[{"module":"a","version":"v1.0.1","reason":" "}]}`,
		"skip":    `{"min_age_days":30,"modules":[{"path":"a","line":"minor","skip_lines":[{"line":"one","reason":"x"}]}]}`,
	}
	for name, body := range cases {
		p := filepath.Join(dir, name+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadPolicy(p)
		if (err == nil) != (name == "ok") {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}

// Go toolchain names map to semver so that the line rules apply to them unchanged.
func TestToolchainSemver(t *testing.T) {
	for in, want := range map[string]string{"go1.26.10": "v1.26.10", "go1.27rc2": "v1.27.0-rc2", "go1.27.0": "v1.27.0", "go1.27": "v1.27.0"} {
		if got, ok := toolchainSemver(in); !ok || got != want {
			t.Errorf("%s -> %s %v, want %s", in, got, ok, want)
		}
	}
	if _, ok := toolchainSemver("gox"); ok {
		t.Error("gox must not parse")
	}
}

// An allow entry admits a security release of the toolchain before the delay, a skipped line is not
// followed, and the toolchain row speaks Go names, never semver.
func TestToolchainAllowSkipAndNames(t *testing.T) {
	pol := Policy{MinAgeDays: 30,
		Modules: []PolicyModule{{Path: toolchainModule, Line: "minor",
			SkipLines: []SkipLine{{Line: "go1.27", Reason: "no pilot release is built on Go 1.27"}}}},
		Allow: []Entry{{Module: toolchainModule, Version: "v1.26.10", Reason: "security fixes to crypto/x509"}}}
	mf := parseMod(t, `module m

go 1.26.0

toolchain go1.26.9
`)
	rows, _ := Report(fixture(), mf, pol, judgeAt)
	r := rowOf(t, rows, toolchainModule)
	if r.Admitted != "go1.26.10" || r.Status != "behind: admitted go1.26.10" || r.Newest != "go1.27.3" {
		t.Errorf("toolchain row: %+v", r)
	}
	for _, h := range r.Held {
		if strings.HasPrefix(h.Version, "go1.27") && !strings.Contains(h.Reason, "not followed by the policy") {
			t.Errorf("%s held for %q, want the skipped line", h.Version, h.Reason)
		}
	}
}

// A pseudo-version of a module that has no tag upstream stands when the policy names it; the same
// pseudo-version of any other module is refused.
func TestUntaggedPseudoVersion(t *testing.T) {
	pol := Policy{MinAgeDays: 30, Modules: []PolicyModule{{Path: "github.com/cosmos/gogoproto", Line: "minor"}},
		Untagged: []Untagged{{Module: "google.golang.org/genproto/googleapis/api", Reason: "its author tags no release"}}}
	mf := parseMod(t, `module m

require (
	google.golang.org/genproto/googleapis/api v0.0.0-20260526163538-3dc84a4a5aaa
	example.com/other v0.0.0-20260526163538-3dc84a4a5aaa
)
`)
	_, issues := Report(fixture(), mf, pol, judgeAt)
	got := map[string]string{}
	for _, i := range issues {
		got[i.Path] = i.ImposedBy
	}
	if !strings.HasPrefix(got["google.golang.org/genproto/googleapis/api"], "no tagged release upstream") || got["example.com/other"] != "" || len(got) != 2 {
		t.Errorf("issues %+v", issues)
	}
}
