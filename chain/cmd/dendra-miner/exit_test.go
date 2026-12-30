package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

func TestExitWaitsForStopAndVerifiesRemoval(t *testing.T) {
	run := verbs["exit"]
	if run == nil {
		t.Fatal("exit verb was not registered")
	}
	dir := t.TempDir()
	const mid = "dm1bench"
	const owner = "dendra1bench"
	hash := fmt.Sprintf("%X", sha256.Sum256([]byte("bench signed tx")))
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("dendra-miner.conf", "network=bench\n", 0600)
	write("bench.conf", "chain_id=dendra-bench\nnode=https://rpc.example\nrelay=https://relay.example\nmin_gas_price=0.01udndr\n", 0600)
	netsigtest.Sign(t, dir, "bench")
	write("resolved-identity", mid+"\n", 0600)
	tx := fmt.Sprintf(`{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeleteMiner","creator":%q,"miner_id":%q}]},"signatures":["mock"]}`, owner, mid)
	write("signed.json", tx, 0600)
	write("dendrad", fmt.Sprintf(`#!/bin/sh
case "$1,$2,$3" in
 status,*,*) echo '{"node_info":{"network":"dendra-bench"},"sync_info":{"latest_block_height":"80"}}' ;;
 query,jobs,get-miner)
   if [ -f '%s' ]; then
     echo 'Error: rpc error: code = NotFound desc = miner not found' >&2
     exit 1
   fi
   echo '{"miner":{"miner_id":"dm1bench","creator":"%s","operator":"dendra1operator","stake":"100"}}'
   ;;
 tx,encode,-) echo YmVuY2ggc2lnbmVkIHR4 ;;
 tx,broadcast,-)
   cat >> '%s'
   echo >> '%s'
   if [ -f '%s' ]; then
     echo 'RPC deadline exceeded' >&2
     exit 1
   fi
   touch "$(dirname "$0")/accepted"
   echo '{"txhash":"%s"}'
   ;;
 query,tx,*)
   if [ -f "$(dirname "$0")/behind" ]; then echo "transaction not found" >&2; exit 1; fi
   if [ ! -f "$(dirname "$0")/accepted" ]; then exit 1; fi
   if [ ! -f '%s' ]; then touch '%s'; fi
   echo '{"txhash":"%s","height":"77"}'
   ;;
 *) echo "unexpected command: $*" >&2; exit 1 ;;
esac
`, filepath.Join(dir, "removed"), owner, filepath.Join(dir, "sent"), filepath.Join(dir, "sent"), filepath.Join(dir, "lose-reply"), hash, filepath.Join(dir, "keep-registration"), filepath.Join(dir, "removed"), hash), 0700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(chaincli.GasPriceEnv, "")
	t.Cleanup(func() { chaincli.Use(nil); chaincli.Choose(nil) })
	args := []string{"--keydir", dir, "--config", filepath.Join(dir, "dendra-miner.conf"), "--networks", dir}
	service, err := beginMinerRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(append(append([]string{}, args...), "--drain")); got != exitStopped {
		t.Fatalf("drain = %d", got)
	}
	stopArgs := append(append([]string{}, args...), "--yes", "--signed", filepath.Join(dir, "signed.json"))
	if got := run(stopArgs); got != exitRefused {
		t.Fatalf("exit with miner running = %d", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "sent")); !os.IsNotExist(err) {
		t.Fatalf("broadcast while running: %v", err)
	}
	service.acknowledgeStop()
	service.release()
	write("signed.json", strings.Replace(tx, mid, "dm1other", 1), 0600)
	if got := run(stopArgs); got != exitRefused {
		t.Fatalf("wrong signed identity = %d", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "sent")); !os.IsNotExist(err) {
		t.Fatalf("wrong identity broadcast: %v", err)
	}
	write("signed.json", tx, 0600)
	write("lose-reply", "", 0600)
	if got := run(stopArgs); got != exitUnproven {
		t.Fatalf("exit after an interrupted broadcast = %d", got)
	}
	if got := run(append(append([]string{}, args...), "--undrain")); got != exitRefused {
		t.Fatalf("exit in progress allowed to rejoin: %d", got)
	}
	if err := os.Remove(filepath.Join(dir, "lose-reply")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "signed.json")); err != nil {
		t.Fatal(err)
	}
	write("removed", "", 0600)
	write("keep-registration", "", 0600)
	write("behind", "", 0600)
	if got := run(stopArgs); got != exitUnproven {
		t.Fatalf("stale absence confirmed exit: %d", got)
	}
	if r, err := readExitRecord(dir); err != nil || r == nil || r.Confirmed || r.TxHash != hash || r.Signed != tx {
		t.Fatal("stale absence discarded the pending hash")
	}
	if err := os.Remove(filepath.Join(dir, "removed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "behind")); err != nil {
		t.Fatal(err)
	}
	if got := run(stopArgs); got != exitUnproven {
		t.Fatalf("exit confirmed with the registration still on chain: %d", got)
	}
	if err := os.Remove(filepath.Join(dir, "keep-registration")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := run(stopArgs); got != exitStopped {
			t.Fatalf("verified exit = %d", got)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "sent")); err != nil || string(b) != strings.Repeat(tx+"\n", 2) {
		t.Fatalf("broadcasts = %q, %v; want one retry before inclusion", b, err)
	}
}

func TestExitSignsForTheLocalCreator(t *testing.T) {
	dir := t.TempDir()
	hash := fmt.Sprintf("%X", sha256.Sum256([]byte("bench signed tx")))
	const tx = `{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeleteMiner","creator":"dendra1bench","miner_id":"dm1bench"}]},"signatures":[]}`
	signed := strings.Replace(tx, "[]", `["signed"]`, 1)
	bin := filepath.Join(dir, "dendrad")
	done := filepath.Join(dir, "removed")
	log := filepath.Join(dir, "calls")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> '%s'
case "$1,$2,$3" in
status,*,*) echo '{"sync_info":{"latest_block_height":"80"}}' ;;
keys,show,dm1bench) echo dendra1bench ;;
query,jobs,get-miner)
 if [ -f '%s' ]; then echo 'Error: rpc error: code = NotFound desc = miner not found' >&2; exit 1; fi
 echo '{"miner":{"miner_id":"dm1bench","creator":"dendra1bench","operator":"dendra1bench"}}' ;;
