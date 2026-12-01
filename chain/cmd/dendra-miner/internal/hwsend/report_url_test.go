package hwsend

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// G107, R194: the address of the hardware registry is read from the kit's signed network file (hw_report_url,
// carried to this package as ReportURLEnv), never compiled into the binary.

// testReport is the testnet's registry, as the Python reference hw_sender.py names it: the tests of this package
// give it through the environment, as the network file would.
const testReport = "https://hw.example.invalid/hw-report"

func TestNoRegistryNamedSendsNothing(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	f := fake{health: mark, healthCode: 200, status: status(`"42"`, "false"), postCode: 200}
	res := OneRound("dm1abc", keydir(t, "dm1abc"), map[string]string{DetailDirEnv: t.TempDir()}, f.deps(now))
	if res.Outcome() != Unconfigured || len(f.gets) != 0 || len(f.signed) != 0 || len(f.posted) != 0 {
		t.Fatalf("outcome %v, gets %v, signed %d, posted %d: want nothing asked, signed or sent", res.Outcome(), f.gets, len(f.signed), len(f.posted))
	}
	for _, bad := range []string{"ftp://hw.example.invalid/r", "hw.example.invalid/r", "https://u@example.com/r"} {
		res = OneRound("dm1abc", keydir(t, "dm1abc"), map[string]string{DetailDirEnv: t.TempDir(), ReportURLEnv: bad}, f.deps(now))
		if res.Outcome() != Unconfigured || len(f.gets) != 0 {
			t.Fatalf("%q: outcome %v, gets %v", bad, res.Outcome(), f.gets)
		}
	}
}

func TestTheNamedRegistryIsAsked(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	var posted []string
	f := fake{health: mark, healthCode: 200, status: status(`"42"`, "false"), postCode: 200}
	d := f.deps(now)
	get := d.Get
	d.Get = func(u string, timeout time.Duration) (int, string, int) {
		if u == "https://hw.example.invalid/r/health" {
			u = testReport + "/health"
		}
		return get(u, timeout)
	}
	d.Post = func(u string, body []byte, h map[string]string) (int, string) {
		posted = append(posted, u)
		return 200, ""
	}
	dir := t.TempDir()
	res := OneRound("dm1abc", keydir(t, "dm1abc"), map[string]string{DetailDirEnv: dir, ReportURLEnv: "https://hw.example.invalid/r/"}, d)
	if len(f.gets) == 0 || f.gets[0] != testReport+"/health" || res.Outcome() != Sent || len(posted) != 1 || posted[0] != "https://hw.example.invalid/r" {
		t.Fatalf("outcome %v (%v), gets %v, posted %v", res.Outcome(), res["why"], f.gets, posted)
	}
}

// No source of the package names a host: the address comes from the network file.
func TestNoRegistryHostCompiledIn(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "dendranetwork.com") {
			t.Errorf("%s names a host of the project: the registry's address is the network file's hw_report_url", f)
		}
	}
}
