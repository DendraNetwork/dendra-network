package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestKitCardSlots(t *testing.T) {
	tr := newInstallerTree(t, validDeclaration("dendra-9"))
	const cards = `#!/bin/sh
case "$1" in
-L)
	echo 'GPU 0: One (UUID: GPU-b)'
	echo 'GPU 1: Two (UUID: GPU-a)'
	echo 'GPU 2: Three (UUID: GPU-c)'
	echo 'GPU 3: Four (UUID: GPU-d)'
	echo 'GPU 4: Five (UUID: GPU-e)'
	;;
--query-gpu=uuid,memory.total)
	printf '%s\n' 'GPU-c, 24000' 'GPU-b, 12000' 'GPU-a, 12000' 'GPU-d, 4096' 'GPU-e, N/A'
	;;
--query-gpu=uuid,memory.total,memory.free)
	case "$2" in
		--id=GPU-c) echo 'GPU-c, 24000, 6976' ;;
		--id=GPU-a) echo 'GPU-a, 12000, 6977' ;;
		--id=GPU-b) echo 'GPU-b, 12000, 11000' ;;
	esac
	;;
esac
`
	if err := os.WriteFile(filepath.Join(tr.bin, "nvidia-smi"), []byte(cards), 0755); err != nil {
		t.Fatal(err)
	}
	// Run both installer stages against the same inventory. Only the disk check is unconditional.
	const plan = `
source "$KITDIR/hardware-policy.sh"
source "$KITDIR/card-slots.sh"
say() {
	echo "$@" >&2
}
refuse() {
	exit 2
}
card_refusal() {
	exit 2
}
check_mainnet_disk() {
	true
}
declare -A SLOT_MODELS SLOT_VRAM
NETWORK=mainnet NO_GPU=0 GPU_N=5 OWNER_SIGNS=0 JUDGE=off NODE_MODE=off
ROOT_DIR=$HOME ROOT_ENV=$HOME/.env RAM_MB=64000 moving_shared=0 card_visit=0 discover_cards=all
cards_agreed=$(recorded_card_agreement "$ROOT_ENV")
select_card_slots "$1" "$2" ""
if [ "$3" = fit ]
then
	fit_card_slots "$1"
fi
echo "$SLOT_CARDS"
`
	for _, tc := range []struct {
		saved, request, agreement, stage, want string
		code                                   int
	}{
		{"", "all", "all", "", "GPU-c,GPU-a,GPU-b", 0},
		{"", "all", "all", "fit", "GPU-a,GPU-b", 0},
		{"GPU-b", "all", "", "", "GPU-b", 0},
		{"GPU-b", "all", "all", "", "GPU-b,GPU-c,GPU-a", 0},
		{"GPU-b", "0,1", "", "", "GPU-b,GPU-a", 0},
		{"GPU-b", "1", "", "", "", 2},
		{"", "0,0", "", "", "", 2},
		{"", "4", "", "", "", 2},
	} {
		dir := t.TempDir()
		agreement := tc.agreement
		if tc.saved != "" {
			agreement = ""
			settings := "DENDRA_SLOT_CARDS=" + tc.saved + "\nDENDRA_CARDS_AGREED=" + tc.agreement + "\n"
			if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(settings), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), "bash", "-ec", plan, "plan", tc.saved, tc.request, tc.stage)
		cmd.Env = []string{
			"KITDIR=" + filepath.Join(tr.root, "deploy", "mainnet-miner"), "DENDRA_MEMINFO=" + tr.meminfo,
			"HOME=" + dir, "PATH=" + tr.bin + ":/usr/bin:/bin", "CALLS=" + tr.calls, "DENDRA_CARDS_AGREED=" + agreement,
		}
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || strings.TrimSpace(string(out)) != tc.want {
			t.Errorf("%+v gave %q (%v)", tc, out, err)
		}
	}
}

func TestKitSeedPorts(t *testing.T) {
	first := strings.Repeat("a", 40) + "@peer.example:26656"
	for _, tc := range []struct {
		port  string
		valid bool
	}{
		{"1023", false}, {"1024", true}, {"65535", true}, {"65536", false},
	} {
		second := strings.Repeat("b", 40) + "@[2001:db8::2]:" + tc.port
		got, err := seedList(first + ", " + second)
		if (err == nil) != tc.valid || tc.valid && (len(got) != 2 || got[0] != first || got[1] != second) {
			t.Errorf("second peer %s gave %v (%v)", second, got, err)
		}
	}
}

func TestKitInstallerPorts(t *testing.T) {
	script := filepath.Join(installerRoot(t), "deploy", "install.sh")
	// Stop at the next setting if the installer accepts the port. No host setup is needed.
	const stop = "DENDRA_WINDOWS_PORT_FORWARD"
	for _, key := range []string{"DENDRA_P2P_PORT", "DENDRA_WAN_PORT", "DENDRA_EXTERNAL_ADDRESS"} {
		for _, tc := range []struct {
			port  string
			valid bool
		}{
			{"1023", false}, {"1024", true}, {"65535", true}, {"65536", false},
		} {
			value := tc.port
			if key == "DENDRA_EXTERNAL_ADDRESS" {
				value = "[2001:db8::1]:" + value
			}
			args := []string{script, "--network", "mainnet", "--miner", "--owner", installerValidOwner}
			cmd := exec.CommandContext(t.Context(), "bash", args...)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=/usr/bin:/bin", key + "=" + value, stop + "=boundary"}
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || strings.Contains(string(out), stop) != tc.valid {
				t.Errorf("%s=%s gave %v and %s", key, value, err, out)
			}
		}
	}
}
