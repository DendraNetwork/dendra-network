package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

const stakeMachine = "dendra1machinekeyofthisminer"

func stakeBase(op string, amount uint64) stakeInput {
	return stakeInput{
		Op: op, Amount: amount, ID: "dm1bench", Address: stakeMachine,
		Record:   identity.Registration{State: identity.RegistryPresent, Creator: stakeMachine, Stake: int64(500 * units.PerDNDR)},
		Role:     identity.RoleStake{Required: 400 * units.PerDNDR, RoleMin: 1000 * units.PerDNDR},
		RoleRead: true, Balance: int64(100 * units.PerDNDR), BalanceRead: true,
		Unbonding: stakeUnbonding{Seconds: 14 * 86400, MaxEntries: 5, Read: true},
	}
}

// 0 < amount <= cap for both messages, the creator alone signs, and a reading that failed is never a pass.
func TestStakePlan(t *testing.T) {
	cap := uint64(100*units.PerDNDR) - identity.FeeReserve
	for _, c := range []struct {
		name   string
		op     string
		amount uint64
		edit   func(*stakeInput)
		ok     bool
		code   int
		says   string
	}{
		{"add, within the cap", "add", 10 * units.PerDNDR, func(in *stakeInput) {}, true, exitStopped, "from 500 DNDR to 510 DNDR"},
		{"add, exactly the cap", "add", cap, func(in *stakeInput) {}, true, exitStopped, "add 99.98 DNDR"},
		{"add, one udndr past the cap", "add", cap + 1, func(in *stakeInput) {}, false, exitRefused, "more than this machine's key can add"},
		{"add, zero", "add", 0, func(in *stakeInput) {}, false, exitRefused, "above 0"},
		{"add, balance at the fee reserve", "add", 1, func(in *stakeInput) { in.Balance = int64(identity.FeeReserve) }, false, exitRefused, "nothing to add"},
		{"add, balance unread", "add", 1, func(in *stakeInput) { in.BalanceRead = false }, false, exitUnproven, "balance"},
		{"add, balance negative", "add", 1, func(in *stakeInput) { in.Balance = -1 }, false, exitUnproven, "balance"},
		{"add, stake overflow", "add", 10, func(in *stakeInput) { in.Record.Stake = 1<<63 - 5 }, false, exitUnproven, "out of range"},
		{"add, owner wallet created the miner", "add", 1, func(in *stakeInput) { in.Record.Creator = "dendra1ownerwallet" }, false, exitRefused, "owner wallet signs"},
		{"add, creator in another case", "add", 1, func(in *stakeInput) { in.Record.Creator = strings.ToUpper(stakeMachine) }, true, exitStopped, "add 0.000001 DNDR"},
		{"add, not registered", "add", 1, func(in *stakeInput) { in.Record = identity.Registration{State: identity.RegistryAbsent} }, false, exitRefused, "not registered"},
		{"add, registry unread", "add", 1, func(in *stakeInput) {
			in.Record = identity.Registration{State: identity.RegistryUnread, Why: "timeout"}
		}, false, exitUnproven, "timeout"},
		{"add, stake negative", "add", 1, func(in *stakeInput) { in.Record.Stake = -1 }, false, exitUnproven, "stake could not be read"},
		{"withdraw, within the stake", "withdraw", 100 * units.PerDNDR, func(in *stakeInput) {}, true, exitStopped, "from 500 DNDR to 400 DNDR"},
		{"withdraw, the whole stake", "withdraw", 500 * units.PerDNDR, func(in *stakeInput) {}, true, exitStopped, "to 0 DNDR"},
		{"withdraw, one udndr past the stake", "withdraw", 500*units.PerDNDR + 1, func(in *stakeInput) {}, false, exitRefused, "more than the 500 DNDR"},
		{"withdraw, zero", "withdraw", 0, func(in *stakeInput) {}, false, exitRefused, "above 0"},
		{"withdraw, no fee on the key", "withdraw", 1, func(in *stakeInput) { in.Balance = int64(identity.FeeReserve) - 1 }, false, exitRefused, "fees a withdrawal needs"},
		{"withdraw, the fee reserve is enough", "withdraw", 1, func(in *stakeInput) { in.Balance = int64(identity.FeeReserve) }, true, exitStopped, "withdraw 0.000001 DNDR"},
		{"withdraw, delay unread", "withdraw", 1, func(in *stakeInput) { in.Unbonding = stakeUnbonding{} }, false, exitUnproven, "unbonding delay"},
		{"withdraw, queue full", "withdraw", 1, func(in *stakeInput) { in.Queued = 5 }, false, exitRefused, "most the chain holds"},
		{"withdraw, one place left", "withdraw", 1, func(in *stakeInput) { in.Queued = 4 }, true, exitStopped, "14 days"},
		{"withdraw, owner wallet created the miner", "withdraw", 1, func(in *stakeInput) { in.Record.Creator = "dendra1ownerwallet" }, false, exitRefused, "owner wallet signs"},
		{"withdraw, balance unread", "withdraw", 1, func(in *stakeInput) { in.BalanceRead = false }, false, exitUnproven, "balance"},
		{"another verb", "burn", 1, func(in *stakeInput) {}, false, exitRefused, "adds or withdraws"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := stakeBase(c.op, c.amount)
			c.edit(&in)
			d := stakePlan(in)
			text := d.Plan + d.Why
			if d.OK != c.ok || (!c.ok && d.Code != c.code) || !strings.Contains(text, c.says) {
				t.Fatalf("stakePlan = %+v; want ok=%v code=%d containing %q", d, c.ok, c.code, c.says)
			}
			if strings.Contains(text, "udndr") {
				t.Fatalf("the plan shows udndr: %q", text)
			}
		})
	}
}

