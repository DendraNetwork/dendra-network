package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const repairSettings = `DENDRA_NETWORK=mainnet
DENDRA_GPU=on
DENDRA_MODEL_ID=text-8gb
DENDRA_APP_RELEASE=v1.0.0
DENDRA_INSTALL_ARGS=--network mainnet --judge off
DENDRA_RELEASE_SIGNERS_SHA256=e80b71cd14d3cbd65f4173abcbfcf01a545dbca32a72d575108b553a648cc96f
`

func kitRepairHost(t *testing.T) *controlFixture {
	t.Helper()
	w := kitHost(t, "kit_update.sh", "keep-running.sh", "update-schedule.sh", "hardware-policy.sh", "card-slots.sh")
	writeTree(t, w.repo, "1", "fixture\n")
	// The installer fails after replacing both files. The updater must restore the latest operator choices.
	const install = `echo attempt >> "$WORLD/attempts"
echo incomplete > "$WORLD/dendra-miner.conf"
echo incomplete > "$WORLD/.env"
exit 1
`
	path := filepath.Join(w.repo, "deploy/mainnet-miner/install.sh")
	if err := os.WriteFile(path, []byte(install), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-qm", "fixture"}, {"tag", "v1.0.0"}} {
		mustRun(t, w.repo, "git", args...)
	}
	w.write("docker", `#!/bin/sh
case "$*" in
	"ps -aq "*) cat "$WORLD/id" ;;
	"ps "*"service=miner"*) echo 'aaaaaaaaaaaa dendra-miner-mainnet' ;;
	"ps "*) exit 0 ;;
	"inspect "*) printf 'sha256:'
		cat "$WORLD/id" ;;
	"run "*" probe --daily-budget "*) echo text-12gb ;;
	*) exit 9 ;;
esac
`)
	w.write("id", strings.Repeat("a", 64)+"\n")
	w.write("nvidia-smi", `#!/bin/sh
case "$1" in
	-L) echo 'GPU 0: One (UUID: GPU-aa)' ;;
	--query-gpu=uuid,memory.total) echo 'GPU-aa, 16000' ;;
	--query-gpu=uuid,memory.total,memory.free) echo 'GPU-aa, 16000, 15000' ;;
esac
`)
	if err := os.Chmod(filepath.Join(w.dir, "nvidia-smi"), 0700); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestKitReplayOptions(t *testing.T) {
	w := kitRepairHost(t)
	const conf = "models=text-8gb\nwallet=kept\n"
	w.write("dendra-miner.conf", conf)
	for _, arg := range []string{"--accept-new-signers", "--wallet new", "--image local", "--model"} {
		env := strings.Replace(repairSettings, "--judge off", "--judge off "+arg, 1)
		w.write(".env", env)
		w.kitCommand(2, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--check-cards")
		if w.read("attempts") != "" || w.read(".env") != env || w.read("dendra-miner.conf") != conf {
			t.Fatalf("replayed unsafe installation option %q", arg)
		}
	}
	w.write(".env", strings.Replace(repairSettings, "SHA256=e8", "SHA256=00", 1))
	w.kitCommand(2, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--check-cards")
	if w.read("attempts") != "" {
		t.Fatal("repair used a different signers file")
	}
	w.write(".env", repairSettings)
	w.kitCommand(1, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--check-cards")
	if w.read("attempts") != "attempt\n" {
		t.Fatal("valid settings never reached the installer")
	}
}

func TestKitRepairRetry(t *testing.T) {
	w := kitRepairHost(t)
	for i, owner := range []string{"first", "second"} {
		conf := "models=text-8gb\nwallet=" + owner + "\n"
		env := repairSettings + "DENDRA_MINER_ALERT_URL=https://" + owner + ".invalid\n"
		w.write(".env", env)
		w.write("dendra-miner.conf", conf)
		w.kitCommand(1, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--check-cards")
		if w.read("attempts") != strings.Repeat("attempt\n", i+1) {
			t.Fatal("repair did not reach the installer")
		}
		if w.read("dendra-miner.conf") != conf || w.read(".env") != env || w.read(".model-repair.pending/0-.env") != env {
			t.Errorf("repair did not preserve the settings of %s", owner)
		}
	}
}
