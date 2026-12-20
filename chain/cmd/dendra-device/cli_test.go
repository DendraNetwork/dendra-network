package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type cli struct {
	t        *testing.T
	home     string
	out, err bytes.Buffer
	terminal bool
}

func (c *cli) configDir() (string, error) { return filepath.Dir(c.home), nil }

func (c *cli) run(stdin string, args ...string) int {
	c.out.Reset()
	c.err.Reset()
	e := &env{configDir: c.configDir,
		stdin: strings.NewReader(stdin), stdout: &c.out, stderr: &c.err,
		getenv: func(string) string { return "" }, now: time.Now, httpClient: newHTTPClient(),
		isTerminal:    func() bool { return c.terminal },
		stdinTerminal: func() bool { return c.terminal },
		readSecret:    func(string) (string, error) { return "", errors.New("no terminal in a test") },
	}
	return run(args, e)
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	dir := t.TempDir()
	pf := filepath.Join(dir, "pass")
	if err := os.WriteFile(pf, []byte(goodPass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &cli{t: t, home: filepath.Join(dir, "home")}
}

func (c *cli) common() []string {
	return []string{"--home", c.home, "--passphrase-file", filepath.Join(filepath.Dir(c.home), "pass")}
}

func TestCLIInitShowsNoWordsThroughAPipe(t *testing.T) {
	c := newCLI(t)
	if code := c.run("", append([]string{"init"}, c.common()...)...); code == 0 {
		t.Fatal("init ran with no terminal and no --no-phrase")
	}
	if _, err := os.Stat(filepath.Join(c.home, "key.json")); err == nil {
		t.Fatal("a key was written although the words could not be shown")
	}
	if code := c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...); code != 0 {
		t.Fatalf("init --no-phrase: %d %s", code, c.err.String())
	}
	if strings.Count(c.out.String(), " ") > 6 {
		t.Fatalf("words were printed: %q", c.out.String())
	}
	if code := c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...); code == 0 {
		t.Fatal("a second init overwrote the key")
	}
	if code := c.run("", append([]string{"address"}, c.common()...)...); code != 0 || !strings.Contains(c.out.String(), "dendra1") {
		t.Fatalf("address: %d %q %q", code, c.out.String(), c.err.String())
	}
}

func TestCLIInitOnATerminalShowsTheWordsOnce(t *testing.T) {
	c := newCLI(t)
	c.terminal = true
	if code := c.run("", append([]string{"init"}, c.common()...)...); code != 0 {
		t.Fatalf("init: %d %s", code, c.err.String())
	}
	var words []string
	for _, l := range strings.Split(c.out.String(), "\n") {
		if f := strings.Fields(l); len(f) == 24 {
			words = f
		}
	}
	if words == nil {
		t.Fatalf("no 24 words in the output: %q", c.out.String())
	}
	k, err := keyFromPhrase(strings.Join(words, " "))
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := addressOf(k)
	if !strings.Contains(c.out.String(), addr) {
		t.Fatal("the words shown do not give the address the key file carries")
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(filepath.Join(c.home, "key.json")); st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %o", st.Mode().Perm())
		}
	}
}

func TestCLIAskNeedsABound(t *testing.T) {
	c := newCLI(t)
	c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...)
	args := append([]string{"ask", "--info-url", "http://127.0.0.1:1/network-info.txt"}, c.common()...)
	if code := c.run("", append(args, "hello")...); code == 0 || !strings.Contains(c.err.String(), "--max-dndr") {
		t.Fatalf("ask without a bound: %d %q", code, c.err.String())
	}
	if code := c.run("", append(args, "--max-dndr", "0", "hello")...); code == 0 {
		t.Fatal("a bound of zero was accepted")
	}
}

// The whole command, from the key file to the printed answer, against the fake network.
func TestCLIAskEndToEnd(t *testing.T) {
	f := newFakeNet(t)
	c := newCLI(t)
	if code := c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...); code != 0 {
		t.Fatal(c.err.String())
	}
	c.run("", append([]string{"address"}, c.common()...)...)
	addr := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(c.out.String()), "address:"))
	f.fund(addr, 5*udndrPerDNDR)
	base := append([]string{"--info-url", f.infoURL()}, c.common()...)
	if code := c.run("", append([]string{"price"}, base...)...); code != 0 || !strings.Contains(c.out.String(), "DNDR") || strings.Contains(c.out.String(), "udndr") {
		t.Fatalf("price: %d %q %q", code, c.out.String(), c.err.String())
	}
	if n := len(f.broadcasts); n != 0 {
		t.Fatalf("price broadcast %d transaction(s)", n)
	}
	askArgs := append([]string{"ask", "--max-dndr", "1", "--timeout", "30s"}, base...)
	// the question comes from standard input: nothing in the process list, no warning
	code := c.run("say \x1b[2Jhi\n", askArgs...)
	if code != 0 {
		t.Fatalf("ask: %d %q", code, c.err.String())
	}
	if !strings.Contains(c.out.String(), "answer from miner1 to: say") || strings.ContainsRune(c.out.String(), 0x1b) {
		t.Fatalf("answer %q", c.out.String())
	}
	if !strings.Contains(c.err.String(), "paid:") || strings.Contains(c.err.String(), "process list") {
		t.Fatalf("report %q", c.err.String())
	}
	if _, err := os.Stat(filepath.Join(c.home, "journal.log")); err != nil {
		t.Fatalf("no journal: %v", err)
	}
	// from a file
	qf := filepath.Join(t.TempDir(), "q.txt")
	os.WriteFile(qf, []byte("from a file"), 0o600)
	if code := c.run("", append(askArgs, "--prompt-file", qf)...); code != 0 || !strings.Contains(c.out.String(), "to: from a file") {
		t.Fatalf("prompt file: %d %q %q", code, c.out.String(), c.err.String())
	}
	// as an argument: allowed, and said to be visible
	if code := c.run("", append(askArgs, "an argument")...); code != 0 || !strings.Contains(c.err.String(), "process list") {
		t.Fatalf("argument: %d %q", code, c.err.String())
	}
	if code := c.run("x", append(askArgs, "--prompt-file", qf, "and an argument")...); code == 0 {
		t.Fatal("a file and an argument were both accepted")
	}
}

// The passphrase file is a secret like the key file: one that other users can read is refused.
func TestCLIRefusesAPassphraseFileOthersCanRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	c := newCLI(t)
	c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...)
	pf := filepath.Join(filepath.Dir(c.home), "pass")
	if err := os.Chmod(pf, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := c.run("", append([]string{"address"}, c.common()...)...); code == 0 || !strings.Contains(c.err.String(), "passphrase file") {
		t.Fatalf("a world-readable passphrase file was used: %d %q", code, c.err.String())
	}
	os.Remove(filepath.Join(c.home, "key.json"))
	if code := c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...); code == 0 {
		t.Fatal("init used a world-readable passphrase file")
	}
}

// A journal that cannot be written stops the run before the escrow: money is never spent unrecorded.
func TestAskSpendsNothingWhenTheJournalCannotBeWritten(t *testing.T) {
	r := newRig(t, 10, nil)
	blocker := filepath.Join(r.dir, "afile")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.d.journal = &journal{path: filepath.Join(blocker, "journal.log"), now: time.Now}
	start := r.f.balance(r.d.addr)
	if _, err := r.ask(t, fastOptions("q")); err == nil {
		t.Fatal("ask went on with no journal")
	}
	assertNothingSpent(t, r, start)
}
