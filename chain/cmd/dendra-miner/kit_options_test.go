package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestKitPeerAddress(t *testing.T) {
	for _, tc := range []struct {
		address string
		want    int
	}{
		{"peer.example:1023", exitRefused},
		{"peer.example:1024", exitStopped},
		{"[2606:4700:4700::1111]:65535", exitStopped},
		{"[2606:4700:4700::1111]:65536", exitRefused},
	} {
		code, msg := captureMinerCommand(t, verbs["peer-address"], []string{tc.address})
		if code != tc.want {
			t.Errorf("%s gave exit %d, want %d (%s)", tc.address, code, tc.want, msg)
		}
	}
}

func TestKitPrivateArguments(t *testing.T) {
	root := composeRepoRoot(t)
	for _, name := range []string{"install.sh", "mainnet-miner/install.sh", "mainnet-miner/kit_update.sh"} {
		script := filepath.Join(root, "deploy", name)
		for _, arg := range []string{"--walet=private-value", "private-value", "--walet\x1b[31m"} {
			cmd := exec.CommandContext(t.Context(), "bash", script, arg)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 {
				t.Fatalf("%s gave %v, want refusal for %q\n%s", name, err, arg, out)
			}
			msg := string(out)
			if msg == "" || strings.Contains(msg, "private-value") || strings.Contains(msg, "\x1b") {
				t.Errorf("%s gave an empty or unsafe diagnostic %q", name, msg)
			}
			if strings.HasPrefix(arg, "--") && !strings.Contains(msg, "--walet") {
				t.Errorf("%s did not identify the misspelled flag in %q", name, msg)
			}
		}
	}
}