tx,jobs,delete-miner) echo '%s' ;;
tx,simulate,-) echo '{"gas_info":{"gas_used":"200000"}}' ;;
query,auth,account)
 echo '{"account":{"base_vesting_account":{"base_account":{"address":"dendra1bench","account_number":"999","sequence":"17"}}}}' ;;
tx,sign,*) echo '%s' ;;
tx,encode,-) echo YmVuY2ggc2lnbmVkIHR4 ;;
tx,broadcast,-) echo '{"txhash":"%s"}' ;;
query,tx,*) touch '%s'; echo '{"txhash":"%s","height":"77"}' ;;
*) echo "unexpected command: $*" >&2; exit 1 ;;
esac
`, log, done, tx, signed, hash, done, hash)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	t.Setenv("DENDRA_KEYRING_DIR", dir)
	c := &chaincli.Chain{ID: "dm1bench", Node: "https://rpc.example", ChainID: "dendra-bench"}
	rec := identity.Registry(c, c.ID)
	if got := submitExit(dir, "", "0.01udndr", c, rec); got != exitStopped {
		t.Fatalf("local exit returned %d", got)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "--account-number 999 --sequence 17") || !strings.Contains(string(raw), "--gas-prices 0.01udndr") {
		t.Fatalf("exit omitted the signer account or fee: %s", raw)
	}
}

func TestExitRequiresParticipatingMiner(t *testing.T) {
	dir := t.TempDir()
	// An older service can hold its keys in another PID namespace and never take the new lock.
	args := []string{"--keydir", dir, "--yes", "--config", filepath.Join(dir, "missing")}
	if got := exitCLI([]string{"--keydir", dir, "--drain"}); got != exitStopped {
		t.Fatal(got)
	}
	rc, out := captureMinerCommand(t, exitCLI, args)
	if rc != exitRefused || !strings.Contains(out, "stop acknowledgement") {
		t.Fatalf("unacknowledged service reached exit setup: %d %s", rc, out)
	}
}

func captureMinerCommand(t *testing.T, run func([]string) int, args []string) (int, string) {
	t.Helper()
	var rc int
	message := stderrOf(t, func() { rc = run(args) })
	return rc, message
}

func TestFlagMinerOwnsRunLock(t *testing.T) {
	if os.Getenv("BENCH_FLAG_MINER") == "1" {
		os.Args = []string{"dendra-miner", "--id", "dm1bench", "--relay", "https://relay.example", "--keydir", os.Getenv("BENCH_MINER_DIR"), "--once"}
		flag.CommandLine = flag.NewFlagSet("dendra-miner", flag.ExitOnError)
		main()
		return
	}
	dir := t.TempDir()
	ready := filepath.Join(dir, "opening")
	bin := filepath.Join(dir, "dendrad")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch '"+ready+"'\nwhile [ ! -f '"+dir+"/stop' ]; do sleep 0.02; done\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFlagMinerOwnsRunLock$")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "BENCH_FLAG_MINER=1", "BENCH_MINER_DIR="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { os.WriteFile(filepath.Join(dir, "stop"), nil, 0600); cmd.Wait() }()
	end := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("flag miner never opened its keyring")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if release, err := lockMinerRun(dir); err == nil {
		release()
		t.Fatal("flag miner opened its keyring without the run lock")
	}
	if rc, diag := captureMinerCommand(t, exitCLI, []string{"--keydir", dir, "--yes"}); rc != exitRefused || !strings.Contains(diag, "in use") {
		t.Fatalf("exit with a flag miner: %d %s", rc, diag)
	}
}

func TestExitBroadcastDecisions(t *testing.T) {
	const owner = "dendra1bench"
	const mid = "dm1bench"
	const tx = `{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeleteMiner","creator":"dendra1bench","miner_id":"dm1bench"}]},"signatures":["mock"]}`
	hash := strings.Repeat("A", 64)
	for _, tc := range []struct {
		name, reply string
		first       bool
		want        int
	}{
		{"retry rejection", `"code":32,"codespace":"sdk","raw_log":"account sequence mismatch"`, false, exitFailed},
		{"cached first submission", `"code":19,"codespace":"sdk","raw_log":"tx already in mempool cache"`, true, exitUnproven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "dendrad")
			script := fmt.Sprintf(`#!/bin/sh
case "$1,$2" in
tx,broadcast) cat >/dev/null; echo '{"txhash":"%s",%s}' ;;
query,tx) echo '{"txhash":"%s","height":"77"}' ;;
*) echo '{"miner":{"miner_id":"dm1bench","creator":"%s","operator":"dendra1bench"}}' ;;
esac
`, hash, tc.reply, hash, owner)
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			chaincli.Use(&chaincli.Runner{Bin: bin})
			t.Cleanup(func() { chaincli.Use(nil) })
			r := &exitRecord{Miner: mid, Chain: "bench", TxHash: hash, Signed: tx}
			if err := saveExitRecord(dir, r); err != nil {
				t.Fatal(err)
			}
			rc := broadcastExit(dir, &chaincli.Chain{ID: mid}, r, owner, tc.first)
			after, err := readExitRecord(dir)
			if rc != tc.want || err != nil || (after == nil) != (tc.want == exitFailed) {
				t.Fatalf("broadcast result %d, receipt present %t", rc, after != nil)
			}
		})
	}
}