// A withdrawal that leaves the stake under the stake the chain requires is allowed and says so; a stake the chain
// requires that was not read is reported too.
func TestStakeWithdrawWarnsUnderTheRequiredStake(t *testing.T) {
	in := stakeBase("withdraw", 200*units.PerDNDR) // 500 - 200 = 300 < 400
	if d := stakePlan(in); !d.OK || !strings.Contains(d.Warning, "under the 400 DNDR") {
		t.Fatalf("warning = %+v", d)
	}
	in = stakeBase("withdraw", 100*units.PerDNDR) // 400 = required
	if d := stakePlan(in); !d.OK || d.Warning != "" {
		t.Fatalf("no warning expected at the required stake: %+v", d)
	}
	in = stakeBase("withdraw", 1)
	in.RoleRead = false
	if d := stakePlan(in); !d.OK || !strings.Contains(d.Warning, "could not be read") {
		t.Fatalf("unread requirement: %+v", d)
	}
}

func TestParseUnbonding(t *testing.T) {
	good := `{"params":{"stake":{"unbonding_seconds":"1209600","max_unbonding_entries":"8"}}}`
	if u := parseUnbonding([]byte(good)); !u.Read || u.Seconds != 1209600 || u.MaxEntries != 8 {
		t.Fatalf("good: %+v", u)
	}
	for _, bad := range []string{``, `{}`, `{"params":{}}`, `{"params":{"stake":{}}}`,
		`{"params":{"stake":{"unbonding_seconds":"0","max_unbonding_entries":"8"}}}`,
		`{"params":{"stake":{"unbonding_seconds":"x","max_unbonding_entries":"8"}}}`,
		`{"params":{"stake":{"unbonding_seconds":"5"}}}`} {
		if u := parseUnbonding([]byte(bad)); u.Read {
			t.Fatalf("%q read as %+v", bad, u)
		}
	}
}

// fakeStakeNode is a `dendrad` that holds a miner record, a balance and an unbonding delay, and records every
// transaction it is given. It answers like the chain's CLI for the commands the verb reads and sends.
type fakeStakeNode struct {
	dir string
}

