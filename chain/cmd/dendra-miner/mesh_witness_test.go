package main

import (
	"crypto/tls"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

func TestWitnessRequestReadDeadline(t *testing.T) {
	server := witnessServer("", nil, tls.Certificate{})
	if server.ReadTimeout <= 0 || server.ReadTimeout > 2*time.Second {
		t.Fatalf("request read deadline %v exceeds the two-second budget", server.ReadTimeout)
	}
}

func TestWitnessIdentityIsCreatedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node_key.json")
	if rc := meshWitnessCLI([]string{"--identity", path, "--database", filepath.Join(t.TempDir(), "db")}); rc != exitRefused {
		t.Fatalf("a witness started without its identity: %d", rc)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("an ordinary start created an identity")
	}
	var keys []string
	for range 2 {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout := os.Stdout
		os.Stdout = w
		rc := meshWitnessCLI([]string{"--identity", path, "--new-identity"})
		os.Stdout = stdout
		w.Close()
		data, err := io.ReadAll(r)
		if err != nil || rc != exitStopped {
			t.Fatalf("exit %d, %v", rc, err)
		}
		out := string(data)
		if !regexp.MustCompile("^[0-9a-f]{64}\n$").MatchString(out) {
			t.Fatalf("read %q, want one public key", out)
		}
		keys = append(keys, out)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 || keys[0] != keys[1] {
		t.Fatalf("identity %v %v, keys %q", info, err, keys)
	}
}