func TestExitRemovalUsesHeightAtOrAfterInclusion(t *testing.T) {
	dir := t.TempDir()
	hash := strings.Repeat("A", 64)
	bin := filepath.Join(dir, "dendrad")
	script := `#!/bin/sh
case "$1,$2" in
status,*) echo "{\"sync_info\":{\"latest_block_height\":\"$(cat "$(dirname "$0")/height")\"}}" ;;
query,jobs) case " $* " in *" --height 77 "*|*" --height 33 "*) echo "Error: rpc error: code = NotFound desc = miner not found" >&2; exit 1 ;; *) echo '{}';; esac ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: bin})
	t.Cleanup(func() { chaincli.Use(nil) })
	c := &chaincli.Chain{ID: "dm1bench"}
	r := &exitRecord{Miner: c.ID, Chain: "bench", TxHash: hash, Signed: "signed"}
	for _, tc := range []struct {
		height string
		rc     int
	}{{"33", exitUnproven}, {"77", exitStopped}} {
		if err := os.WriteFile(filepath.Join(dir, "height"), []byte(tc.height), 0600); err != nil {
			t.Fatal(err)
		}
		if rc := confirmExit(dir, c, r, 77); rc != tc.rc {
			t.Fatalf("inclusion at 77, registry at %s: exit %d", tc.height, rc)
		}
	}
}

func TestLateMinerCannotAcknowledgeAnotherServicesDrain(t *testing.T) {
	dir := t.TempDir()
	if rc := exitCLI([]string{"--keydir", dir, "--drain"}); rc != exitStopped {
		t.Fatal(rc)
	}
	service, err := beginMinerRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	service.acknowledgeStop()
	service.release()
	if minerStopAcknowledged(dir) {
		t.Fatal("late miner acknowledged a drain issued while only a legacy service could be running")
	}
}
