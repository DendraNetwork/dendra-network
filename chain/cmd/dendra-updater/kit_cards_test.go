package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestKitInterruptedUpdate(t *testing.T) {
	w := kitHost(t, "keep-running.sh")
	if err := os.Mkdir(filepath.Join(w.dir, "app"), 0700); err != nil {
		t.Fatal(err)
	}
	w.write("app/stopped-2", "")
	w.write("docker", `#!/bin/sh
case "$1 $2" in
	"ps -a") cat containers ;;
	"ps -q") exit 0 ;;
	"start "*) echo "$2" >> started ;;
	*) exit 9 ;;
esac
`)
	w.write("containers", `aaaaaaaaaaaa dendra-miner-mainnet miner created
bbbbbbbbbbbb dendra-miner-mainnet-g1 miner exited
cccccccccccc dendra-miner-mainnet-g2 miner created
dddddddddddd dendra-miner-mainnet-g3 miner exited
eeeeeeeeeeee dendra-miner-mainnet node-net created
ffffffffffff other-project miner created
`)
	script := filepath.Join(w.repo, "deploy", "mainnet-miner", "keep-running.sh")
	cmd := exec.CommandContext(t.Context(), "bash", "-ec", `
source "$1"
say() {
	echo "$@"
}
start_left_containers "$REPO/deploy/mainnet-miner" "0 1"
`, "recovery", script)
	cmd.Dir = w.dir
	cmd.Env = append(os.Environ(), "ROOT_DIR="+w.dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("recovery failed (%v)\n%s", err, out)
	}
	if got := w.read("started"); got != "eeeeeeeeeeee\naaaaaaaaaaaa\nbbbbbbbbbbbb\n" {
		t.Errorf("started %q, want the network holder followed by slots zero and one", got)
	}
}

func TestKitEngineMemory(t *testing.T) {
	w := kitHost(t, "hardware-policy.sh")
	w.write("docker", `#!/bin/sh
case "$1" in
	ps) echo aaaaaaaaaaaa ;;
	top) printf 'PID\n12\n34\n' ;;
	*) exit 9 ;;
esac
`)
	w.write("nvidia-smi", `#!/bin/sh
case "$1" in
	--query-compute-apps=*) cat apps ;;
	--query-gpu=*) echo 'GPU-aa, 16000, 6000' ;;
	*) exit 9 ;;
esac
`)
	if err := os.Chmod(filepath.Join(w.dir, "nvidia-smi"), 0700); err != nil {
		t.Fatal(err)
	}
	const read = `
source "$1"
kit_local_engine() {
	true
}
kit_available_memory "$REPO" dendra-miner-mainnet GPU-aa "$2"
`
	const apps = "GPU-aa, 12, 1000\nGPU-aa, 34, 2500\nGPU-aa, 56, 4000\nGPU-bb, 12, 2000\n"
	for _, tc := range []struct {
		processes, mode, want string
		code                  int
	}{
		{apps, "", "GPU-aa 16000 9500\n", 0},
		{apps, "paused", "GPU-aa 16000 9500\n", 0},
		{"", "", "GPU-aa 16000 ?\n", 0},
		{"", "paused", "GPU-aa 16000 6000\n", 0},
		{"unreadable\n", "", "", 1},
		{"unreadable\n", "paused", "GPU-aa 16000 6000\n", 0},
	} {
		w.write("apps", tc.processes)
		policy := filepath.Join(w.repo, "deploy", "mainnet-miner", "hardware-policy.sh")
		cmd := exec.CommandContext(t.Context(), "bash", "-ec", read, "read", policy, tc.mode)
		cmd.Dir = w.dir
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || string(out) != tc.want {
			t.Errorf("%+v gave %q (%v)", tc, out, err)
		}
	}
}
