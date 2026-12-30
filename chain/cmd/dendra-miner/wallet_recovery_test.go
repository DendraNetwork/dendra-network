package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wallet"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

func recoveryTree(t *testing.T, mode string) (*signTree, string) {
	t.Helper()
	s := newSignTree(t)
	machine, _ := wallet.Address(strings.Fields(cliMachineWords))
	payout, _ := wallet.Address(strings.Fields(cliOtherWords))
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	creator, operator, owner := s.owner, machine, s.owner
	status := "dendra-9"
	switch mode {
	case "machine":
		creator, owner = machine, ""
	case "operator":
		operator = payout
	case "another owner":
		// The registry and the saved ID agree on the creator. The settings name a different wallet.
		owner = payout
	case "wrong chain":
		status = "dendra-8"
	case "no status":
		status = ""
	}
	mid, _ := identity.MinerID(creator)
	network := "network=mainnet\n"
	if mode == "old kit" {
		network = "network=testnet\n"
	}
	if mode == "no network" {
		network = ""
	}
	write(s.conf, network+"wallet="+payout+"\nowner="+owner+"\nstake_max=10000000\nauto_stake=off\njudge=off\n")
	write(filepath.Join(s.nets, "mainnet.conf"), "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\nmin_gas_price=0.0025udndr\n")
	netsigtest.Sign(t, s.nets, "mainnet")
	if mode == "identity" {
		mid, _ = identity.MinerID(payout)
	}
	write(filepath.Join(s.keydir, identity.ResolvedIdentityName), mid)
	if mode == "creator" {
		creator = payout
	}
	payee := payout
	if mode == "payout" {
		payee = machine
	}
	if mode != "absent" {
		recordID := mid
		if mode == "wrong record" {
			recordID, _ = identity.MinerID(machine)
		}
		record := fmt.Sprintf(`{"miner":{"miner_id":%q,"creator":%q,"operator":%q,"payout_address":%q}}`, recordID, creator, operator, payee)
		if mode == "unread" {
			record = "?"
		}
		write(filepath.Join(s.fakeDir, "dendrad"), fmt.Sprintf(`#!/bin/sh
case "$*" in
 status*) echo '{"node_info":{"network":"%s"}}' ;;
 "query jobs get-miner "*"-- %s") echo '%s' ;;
 *) exit 1 ;;
esac
`, status, mid, record))
	}
	t.Setenv("DENDRA_KEYRING_DIR", s.keyring)
	return s, payout
}

func TestRecoveryChecksCreatorAndFreshPlan(t *testing.T) {
	for _, mode := range []string{"machine", "absent", "unread", "operator", "identity", "creator", "another owner", "payout", "wrong chain", "wrong record", "no status", "no network", "old kit", "wallet"} {
		t.Run(mode, func(t *testing.T) {
			s, payout := recoveryTree(t, mode)
			for _, loss := range []string{"machine", "passphrase"} {
				var out bytes.Buffer
				rc := walletRecoverCLI([]string{"--case", loss, "--config", s.conf, "--networks", s.nets, "--keydir", s.keydir}, os.Getenv, &out)
				if mode != "wallet" {
					want := "unknown"
					if mode == "old kit" {
						want = "The signed network file could not be verified."
					}
					if mode == "machine" {
						want = "machine's key created"
					}
					checkBackup(t, rc, out.String(), want)
					continue
				}
				if rc != 0 || strings.Contains(out.String(), "volume rm") || !strings.Contains(out.String(), "wallet sign") {
					t.Fatal(out.String())
				}
				_, plan, ok := strings.Cut(out.String(), "deploy/mainnet-miner/install.sh ")
				if !ok {
					t.Fatal(out.String())
				}
				line, _, _ := strings.Cut(plan, "\n")
				checkRecoveryPlan(t, strings.Fields(line), s.owner, payout)
			}
		})
	}
}

// Run the shipped option parser with an empty installation directory. Stop before probing hardware.
func checkRecoveryPlan(t *testing.T, args []string, owner, payout string) {
	t.Helper()
	kit, err := filepath.Abs("../../../deploy/mainnet-miner")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(kit, "install.sh"))
	if os.IsNotExist(err) {
		t.Skip("installer not in this source copy")
	}
	if err != nil {
		t.Fatal(err)
	}
	parser, _, ok := strings.Cut(string(src), "\nvalidate_stake\n")
	if !ok {
		t.Fatal("installer parser not found")
	}
	dir := filepath.Join(t.TempDir(), "deploy", "mainnet-miner")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dep := range []string{"hardware-policy.sh", "update-schedule.sh", "keep-running.sh"} {
		if err := os.Symlink(filepath.Join(kit, dep), filepath.Join(dir, dep)); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "install.sh")
	if err := os.WriteFile(script, []byte(parser+`
validate_stake
keep_installed_wallet_settings(){ :; }
read_wallet_options
echo "$NETWORK $OWNER_SIGNS $OWNER $WALLET $STAKE $NO_AUTO_STAKE $JUDGE $YES"`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=" + os.Getenv("PATH")}
	got, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != "mainnet 1 "+owner+" "+payout+" 10000000 1 off 0" {
		t.Fatalf("plan %v: %v: %s", args, err, got)
	}
}

func TestRecoveryKeepsUnconfirmedKeys(t *testing.T) {
	s := newSignTree(t)
	for _, setting := range []string{"network=mainnet\nwallet=" + s.owner, "network=mainnet\nowner=" + s.owner, "broken", ""} {
		conf := filepath.Join(t.TempDir(), "miner.conf")
		if setting != "" {
			if err := os.WriteFile(conf, []byte(setting), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for _, loss := range []string{"passphrase", "machine"} {
			var out bytes.Buffer
			rc := walletRecoverCLI([]string{"--case", loss, "--config", conf}, os.Getenv, &out)
			checkBackup(t, rc, out.String(), "unknown")
		}
	}
}

func checkBackup(t *testing.T, rc int, advice, want string) {
	t.Helper()
	if rc != 0 || !strings.Contains(advice, want) || !strings.Contains(advice, "backup-keys.sh verify") || !strings.Contains(advice, "before starting") {
		t.Errorf("expected %s and a backup check, got %d: %s", want, rc, advice)
	}
	for _, bad := range []string{"volume rm", "keys delete", "wallet sign", "install.sh", "belong to the wallet"} {
		if strings.Contains(advice, bad) {
			t.Errorf("unsafe recovery advice: %s", bad)
		}
	}
}

func TestRecoveryCanGuideWithBrokenSettings(t *testing.T) {
	pointVerbsAt(t, "chain_id=\n")
	args := os.Args
	defer func() { os.Args = args }()
	os.Args = []string{"dendra-miner", "wallet", "recover", "--case", "passphrase"}
	if err := applyNetwork("wallet"); err != nil {
		t.Fatalf("recovery blocked before it could advise a backup: %v", err)
	}
	os.Args[2] = "sign"
	if err := applyNetwork("wallet"); err == nil {
		t.Fatal("signing accepted a broken network")
	}
}
