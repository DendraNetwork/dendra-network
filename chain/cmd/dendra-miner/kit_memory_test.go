package main

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestKitMemoryWorker(t *testing.T) {
	bin := t.TempDir()
	driver := filepath.Join(bin, "libcuda.so.1")
	build := exec.CommandContext(t.Context(), "cc", "-shared", "-fPIC", "-o", driver, "testdata/kit_cuda.c")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the test driver failed (%v)\n%s", err, out)
	}
	script := filepath.Join(composeRepoRoot(t), "deploy", "mainnet-miner", "memtest.py")
	const card = "GPU-00000000-0000-0000-0000-000000000001"
	for _, tc := range []struct {
		id, option, state, reason string
		fault                     string
		bytes                     int
	}{
		{card, "", "passed", "", "", 12582912},
		{card, "", "failed", "", "BAD_CELL", 8388608},
		{card, "", "failed", "", "ALIAS", 8388608},
		{card, "--serving", "not_read", "budget", "", 0},
		{"GPU-00000000-0000-0000-0000-000000000002", "", "not_read", "wrong_card", "", 0},
	} {
		cmd := exec.CommandContext(t.Context(), "python3", "-IB", script, tc.id)
		cmd.Env = []string{"LD_LIBRARY_PATH=" + bin}
		if tc.option != "" {
			cmd.Args = append(cmd.Args, tc.option)
		}
		if tc.fault != "" {
			cmd.Env = append(cmd.Env, tc.fault+"=1")
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("worker failed (%v)\n%s", err, out)
		}
		var result struct {
			State, Reason string
			Bytes         int `json:"bytes_tested"`
		}
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("invalid worker report %q (%v)", out, err)
		}
		if result.State != tc.state || result.Reason != tc.reason || result.Bytes != tc.bytes {
			t.Errorf("%+v gave %s", tc, out)
		}
	}
}