func newFakeStakeNode(t *testing.T, creator string, stake, balance uint64) *fakeStakeNode {
	t.Helper()
	dir := t.TempDir()
	n := &fakeStakeNode{dir: dir}
	write := func(name, content string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("state", fmt.Sprintf("%d %d\n", stake, balance), 0o600)
	write("dendrad", fmt.Sprintf(`#!/bin/sh
D='%s'
read stake bal < "$D/state"
height=$(cat "$D/height" 2>/dev/null || echo 90)
case "$1,$2,$3" in
 status,*,*) echo '{"node_info":{"network":"dendra-bench"},"sync_info":{"latest_block_height":"'"$height"'","latest_block_time":"2031-01-01T00:00:00Z","catching_up":false}}' ;;
 query,jobs,get-miner)
   case "$*" in *"--height "*) [ -f "$D/pinned-unread" ] && exit 1 ;; esac
   echo "{\"miner\":{\"miner_id\":\"dm1bench\",\"creator\":\"%s\",\"operator\":\"%s\",\"stake\":\"$stake\"}}" ;;
 query,auth,account)
   [ -f "$D/seq-unread" ] && { echo '{"account":{}}'; exit 0; }
   echo '{"account":{"address":"%s","account_number":"9","sequence":"4"}}' ;;
 query,jobs,required-stake) [ -f "$D/norole" ] && { echo "boom" >&2; exit 1; }; echo '{"at_time":"1924992000","required_stake_udndr":"400000000","role_min_stake_udndr":"1000000000"}' ;;
 query,jobs,params) [ -f "$D/norole" ] && { echo "boom" >&2; exit 1; }; echo '{"params":{"min_stake":"1000000000","stake":{"unbonding_seconds":"1209600","max_unbonding_entries":"3"}}}' ;;
 query,bank,balances) echo "{\"balances\":[{\"denom\":\"udndr\",\"amount\":\"$bal\"}]}" ;;
 tx,jobs,add-stake|tx,jobs,unbond-stake)
   echo "$*" >> "$D/tx.log"
   if [ -f "$D/tx-first-reply" ]; then cat "$D/tx-first-reply" && rm "$D/tx-first-reply"; exit $?; fi
   [ -f "$D/txfail" ] && { echo "boom" >&2; exit 1; }
   [ -f "$D/refuse" ] && { echo '{"txhash":"%s","code":5,"raw_log":"insufficient funds"}'; exit 0; }
   [ -f "$D/txcached" ] && { echo '{"txhash":"%s","code":19,"codespace":"sdk"}'; exit 0; }
   case "$3" in
    add-stake) stake=$((stake + $(echo "$*" | sed 's/.*-- [^ ]* \([0-9]*\)$/\1/'))) ;;
    unbond-stake) stake=$((stake - $(echo "$*" | sed 's/.*-- [^ ]* \([0-9]*\)$/\1/'))) ;;
   esac
   echo "$stake $bal" > "$D/state"
   echo '{"txhash":"%s","code":0}' ;;
 query,tx,*)
   [ -f "$D/txmissing" ] && { echo "Error: tx not found" >&2; exit 1; }
   [ -f "$D/txcode5" ] && { echo '{"txhash":"%s","height":"91","code":5}'; exit 0; }
   if [ -f "$D/hang" ]; then n=0; while [ ! -f "$D/release" ] && [ $n -lt 100 ]; do sleep 0.1; n=$((n+1)); done; fi
   echo '{"txhash":"%s","height":"91","code":0,"events":[{"type":"stake_unbonding","attributes":[{"key":"miner_id","value":"dm1bench"},{"key":"completion_time","value":"1926201600"}]}]}' ;;
 *) echo "unexpected command: $*" >&2; exit 1 ;;
esac
`, dir, creator, creator, creator, stakeHash, stakeHash, stakeHash, stakeHash, stakeHash), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(chaincli.GasPriceEnv, "0.01udndr")
	chaincli.Use(nil)
	chaincli.Choose(nil)
	t.Cleanup(func() { chaincli.Use(nil); chaincli.Choose(nil) })
	return n
}

const stakeHash = "A1B2C3D4E5F60718293A4B5C6D7E8F90A1B2C3D4E5F60718293A4B5C6D7E8F90"

func (n *fakeStakeNode) log() string {
	b, _ := os.ReadFile(filepath.Join(n.dir, "tx.log"))
	return string(b)
}

func (n *fakeStakeNode) chain() *chaincli.Chain {
	return &chaincli.Chain{Node: "tcp://127.0.0.1:26657", ChainID: "dendra-bench", ID: "dm1bench", KeyDir: n.dir, Backend: "test"}
}

func replyOf(t *testing.T, out *bytes.Buffer) stakeReply {
	t.Helper()
	var r stakeReply
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("reply %q: %v", out.String(), err)
	}
	return r
}

// The verb on a fake node: nothing is sent without --yes, an amount past the cap is refused before any transaction, the
// owner wallet's miner is never signed, and a withdrawal is recorded with the chain's completion time.
func TestStakeVerbOnAFakeNode(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	c := n.chain()
	keydir := t.TempDir()

	// plan only
	var out bytes.Buffer
	if rc := stakeSend(c, stakeMachine, s, keydir, "add", 10*units.PerDNDR, false, &out); rc != exitStopped {
		t.Fatalf("plan rc = %d: %s", rc, out.String())
	}
	if r := replyOf(t, &out); !r.OK || r.Sent || !strings.Contains(r.Plan, "from 500 DNDR to 510 DNDR") {
		t.Fatalf("plan = %+v", r)
	}
	if n.log() != "" {
		t.Fatalf("a plan without --yes signed: %q", n.log())
	}

	// past the cap: refused before any transaction
	out.Reset()
	over := uint64(100*units.PerDNDR) - identity.FeeReserve + 1
	if rc := stakeSend(c, stakeMachine, s, keydir, "add", over, true, &out); rc != exitRefused {
		t.Fatalf("over the cap rc = %d: %s", rc, out.String())
	}
	if n.log() != "" {
		t.Fatalf("an amount past the cap signed: %q", n.log())
	}

	// add at the cap
	out.Reset()
	ok := uint64(100*units.PerDNDR) - identity.FeeReserve
	if rc := stakeSend(c, stakeMachine, s, keydir, "add", ok, true, &out); rc != exitStopped {
		t.Fatalf("add rc = %d: %s", rc, out.String())
	}
	if r := replyOf(t, &out); !r.OK || !r.Sent || !strings.Contains(r.Result, "height 91") {
		t.Fatalf("add reply = %+v", r)
	}
	if got := n.log(); !strings.Contains(got, "tx jobs add-stake") || !strings.Contains(got, "-- dm1bench "+fmt.Sprint(ok)) || !strings.Contains(got, "--chain-id dendra-bench") {
		t.Fatalf("add transaction: %q", got)
	}

	// withdraw: recorded with the chain's completion time
	out.Reset()
	if rc := stakeSend(c, stakeMachine, s, keydir, "withdraw", 50*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("withdraw rc = %d: %s", rc, out.String())
	}
	r := replyOf(t, &out)
	if !r.OK || !r.Sent || !strings.Contains(r.Result, "pays it after") {
		t.Fatalf("withdraw reply = %+v", r)
	}
	list := readStakeJournal(keydir)
	if len(list) != 1 || list[0].Amount != 50*units.PerDNDR || list[0].Completes != 1926201600 || list[0].Tx != stakeHash {
		t.Fatalf("journal = %+v", list)
	}
	if got := n.log(); !strings.Contains(got, "tx jobs unbond-stake") {
		t.Fatalf("withdraw transaction: %q", got)
	}

	// read: the figures, the pending withdrawal and the caps
	out.Reset()
	if rc := stakeRead(c, stakeMachine, s, keydir, &out); rc != exitStopped {
		t.Fatalf("read rc = %d", rc)
	}
	var doc stakeDoc
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if want := 500*units.PerDNDR + ok - 50*units.PerDNDR; doc.Stake == nil || *doc.Stake != want {
		t.Fatalf("stake = %v, want %d", doc.Stake, want)
	}
	if !doc.CanSign || doc.UnbondingSecs != 1209600 || len(doc.Withdrawals) != 1 || len(doc.Unread) != 0 || doc.Required == nil || *doc.Required != 400*units.PerDNDR {
		t.Fatalf("doc = %+v", doc)
	}
}

// A miner an owner wallet created is never signed by this machine's key, and a transaction the chain refuses is reported
// and not recorded as a withdrawal.
func TestStakeVerbRefusesTheOwnersMinerAndAChainRefusal(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, "dendra1ownerwallet", 500*units.PerDNDR, 100*units.PerDNDR)
	keydir := t.TempDir()
	var out bytes.Buffer
	for _, op := range []string{"add", "withdraw"} {
		out.Reset()
		if rc := stakeSend(n.chain(), stakeMachine, s, keydir, op, 1, true, &out); rc != exitRefused || !strings.Contains(out.String(), "owner wallet signs") {
			t.Fatalf("%s for the owner's miner: rc %d %s", op, rc, out.String())
		}
	}
	if n.log() != "" {
		t.Fatalf("the owner's miner was signed: %q", n.log())
	}
	var doc stakeDoc
	out.Reset()
	stakeRead(n.chain(), stakeMachine, s, keydir, &out)
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.CanSign || doc.AddCap != 0 || doc.WithdrawCap != 0 {
		t.Fatalf("owner's miner doc: %+v %v", doc, err)
	}

	m := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	if err := os.WriteFile(filepath.Join(m.dir, "refuse"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rc := stakeSend(m.chain(), stakeMachine, s, keydir, "withdraw", 1*units.PerDNDR, true, &out); rc != exitFailed {
		t.Fatalf("a refused transaction rc = %d: %s", rc, out.String())
	}
	if r := replyOf(t, &out); r.OK || r.Sent || !strings.Contains(r.Why, "not recorded as executed") {
		t.Fatalf("refused reply = %+v", r)
	}
	if len(readStakeJournal(keydir)) != 0 {
		t.Fatal("a refused withdrawal was recorded")
	}
}

// The withdrawals the journal holds count toward the queue's limit until their time passes.
func TestStakeQueueLimitReadsTheJournal(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	keydir := t.TempDir()
	// the fake node's block time is 2031-01-01 (1924992000): three entries in the future fill max_unbonding_entries 3
	future := []stakeWithdrawal{{Amount: 1, Completes: 1926201600}, {Amount: 1, Completes: 1926201601}, {Amount: 1, Completes: 1926201602}}
	if err := writeStakeJournal(keydir, future); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1, true, &out); rc != exitRefused || !strings.Contains(out.String(), "most the chain holds") {
		t.Fatalf("full queue: rc %d %s", rc, out.String())
	}
	past := []stakeWithdrawal{{Amount: 1, Completes: 1000}, {Amount: 1, Completes: 1001}, {Amount: 1, Completes: 1002}}
	if err := writeStakeJournal(keydir, past); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1, false, &out); rc != exitStopped {
		t.Fatalf("matured entries still count: rc %d %s", rc, out.String())
	}
}

