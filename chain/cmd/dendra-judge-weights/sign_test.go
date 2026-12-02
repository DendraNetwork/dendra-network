package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The key file: read only when it is the owner's alone, 32 bytes of hexadecimal, outside the node's home.
func TestReadKey(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "node")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	k, addr := testKey(t)
	good := hex.EncodeToString(k.Key) + "\n"
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := write("signer.key", good, 0o600)
	got, err := readKey(ok, home)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := addressOf(got); a != addr {
		t.Fatalf("read the key of %s, want %s", a, addr)
	}
	inside := filepath.Join(home, "signer.key")
	if err := os.WriteFile(inside, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	homeLink := filepath.Join(dir, "home-link")
	if err := os.Symlink(home, homeLink); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(inside, homeLink); err == nil || !strings.Contains(err.Error(), "inside a data directory") {
		t.Fatalf("a home forbidden through a link: %v", err)
	}
	if _, err := readKey(ok, "/"); err == nil || !strings.Contains(err.Error(), "inside a data directory") {
		t.Fatalf("--forbid / refused nothing: %v", err)
	}
	if _, err := readKey(ok, home, filepath.Join(dir, "no-such-dir")); err != nil {
		t.Fatalf("a forbidden directory that does not exist: %v", err)
	}
	for _, c := range []struct {
		name, path, want string
	}{
		{"no path", "", "no key path"},
		{"readable by the group", write("group.key", good, 0o640), "readable by others"},
		{"readable by all", write("all.key", good, 0o604), "readable by others"},
		{"inside the node's home", inside, "inside a data directory"},
		{"a link into the node's home", link, "inside a data directory"},
		{"a directory", home, "inside a data directory"},
		{"absent", filepath.Join(dir, "none.key"), "cannot be read"},
		{"31 bytes", write("short.key", good[:62]+"\n", 0o600), "not 32 bytes"},
		{"not hexadecimal", write("text.key", strings.Repeat("zz", 32), 0o600), "not 32 bytes"},
	} {
		if _, err := readKey(c.path, home); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestKeyPath(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == keyEnv {
				return v
			}
			return ""
		}
	}
	if got := keyPath("/a", env("/b")); got != "/a" {
		t.Fatalf("the option lost to the environment: %q", got)
	}
	if got := keyPath("", env("/b")); got != "/b" {
		t.Fatalf("the environment unread: %q", got)
	}
	if got := keyPath("", env("")); got != "" {
		t.Fatalf("a key path from nowhere: %q", got)
	}
}

// The key signs only with --chain-id: never for whatever chain the node names.
func TestNewService_SigningNeedsTheChainID(t *testing.T) {
	k, _ := testKey(t)
	p := filepath.Join(t.TempDir(), "signer.key")
	if err := os.WriteFile(p, []byte(hex.EncodeToString(k.Key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := options{key: p, margin: 60, poll: time.Second, gasPrice: "0.0025", maxFee: 50_000}
	if _, err := newService(reader{}, o, nil, false); err == nil || !strings.Contains(err.Error(), "--chain-id") {
		t.Fatalf("signing without --chain-id: %v", err)
	}
	if _, err := newService(reader{}, o, nil, true); err != nil {
		t.Fatalf("plan without --chain-id: %v", err)
	}
	o.chainID = "dendra-bench-1"
	if _, err := newService(reader{}, o, nil, false); err != nil {
		t.Fatal(err)
	}
}
