package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

func TestSignedCopies(t *testing.T) {
	if err := generate("../../../../../..", false, workmodel.Entries()); err != nil {
		t.Fatal(err)
	}
}

func TestCloudModelNames(t *testing.T) {
	const root = "../../../../../../"
	script, err := exec.Command("awk", "-f", root+"docker/cloud-model-init.awk", root+"deploy/mainnet-miner/docker-compose.yml").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range workmodel.Entries() {
		if !strings.Contains(string(script), e.ID+"|"+e.Name+"\n") {
			t.Errorf("cloud initializer has no display name for %s", e.ID)
		}
	}
}

// A sixth pin must travel with the initializer without becoming a genesis
// record. The chain checks the genesis rows against its original decisions.
func TestGenerateSuccessor(t *testing.T) {
	const root = "../../../../../../"
	dir := t.TempDir()
	const compose = "deploy/mainnet-miner/docker-compose.yml"
	const policy = "deploy/mainnet-miner/hardware-policy.sh"
	const hive = "deploy/hiveos/dendra/h-run.sh"
	const search = "chain/cmd/dendra-miner/search_models.json"
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, name := range []string{compose, policy, hive, search, "deploy/hw_probe.sh", "deploy/mainnet-miner/install.sh", "docker/cloud-model-init.awk"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(read(root+name)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entries := workmodel.Entries()
	next := workmodel.Lookup("text-12gb")
	next.ID, next.Name, next.Tag, next.Tier = "llama-12b", "Llama 12B", "llama:12b", 0
	next.Manifest = []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	next.SHA, next.Index = next.Manifest[0], strings.Repeat("c", 64)
	if err := generate(dir, true, append(entries, next)); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{policy, hive, search, compose} {
		if !strings.Contains(read(filepath.Join(dir, file)), next.ID) {
			t.Errorf("missing from %s", file)
		}
	}
	genesis := func(text string) string {
		_, tail, _ := strings.Cut(text, "DENDRA_MODEL_PINS: |")
		block, _, _ := strings.Cut(tail, "\n      #")
		return block
	}
	if genesis(read(root+compose)) != genesis(read(filepath.Join(dir, compose))) {
		t.Error("a successor changed the genesis pins")
	}
	cmd := exec.Command("bash", "-c", `source <(sed -n '/^model_tag(){/,/^}/p' deploy/mainnet-miner/install.sh)
model_tag "$1" < deploy/mainnet-miner/docker-compose.yml`, "_", next.ID)
	cmd.Dir = dir
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != next.Tag {
		t.Errorf("installer tag %q: %v", out, err)
	}
	cmd = exec.Command("awk", "-f", "docker/cloud-model-init.awk", compose)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), next.ID+" "+next.Tag+" "+next.SHA) || !strings.Contains(string(out), next.Tag+" "+next.Index) {
		t.Fatal("the pod did not receive the successor pins", err)
	}
}