// unbond-stake is named by the closed list and the stake verb alone, add-stake by those two and the auto-stake: the judge,
// presence and the other tasks of the daemon never sign either, and nothing else calls stakeSend.
func TestStakeMessagesAreTheStakeVerbsOnly(t *testing.T) {
	var unbond, add []string
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "unbond-stake") {
			unbond = append(unbond, filepath.ToSlash(p))
		}
		if strings.Contains(string(b), `"add-stake"`) {
			add = append(add, filepath.ToSlash(p))
		}
		if strings.Contains(string(b), "stakeSend") && filepath.ToSlash(p) != "stake_cli.go" {
			t.Errorf("%s names stakeSend", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(unbond)
	sort.Strings(add)
	if strings.Join(unbond, " ") != "internal/chaincli/chain.go stake_cli.go" {
		t.Fatalf("unbond-stake named by %q", unbond)
	}
	if strings.Join(add, " ") != "internal/chaincli/chain.go internal/identity/autostake.go stake_cli.go" {
		t.Fatalf("add-stake sent by %q", add)
	}
	if !chaincli.Messages["unbond-stake"] || chaincli.WorkMessages["unbond-stake"] {
		t.Fatal("unbond-stake must be a paying message of the closed list")
	}
}

// A send answers within its budget even when the chain never says whether the block took the transaction: the answer
// says the transaction may have been sent, flags the outcome unknown, and ends the process with a failure. A late
// answer of the node is not printed a second time.
func TestStakeSendAnswersWithinItsBudget(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	for _, name := range []string{"hang"} {
		if err := os.WriteFile(filepath.Join(n.dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldBudget, oldExit := stakeBudget, stakeExit
	t.Cleanup(func() { stakeBudget, stakeExit = oldBudget, oldExit })
	stakeBudget = 700 * time.Millisecond
	exited := make(chan int, 1)
	stakeExit = func(code int) { exited <- code }

	var out lockedBuffer
	done := make(chan int, 1)
	start := time.Now()
	go func() {
		done <- stakeSend(n.chain(), stakeMachine, s, t.TempDir(), "add", 10*units.PerDNDR, true, &out)
	}()
	select {
	case code := <-exited:
		if code != exitFailed {
			t.Fatalf("the budget ended the process with %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer within the budget")
	}
	if took := time.Since(start); took < 600*time.Millisecond {
		t.Fatalf("answered after %v, before the budget", took)
	}
	r := replyOf(t, out.bytes())
	if r.OK || r.Sent || !r.Unknown || !strings.Contains(r.Why, "may have been sent") || !strings.Contains(r.Why, "read the stake again") {
		t.Fatalf("budget reply = %+v", r)
	}
	if got := n.log(); !strings.Contains(got, "tx jobs add-stake") {
		t.Fatalf("the transaction was not signed before the budget ran out: %q", got)
	}
	// the node answers late: the send finishes, and nothing more is printed
	if err := os.WriteFile(filepath.Join(n.dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the send never finished")
	}
	if lines := strings.Count(out.String(), "\n"); lines != 1 {
		t.Fatalf("%d answers printed: %q", lines, out.String())
	}
}

// Before the broadcast, running out of budget says nothing was sent and does not flag the outcome unknown.
func TestStakeBudgetBeforeTheBroadcastSaysNothingWasSent(t *testing.T) {
	var out lockedBuffer
	exited := make(chan int, 1)
	oldExit := stakeExit
	t.Cleanup(func() { stakeExit = oldExit })
	stakeExit = func(code int) { exited <- code }
	w := newSendWatch(&out, 100*time.Millisecond)
	defer w.stop()
	if code := <-exited; code != exitFailed {
		t.Fatalf("code %d", code)
	}
	r := replyOf(t, out.bytes())
	if r.Unknown || !strings.Contains(r.Why, "nothing was sent") {
		t.Fatalf("reply before the broadcast = %+v", r)
	}
}

// Every send that reached the broadcast without a proof from the chain is flagged unknown; a refusal before signing is not.
func TestStakeSendFlagsAnUnknownOutcome(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	for _, c := range []struct {
		name, file string
		unknown    bool
	}{
		{"the node refuses the transaction", "refuse", true},
		{"the CLI fails after signing", "txfail", true},
	} {
		n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
		if err := os.WriteFile(filepath.Join(n.dir, c.file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if rc := stakeSend(n.chain(), stakeMachine, s, t.TempDir(), "add", 1*units.PerDNDR, true, &out); rc != exitFailed {
			t.Fatalf("%s: rc %d %s", c.name, rc, out.String())
		}
		if r := replyOf(t, &out); r.OK || r.Sent || r.Unknown != c.unknown || !strings.Contains(r.Why, "read the stake again") {
			t.Fatalf("%s: %+v", c.name, r)
		}
	}
	// a plan refused before any transaction is not unknown
	n := newFakeStakeNode(t, "dendra1ownerwallet", 500*units.PerDNDR, 100*units.PerDNDR)
	var out bytes.Buffer
	stakeSend(n.chain(), stakeMachine, s, t.TempDir(), "add", 1, true, &out)
	if r := replyOf(t, &out); r.OK || r.Unknown {
		t.Fatalf("a refusal before signing = %+v", r)
	}
	// a message outside the closed list is refused before the CLI runs: not unknown either
	m := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	t.Setenv(chaincli.GasPriceEnv, "")
	chain := m.chain()
	chain.ChainID = "dendra-mainnet-1"
	out.Reset()
	if rc := stakeSend(chain, stakeMachine, s, t.TempDir(), "add", 1*units.PerDNDR, true, &out); rc == exitStopped {
		t.Fatalf("a send without a gas price went through: %s", out.String())
	}
	if r := replyOf(t, &out); r.Unknown || m.log() != "" {
		t.Fatalf("a refusal before signing = %+v, log %q", r, m.log())
	}
}

// The amount is the canonical decimal text of a number of udndr: no sign, no leading zero, no overflow.
func TestStakeAmountIsCanonical(t *testing.T) {
	for _, c := range []struct {
		text string
		want uint64
		ok   bool
	}{
		{"1", 1, true}, {"10000000", 10000000, true}, {"18446744073709551615", math.MaxUint64, true},
		{"007", 0, false}, {"+5", 0, false}, {"5 ", 0, false}, {"0x10", 0, false}, {"", 0, false}, {"-1", 0, false},
		{"18446744073709551616", 0, false}, {"1.5", 0, false},
	} {
		if got, ok := parseStakeAmount(c.text); ok != c.ok || got != c.want {
			t.Errorf("parseStakeAmount(%q) = %d, %v; want %d, %v", c.text, got, ok, c.want, c.ok)
		}
	}
}

// lockedBuffer is a buffer two goroutines write to: the send and its budget.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string       { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *lockedBuffer) bytes() *bytes.Buffer { return bytes.NewBufferString(l.String()) }
