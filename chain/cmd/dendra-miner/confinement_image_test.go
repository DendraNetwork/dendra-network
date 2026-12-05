package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

const fixtureToken = "disposable-relay-confinement-marker"

func TestMain(m *testing.M) {
	// The two aliases exist only in the fixture's private tmpfs. The chain
	// runner deliberately strips the test environment along with other values.
	if (os.Args[0] == "nvidia-smi" && os.Getenv("DENDRA_CONFINEMENT_FIXTURE") == "1") || os.Args[0] == "/tmp/dendrad" {
		name := filepath.Base(os.Args[0])
		grandchild := len(os.Args) == 2 && os.Args[1] == "grandchild"
		for _, v := range append(os.Environ(), os.Args...) {
			if strings.Contains(v, fixtureToken) || strings.HasPrefix(v, "DENDRA_RELAY_TOKEN=") {
				os.Exit(1)
			}
		}
		if grandchild {
			name += "-grandchild"
		}
		if err := os.WriteFile("/tmp/"+name+".uid", []byte(fmt.Sprint(os.Geteuid())), 0600); err != nil {
			os.Exit(1)
		}
		if !grandchild {
			if exec.Command(os.Args[0], "grandchild").Run() != nil {
				os.Exit(1)
			}
			if name == "dendrad" {
				fmt.Println(`{"miner":{"enc_pubkey":"fixture"}}`)
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestMinerConfinementImage(t *testing.T) {
	if os.Getenv("DENDRA_CONFINEMENT_FIXTURE") != "1" {
		t.Skip("requires the isolated miner image fixture")
	}
	if os.Geteuid() != 65532 {
		t.Fatal("the kit is not running as UID 65532")
	}
	const miner = "/usr/local/bin/dendra-miner"
	const tokenFile = "/run/dendra-secrets/relay-token"
	write := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(config.NetworkDir, 0755); err != nil {
		t.Fatal(err)
	}
	var authenticated, other, foreignRequests atomic.Int32
	trusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/relay/pub/dm1fixture" {
			w.WriteHeader(404)
			return
		}
		if r.URL.Path != "/relay/list" || r.Header.Get("X-Dendra-Token") != fixtureToken {
			w.WriteHeader(401)
			return
		}
		authenticated.Add(1)
		fmt.Fprint(w, `{"req":[]}`)
	}))
	defer trusted.Close()
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignRequests.Add(1)
		if r.Header.Get("X-Dendra-Token") != "" {
			other.Add(1)
		}
		w.WriteHeader(403)
	}))
	defer foreign.Close()
	write(tokenFile, fixtureToken+"\n", 0400)
	conf := filepath.Join(config.NetworkDir, "fixture.conf")
	write(conf, "chain_id=dendra-fixture\nnode="+trusted.URL+"\nrelay="+trusted.URL+"/relay\n", 0644)
	netsigtest.Sign(t, config.NetworkDir, "fixture")
	write(config.DefaultPath, "network=fixture\nmodels=m\n", 0644)
	selftest := func(extra ...string) ([]byte, error) {
		cmd := exec.Command(miner, "selftest", "--only", "C5", "--json")
		cmd.Env = append(os.Environ(), extra...)
		return cmd.CombinedOutput()
	}
	t.Run("mounted-token", func(t *testing.T) {
		out, err := selftest()
		if err != nil || authenticated.Load() != 1 {
			t.Fatalf("signed relay authentication failed: %v", err)
		}
		if strings.Contains(string(out), fixtureToken) {
			t.Fatal("token in self-test output")
		}
	})
	t.Run("other-relay", func(t *testing.T) {
		_, err := selftest("DENDRA_RELAY=" + foreign.URL)
		if err == nil || foreignRequests.Load() != 1 || other.Load() != 0 {
			t.Fatal("another relay received the token")
		}
	})
	t.Run("descendants", func(t *testing.T) {
		path, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, alias := range []string{"nvidia-smi", "dendrad"} {
			if err := os.Symlink(path, "/tmp/"+alias); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(miner, "probe", "--hw", "--once", "--out", "/tmp")
		cmd.Env = append(os.Environ(), "PATH=/tmp:/usr/local/bin")
		if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), fixtureToken) {
			t.Fatalf("hardware probe failed: %v", err)
		}
		// C5 authenticates while C6 starts the chain reader in this same miner.
		before := authenticated.Load()
		cmd = exec.Command(miner, "selftest", "--only", "C5,C6", "--id", "dm1fixture", "--json")
		cmd.Env = append(os.Environ(), "PATH=/tmp:/usr/local/bin")
		if out, err := cmd.CombinedOutput(); err != nil || authenticated.Load() != before+1 || strings.Contains(string(out), fixtureToken) {
			t.Fatalf("authenticated self-test with chain reader failed: %v", err)
		}
		for _, name := range []string{"nvidia-smi", "nvidia-smi-grandchild", "dendrad", "dendrad-grandchild"} {
			b, err := os.ReadFile("/tmp/" + name + ".uid")
			if err != nil || string(b) != "65532" {
				t.Fatalf("%s did not attest a clean environment under UID 65532", name)
			}
		}
	})
	t.Run("legacy-environment", func(t *testing.T) {
		out, err := selftest("DENDRA_RELAY_TOKEN=" + fixtureToken)
		if err == nil || !strings.Contains(string(out), "DENDRA_RELAY_TOKEN") || strings.Contains(string(out), fixtureToken) {
			t.Fatal("legacy plaintext credential was not explicitly refused")
		}
	})
	t.Run("token-source", func(t *testing.T) {
		original := tokenFile + ".original"
		if err := os.Rename(tokenFile, original); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Rename(original, tokenFile); err != nil {
				t.Error(err)
			}
		}()
		before := authenticated.Load()
		out, err := selftest("DENDRA_RELAY_TOKEN_FILE=" + original)
		if err == nil || !strings.Contains(string(out), "401") || authenticated.Load() != before {
			t.Fatal("an environment path supplied the missing token")
		}
		if err := os.Symlink(original, tokenFile); err != nil {
			t.Fatal(err)
		}
		out, err = selftest()
		if err == nil || !strings.Contains(string(out), "private regular file") || authenticated.Load() != before {
			t.Fatal("a symlink supplied the token")
		}
		if err := os.Remove(tokenFile); err != nil {
			t.Fatal(err)
		}
		write(tokenFile, fixtureToken, 0644)
		if err := os.Chmod(tokenFile, 0644); err != nil {
			t.Fatal(err)
		}
		out, err = selftest()
		if err == nil || !strings.Contains(string(out), "private regular file") || authenticated.Load() != before {
			t.Fatal("a shared file supplied the token")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err = exec.CommandContext(ctx, miner, "run", "--id", "dm1fixture", "--keydir", "/tmp/run-keys").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "private regular file") || strings.Contains(string(out), fixtureToken) {
			t.Fatal("the daemon did not refuse the shared token file at startup")
		}
	})
	t.Run("changed-declaration", func(t *testing.T) {
		before := foreignRequests.Load()
		write(conf, "chain_id=dendra-fixture\nnode="+trusted.URL+"\nrelay="+foreign.URL+"\n", 0644)
		out, err := selftest()
		if err == nil || !strings.Contains(string(out), "signature") || foreignRequests.Load() != before {
			t.Fatal("changed declaration was not refused at signature verification")
		}
	})
}
