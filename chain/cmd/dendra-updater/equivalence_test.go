package main

// Readers of kit_update.sh checked against their Go counterparts on the same inputs: the shipped shell
// text is extracted from deploy/testnet-miner/kit_update.sh and run, never a copy of it. Three answers
// for each case: equal, a difference (the bench fails), or not measured (a tool is missing, printed).

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func kitUpdateScript(t *testing.T) (string, []byte) {
	t.Helper()
	dir, _ := filepath.Abs(filepath.Join("..", "..", "..", "deploy", "testnet-miner"))
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		// The published tree drops the retired testnet kit whole: the script these tests compare against is not there.
		// A kit folder present without its script still fails below.
		t.Skip("this tree carries no deploy/testnet-miner (the published tree drops the retired testnet kit)")
	}
	p := filepath.Join(dir, "kit_update.sh")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("kit_update.sh: %v", err)
	}
	return p, b
}

// shellFunction extracts one function of kit_update.sh, from "name(){" to its closing "}" at column 0.
func shellFunction(t *testing.T, src []byte, name string) string {
	t.Helper()
	var out []string
	in := false
	for _, l := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(l, name+"(){") {
			in = true
		}
		if in {
			out = append(out, l)
			if l == "}" || (len(out) == 1 && strings.HasSuffix(l, "}")) {
				break
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("kit_update.sh has no function %s: the bench reads a shape that changed", name)
	}
	return strings.Join(out, "\n")
}

func TestPlansAgainstScript(t *testing.T) {
	needTools(t, "bash", "awk")
	script, _ := kitUpdateScript(t)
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
		cmd := exec.Command("bash", script, "--plans", tree)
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
	out, _ := exec.Command("bash", script, "--plans", tree).Output()
	pr := plansOfTree(tree)
	if mine := fmt.Sprintf("plans_state=%s\nplans=%s\nplans_why=%s\n", pr.State, pr.Plans, pr.Why); string(out) != mine {
		t.Errorf("absent file: script\n%s\nhere\n%s", out, mine)
	}
}

// The reader finds upgrades.go under chain, or under chain only when the tree has no chain at all.
func TestPlansLayoutAgainstScript(t *testing.T) {
	needTools(t, "bash", "awk")
	script, _ := kitUpdateScript(t)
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
		cmd := exec.Command("bash", script, "--plans", tree)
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

func TestKitsetAgainstScript(t *testing.T) {
	needTools(t, "bash", "awk")
	_, src := kitUpdateScript(t)
	fn := shellFunction(t, src, "kitset")
	cases := []struct {
		env, key, val string
		unset         bool
	}{
		{"A=1\nB=2\n", "B", "3", false},
		{"A=1\nB=2\nB=4\n", "B", "3", false},
		{"A=1\n", "C", "x", false},
		{"A=1", "C", "x", false},
		{"", "C", "x", false},
		{"\n", "C", "x", false},
		{"A=1\r\nB=2\r\n", "B", "9", false},
		{"A=1\nB=2\nB=3\n", "B", "", true},
		{"BB=1\nB=2\n", "B", "7", false},
		{"A=1\n\n\nB=2\n", "B", "", true},
	}
	for i, c := range cases {
		dir := t.TempDir()
		k := &kit{Dir: dir}
		os.WriteFile(k.env(), []byte(c.env), 0o644)
		if err := k.set(c.key, c.val, c.unset); err != nil {
			t.Fatal(err)
		}
		mine, _ := os.ReadFile(k.env())
		os.WriteFile(k.env(), []byte(c.env), 0o644)
		u := ""
		if c.unset {
			u = "unset"
		}
		sh := "KIT=\"$1\"\n" + fn + "\nkitset \"$2\" \"$3\" \"$4\"\n"
		if out, err := exec.Command("bash", "-c", sh, "bash", dir, c.key, c.val, u).CombinedOutput(); err != nil {
			t.Fatalf("case %d: %v %s", i, err, out)
		}
		theirs, _ := os.ReadFile(k.env())
		if !bytes.Equal(mine, theirs) {
			t.Errorf("case %d: script %q, here %q", i, theirs, mine)
		}
	}
}

func TestAppliedHeightAgainstScript(t *testing.T) {
	needTools(t, "bash", "curl", "python3")
	_, src := kitUpdateScript(t)
	fn := shellFunction(t, src, "applied_height_via_rpc")
	varint := func(n uint64) []byte {
		var b []byte
		for n >= 128 {
			b = append(b, byte(n&127|128))
			n >>= 7
		}
		return append(b, byte(n))
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	bodies := map[string]string{
		"applied":       `{"result":{"response":{"code":0,"value":"` + b64(append([]byte{8}, varint(4242)...)) + `"}}}`,
		"applied big":   `{"result":{"response":{"value":"` + b64(append([]byte{8}, varint(1<<40)...)) + `"}}}`,
		"never":         `{"result":{"response":{"code":0,"value":""}}}`,
		"null value":    `{"result":{"response":{"value":null}}}`,
		"false value":   `{"result":{"response":{"value":false}}}`,
		"no value":      `{"result":{"response":{}}}`,
		"code 18":       `{"result":{"response":{"code":18,"value":""}}}`,
		"code string":   `{"result":{"response":{"code":"0","value":""}}}`,
		"other field":   `{"result":{"response":{"value":"` + b64([]byte{16, 1}) + `"}}}`,
		"trailing":      `{"result":{"response":{"value":"` + b64([]byte{8, 1, 0}) + `"}}}`,
		"truncated":     `{"result":{"response":{"value":"` + b64([]byte{8, 200}) + `"}}}`,
		"bad base64":    `{"result":{"response":{"value":"!!!"}}}`,
		"not json":      `oops`,
		"no result":     `{}`,
		"response list": `{"result":{"response":[1]}}`,
		"value number":  `{"result":{"response":{"value":5}}}`,
	}
	for name, body := range bodies {
		b := body
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(b)) }))
		sh := fn + "\napplied_height_via_rpc \"$1\" \"$2\"\n"
		for _, rpc := range []string{srv.URL, "tcp://" + strings.TrimPrefix(srv.URL, "http://")} {
			out, _ := exec.Command("bash", "-c", sh, "bash", rpc, "v17").Output()
			if mine := appliedHeight(rpc, "v17"); mine != string(out) {
				t.Errorf("%s via %s: script %q, here %q", name, rpc[:4], out, mine)
			}
		}
		srv.Close()
	}
	// A failing server, a refused scheme, a plan outside the alphabet.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	for _, c := range [][2]string{{srv.URL, "v17"}, {"ftp://x", "v17"}, {srv.URL, "bad name"}} {
		out, _ := exec.Command("bash", "-c", fn+"\napplied_height_via_rpc \"$1\" \"$2\"\n", "bash", c[0], c[1]).Output()
		if mine := appliedHeight(c[0], c[1]); mine != string(out) {
			t.Errorf("%v: script %q, here %q", c, out, mine)
		}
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
