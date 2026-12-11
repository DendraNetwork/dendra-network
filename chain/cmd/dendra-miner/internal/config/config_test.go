package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

func refusal(t *testing.T, text, key string) {
	t.Helper()
	_, err := Parse("dendra-miner.conf", []byte(text))
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("accepted %q (%v)", text, err)
	}
	if e.Key != key {
		t.Fatalf("refusal of %q names %q, want %q: %v", text, e.Key, key, err)
	}
}

func TestSettingsRefuseUnknownKey(t *testing.T) {
	refusal(t, "network=testnet\nOLLAMA_MODEL=x\n", "OLLAMA_MODEL")
	refusal(t, "netwrok=testnet\n", "netwrok")
}

func TestSettingsRefuseRepeatedKey(t *testing.T) {
	refusal(t, "network=testnet\n# again\nnetwork=mainnet\n", "network")
}

func TestSettingsRefuseMalformed(t *testing.T) {
	for _, c := range []struct{ text, key string }{
		{"network testnet\n", ""},
		{"=x\n", ""},
		{"network=Test Net\n", "network"},
		{"engine=ollama:11434\n", "engine"},
		{"engine=http://user:pw@ollama:11434\n", "engine"},
		{"node=ftp://node:26657\n", "node"},
		{"models=a,,b\n", "models"},
		{"models=a,a\n", "models"},
		{"judge=yes\n", "judge"},
		{"owner=cosmos1abc\n", "owner"},
		{"stake_max=-1\n", "stake_max"},
		{"stake_max=1e6\n", "stake_max"},
		{"stake_max=007\n", "stake_max"},
		{"stake_max=\n", "stake_max"},
		{"slot=64\n", "slot"},
		{"slot=x\n", "slot"},
		{"alert_url=mailto:x@example.org\n", "alert_url"},
		{"app_listen=8095\n", "app_listen"},
		{"engine=http://same:11434\njudge_engine=http://same:11434\n", "judge_engine"},
	} {
		refusal(t, c.text, c.key)
	}
}

func TestSettingsDefaultsAndSources(t *testing.T) {
	s, err := Parse("dendra-miner.conf", []byte("# comment\n\nnetwork = testnet\r\nmodels=m1, m2\njudge=off\nstake_max=5000000\nslot=3\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Network != "testnet" || s.Engine != Defaults["engine"] || s.JudgeEngine != Defaults["judge_engine"] ||
		strings.Join(s.Models, "|") != "m1|m2" || s.Judge != "off" || s.StakeMax != 5000000 || s.Slot != 3 ||
		s.AppListen != "127.0.0.1:8095" || s.Owner != "" {
		t.Fatalf("%+v", s)
	}
	seen := map[string]string{}
	for _, e := range s.Effective() {
		seen[e.Key] = e.Source
	}
	if len(seen) != len(Defaults) || seen["network"] != "file" || seen["engine"] != "default" || seen["models"] != "file" {
		t.Fatal(seen)
	}
	empty, err := Parse("x", nil)
	if err != nil || empty.Network != "mainnet" || empty.Models != nil || empty.StakeMax != 0 {
		t.Fatal(empty, err)
	}
}

func TestSettingsFileAbsentRefused(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.conf")); err == nil {
		t.Fatal("absent settings file read as defaults")
	}
}

func TestNetworkFile(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "testnet.conf"), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "testnet")
	}
	write("chain_id=dendra-testnet\nnode=tcp://127.0.0.1:26657\nrelay=https://relay.example/\n")
	n, err := LoadNetwork(dir, "testnet")
	if err != nil || n.ChainID != "dendra-testnet" || n.Relay != "https://relay.example" || n.Node != "tcp://127.0.0.1:26657" {
		t.Fatal(n, err)
	}
	for _, bad := range []string{
		"node=tcp://127.0.0.1:26657\nrelay=https://relay.example\n",
		"chain_id=dendra/relay-write/v1\nnode=tcp://127.0.0.1:26657\nrelay=https://relay.example\n",
		"chain_id=dendra-testnet\nnode=tcp://127.0.0.1:26657\n",
		"chain_id=dendra-testnet\nnode=tcp://127.0.0.1:26657\nrelay=https://relay.example\nchain_id=other\n",
		"chain_id=dendra-testnet\nnode=tcp://127.0.0.1:26657\nrelay=https://relay.example\nfaucet=http://x\n",
	} {
		write(bad)
		if _, err := LoadNetwork(dir, "testnet"); err == nil {
			t.Fatalf("accepted network file %q", bad)
		}
	}
	if _, err := LoadNetwork(dir, "../testnet"); err == nil {
		t.Fatal("accepted a path as network name")
	}
}

func TestCPUJudgeIgnoresWorkModel(t *testing.T) {
	t.Setenv("DENDRA_CPU_JUDGE", "1")
	const settings = "judge=on\nengine=http://ollama-cpu:11434\njudge_engine=http://ollama-cpu:11434\nmodels=text-48gb\n"
	s, err := Parse("miner.conf", []byte("network=mainnet\n"+settings))
	if err != nil || !s.CPUJudgeOnly() {
		t.Fatalf("installed CPU judge: %v %v", s, err)
	}
	refusal(t, "network=testnet\n"+settings, "judge_engine")
}
