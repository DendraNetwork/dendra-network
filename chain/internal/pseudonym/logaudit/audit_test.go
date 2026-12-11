package logaudit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSrc(t *testing.T, src string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package main\n"+src), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAuditCatchesEachLeakShape(t *testing.T) {
	for name, src := range map[string]string{
		"logf with the peer":        `func f(r *req) { logf("from %s", r.RemoteAddr) }`,
		"logf with clientIP call":   `func f(g *gw, r *req) { g.logf("from %s", g.clientIP(r)) }`,
		"Printf with the prompt":    `func f(prompt string) { fmt.Printf("asked %q", prompt) }`,
		"stderr write with content": `func f(content string) { fmt.Fprintln(os.Stderr, content) }`,
		"stdout write with answer":  `func f(answer string) { fmt.Fprintf(os.Stdout, "%s", answer) }`,
		"nested in an expression":   `func f(msgs []string) { logf("%d %s", len(msgs), strings.Join(msgs, ",")) }`,
		"std stream by a parameter": `func f(stderr io.Writer, body string) { fmt.Fprintf(stderr, "%s", body) }`,
	} {
		got, err := Audit(writeSrc(t, src))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) == 0 {
			t.Errorf("%s: no finding", name)
		}
	}
}

func TestAuditLeavesCleanCallsAlone(t *testing.T) {
	src := `
func f(w io.Writer, body string, id string) {
	logf("job %s opened", id)                     // an id is not content
	fmt.Fprintf(w, "%s", body)                    // a response, not a journal
	err := fmt.Errorf("bad %s", body)             // builds an error, writes nothing
	_ = err
	go func() { logf("static text") }()
}`
	got, err := Audit(writeSrc(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("false positive: %v", got)
	}
}

func TestAuditSkipsTestFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x_test.go"), []byte("package main\nfunc f(prompt string){ logf(\"%s\", prompt) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := Audit(dir); len(got) != 0 {
		t.Fatalf("a test file was audited: %v", got)
	}
}

func TestFindingNamesTheCall(t *testing.T) {
	f := Finding{File: "a.go", Line: 3, Name: "prompt", Call: "logf"}
	if s := f.String(); !strings.Contains(s, "a.go:3") || !strings.Contains(s, "prompt") {
		t.Fatalf("%q", s)
	}
}

func TestBareServersFlagsAServerWithoutErrorLog(t *testing.T) {
	bare := writeSrc(t, `func f() { _ = &http.Server{Addr: ":1"} }`)
	if got, err := BareServers(bare); err != nil || len(got) != 1 {
		t.Fatalf("bare server: %v %v", got, err)
	}
	nilLog := writeSrc(t, `func f() { _ = &http.Server{Addr: ":1", ErrorLog: nil} }`)
	if got, _ := BareServers(nilLog); len(got) != 1 {
		t.Fatalf("a nil ErrorLog: %v", got)
	}
	set := writeSrc(t, `func f() { _ = &http.Server{Addr: ":1", ErrorLog: pseudonym.ServerErrorLog(w, "x")} }`)
	if got, err := BareServers(set); err != nil || len(got) != 0 {
		t.Fatalf("server with ErrorLog: %v %v", got, err)
	}
	other := writeSrc(t, `func f() { _ = &other.Server{Addr: ":1"} }`)
	if got, _ := BareServers(other); len(got) != 0 {
		t.Fatalf("a server of another package: %v", got)
	}
}
