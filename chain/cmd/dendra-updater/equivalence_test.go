package main

// The validator and the updater must agree on every plan, including unreadable trees.

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func planScript(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "deploy", "shared", "upgrade-plans.sh")
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlansAgainstScript(t *testing.T) {
	needTools(t, "bash", "awk")
	script := planScript(t)
	cases := map[string]string{
		"literal":      "package app\n\nvar upgradePlans = []string{\"v2\"}\n",
		"two":          "var upgradePlans = []string{\"v2\", \"v3-x.y_z\"}\n",
		"const":        "const UpgradeName = \"epoch-17\"\n\nvar upgradePlans = []string{UpgradeName}\n",
		"const typed":  "const UpgradeName string = \"e17\" // the plan\nvar upgradePlans = []string{UpgradeName, \"b\"}\n",
		"const block":  "const (\n\tA = \"one\"\n\tB string = \"two\"\n)\nvar upgradePlans = []string{\n\tA,\n\tB, // second\n}\n",
		"empty":        "var upgradePlans = []string{}\n",
		"empty decl":   "var upgradePlans []string\n",
		"none":         "package app\n",
		"unknown item": "var upgradePlans = []string{Missing}\n",
		"call item":    "var upgradePlans = []string{name()}\n",
		"bad alphabet": "var upgradePlans = []string{\"has space\"}\n",
		"empty string": "var upgradePlans = []string{\"\"}\n",
		"crlf":         "const X = \"c\"\r\nvar upgradePlans = []string{X}\r\n",
		"comment url":  "var upgradePlans = []string{\"http://x\"}\n",
		"unclosed":     "var upgradePlans = []string{\n\t\"a\",\n",
		"two vars":     "var upgradePlans = []string{\"a\"}\nvar upgradePlans = []string{\"b\"}\n",
		"err in name":  "var upgradePlans = []string{\"xERR y\"}\n",
		"no newline":   "var upgradePlans = []string{\"v9\"}",
		"long":         "var upgradePlans = []string{\"" + strings.Repeat("a", 129) + "\"}\n",
		"const after":  "var upgradePlans = []string{Late}\nconst Late = \"late\"\n",
		"after block":  "const (\n\tA = \"one\"\n)\nB = \"two\"\nvar upgradePlans = []string{B}\n",
	}
	for name, src := range cases {
		tree := t.TempDir()
		os.MkdirAll(filepath.Join(tree, "chain", "app"), 0o755)
		if err := os.WriteFile(filepath.Join(tree, "chain", "app", "upgrades.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script, tree)
		out, _ := cmd.Output()
		code := cmd.ProcessState.ExitCode()
		pr := plansOfTree(tree)
		mine := fmt.Sprintf("plans_state=%s\nplans=%s\nplans_why=%s\n", pr.State, pr.Plans, pr.Why)
		myCode := map[string]int{"read": 0, "none": 2}[pr.State]
		if pr.State == "unreadable" {
			myCode = 3
		}
		if string(out) != mine || code != myCode {
			t.Errorf("%s: script (%d)\n%s\nhere (%d)\n%s", name, code, out, myCode, mine)
		}
	}
	// No upgrades.go at all.
	tree := t.TempDir()
	out, _ := exec.Command("bash", script, tree).Output()
	pr := plansOfTree(tree)
	if mine := fmt.Sprintf("plans_state=%s\nplans=%s\nplans_why=%s\n", pr.State, pr.Plans, pr.Why); string(out) != mine {
		t.Errorf("absent file: script\n%s\nhere\n%s", out, mine)
	}
}

// The reader finds upgrades.go under chain, or under chain only when the tree has no chain at all.
func TestPlansLayoutAgainstScript(t *testing.T) {
	needTools(t, "bash", "awk")
	script := planScript(t)
	const plans = "var upgradePlans = []string{\"v2\"}\n"
	for name, files := range map[string][]string{
		// Case names never spell a folder: the public tree names both folders chain, and two equal keys would not compile.
		"plain folder only":       {"chain/app/upgrades.go"},
		"source folder only":      {"chain/app/upgrades.go"},
		"both":                    {"chain/app/upgrades.go", "chain/app/upgrades.go"},
		"source folder is empty":  {"chain/app/upgrades.go", "chain/other"},
		"source folder is a file": {"chain/app/upgrades.go"},
	} {
		const sourceDir, plainDir = "chain", "chain"
		if name == "source folder is a file" && sourceDir == plainDir {
			continue // a tree with a single folder name has no source folder to replace by a file
		}
		tree := t.TempDir()
		for _, f := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(tree, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tree, f), []byte(plans), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if name == "source folder is a file" {
			if err := os.WriteFile(filepath.Join(tree, sourceDir), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", script, tree)
		out, _ := cmd.Output()
		code := cmd.ProcessState.ExitCode()
		pr := plansOfTree(tree)
		mine := fmt.Sprintf("plans_state=%s\nplans=%s\nplans_why=%s\n", pr.State, pr.Plans, pr.Why)
		myCode := map[string]int{"read": 0, "none": 2}[pr.State]
		if pr.State == "unreadable" {
			myCode = 3
		}
		if string(out) != mine || code != myCode {
			t.Errorf("%s: script (%d)\n%s\nhere (%d)\n%s", name, code, out, myCode, mine)
		}
	}
}

func TestKitSettings(t *testing.T) {
	for _, c := range []struct {
		env, key, val, want string
		unset               bool
	}{
		{"A=1\nB=2\n", "B", "3", "A=1\nB=3\n", false},
		{"A=1\nB=2\nB=4\n", "B", "3", "A=1\nB=3\n", false},
		{"A=1\n", "C", "x", "A=1\nC=x\n", false},
		{"A=1", "C", "x", "A=1\nC=x\n", false},
		{"", "C", "x", "C=x\n", false},
		{"\n", "C", "x", "\nC=x\n", false},
		{"A=1\r\nB=2\r\n", "B", "9", "A=1\r\nB=9\n", false},
		{"A=1\nB=2\nB=3\n", "B", "", "A=1\n", true},
		{"BB=1\nB=2\n", "B", "7", "BB=1\nB=7\n", false},
		{"A=1\n\n\nB=2\n", "B", "", "A=1\n\n\n", true},
	} {
		k := &kit{Dir: t.TempDir()}
		if err := os.WriteFile(k.env(), []byte(c.env), 0600); err != nil {
			t.Fatal(err)
		}
		if err := k.set(c.key, c.val, c.unset); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(k.env()); err != nil || string(got) != c.want {
			t.Errorf("editing %q: got %q (%v), want %q", c.env, got, err, c.want)
		}
	}
}

func TestAppliedPlanHeight(t *testing.T) {
	varint := func(n uint64) []byte {
		var b []byte
		for n >= 128 {
			b = append(b, byte(n&127|128))
			n >>= 7
		}
		return append(b, byte(n))
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	bodies := map[string]struct{ body, want string }{
		"applied":       {`{"result":{"response":{"code":0,"value":"` + b64(append([]byte{8}, varint(4242)...)) + `"}}}`, "4242"},
		"applied big":   {`{"result":{"response":{"value":"` + b64(append([]byte{8}, varint(1<<40)...)) + `"}}}`, "1099511627776"},
		"never":         {`{"result":{"response":{"code":0,"value":""}}}`, "0"},
		"null value":    {`{"result":{"response":{"value":null}}}`, "0"},
		"false value":   {`{"result":{"response":{"value":false}}}`, "0"},
		"no value":      {`{"result":{"response":{}}}`, "0"},
		"code 18":       {`{"result":{"response":{"code":18,"value":""}}}`, "?"},
		"code string":   {`{"result":{"response":{"code":"0","value":""}}}`, "?"},
		"other field":   {`{"result":{"response":{"value":"` + b64([]byte{16, 1}) + `"}}}`, "?"},
		"trailing":      {`{"result":{"response":{"value":"` + b64([]byte{8, 1, 0}) + `"}}}`, "?"},
		"truncated":     {`{"result":{"response":{"value":"` + b64([]byte{8, 200}) + `"}}}`, "?"},
		"bad base64":    {`{"result":{"response":{"value":"!!!"}}}`, "?"},
		"not json":      {`oops`, "?"},
		"no result":     {`{}`, "?"},
		"response list": {`{"result":{"response":[1]}}`, "?"},
		"value number":  {`{"result":{"response":{"value":5}}}`, "?"},
	}
	old := rpcClient.Transport
	t.Cleanup(func() { rpcClient.Transport = old })
	for name, tc := range bodies {
		rpcClient.Transport = pinTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme != "http" || req.URL.Path != "/abci_query" || req.URL.Query().Get("data") != "0x0a03763137" {
				t.Fatalf("unexpected applied plan request %s", req.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		for _, rpc := range []string{"http://node.invalid", "tcp://node.invalid"} {
			if got := appliedHeight(rpc, "v17"); got != tc.want {
				t.Errorf("%s via %s gave %q, want %q", name, rpc, got, tc.want)
			}
		}
	}
	calls := 0
	rpcClient.Transport = pinTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 500, Body: http.NoBody}, nil
	})
	for _, c := range [][2]string{{"http://node.invalid", "v17"}, {"ftp://x", "v17"}, {"http://node.invalid", "bad name"}} {
		if got := appliedHeight(c[0], c[1]); got != "?" {
			t.Errorf("%v gave %q, want ?", c, got)
		}
	}
	if calls != 1 {
		t.Errorf("sent %d requests, want only the valid one", calls)
	}
}

func mustTime(t *testing.T, v string) time.Time {
	t.Helper()
	x, err := time.Parse(time.RFC3339, v)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestAppliedHeightOverflow(t *testing.T) {
	old := rpcClient.Transport
	t.Cleanup(func() { rpcClient.Transport = old })
	for _, last := range []byte{1, 2} {
		// The SDK encodes a signed int64 height. The tenth byte cannot add another bit.
		payload := []byte{8, 129, 128, 128, 128, 128, 128, 128, 128, 128, last}
		body := `{"result":{"response":{"value":"` + base64.StdEncoding.EncodeToString(payload) + `"}}}`
		rpcClient.Transport = pinTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if got := appliedHeight("http://node.invalid", "v17"); got != "?" {
			t.Errorf("overflow gave height %s", got)
		}
	}
}

func TestReadinessChainIdentity(t *testing.T) {
	old := rpcClient.Transport
	t.Cleanup(func() { rpcClient.Transport = old })
	for _, network := range []string{"other", "", "dendra"} {
		f := newReleaseFixture(t)
		if err := os.WriteFile(f.k.env(), []byte("DENDRA_NETWORK=mainnet\nDENDRA_NODE=http://rpc.invalid\n"), 0600); err != nil {
			t.Fatal(err)
		}
		body := `{"result":{"node_info":{"network":"` + network + `"},"sync_info":{"latest_block_height":"172"}}}`
		rpcClient.Transport = pinTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		f.readinessOf(&candidate{Tag: "v1.0.0", Obj: testCommit, Trust: &trust{Statement: &statement{}}})
		want := int64(-1)
		if network == "dendra" {
			want = 172
		}
		if got := f.st.Seen[testCommit].FirstHeight; got != want {
			t.Errorf("network %q: height %d, want %d", network, got, want)
		}
	}
}

func TestAppliedHeightIncompleteReply(t *testing.T) {
	old := rpcClient.Transport
	t.Cleanup(func() { rpcClient.Transport = old })
	doc := `{"result":{"response":{"value":"CAU="}}}`
	body := doc + strings.Repeat(" ", (1<<20)-len(doc))
	rpcClient.Transport = pinTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if got := appliedHeight("http://node.invalid", "v17"); got != "5" {
		t.Errorf("reply at the limit: %s", got)
	}
	body += "{}"
	if got := appliedHeight("http://node.invalid", "v17"); got != "?" {
		t.Errorf("used the prefix of an oversized reply: %s", got)
	}
}
