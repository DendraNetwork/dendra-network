package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"
)

// TestUnorderedSettlementOnChain: the money of the unordered settlement (unordered.go) on a chain of
// its own, one validator on free loopback ports with a block every five seconds, as on the network.
// DENDRA_UNORDERED_DENDRAD names the dendrad binary that runs it, so the same gateway is played on
// each version of the chain; without it the test is skipped. Run it with TMPDIR on a disk of its own:
//
//	DENDRA_UNORDERED_DENDRAD=$HOME/dendrad go test -count=1 -v -run TestUnorderedSettlementOnChain ./cmd/dendra-gateway
//
// Every case reads the miner's wallet, the debit of the paying key and the number of transactions
// that key paid for: a job is paid once, whatever is sent, lost, replayed or killed.
func TestUnorderedSettlementOnChain(t *testing.T) {
	if home := os.Getenv("DENDRA_BENCH_CHILD"); home != "" {
		playKilledGateway(t, home)
		return
	}
	dendrad := os.Getenv("DENDRA_UNORDERED_DENDRAD")
	if dendrad == "" {
		t.Skip("no chain: DENDRA_UNORDERED_DENDRAD is not set")
	}
	o := newOwnChain(t, dendrad)
	c := newFirstChain(t)
	o.firstChain = c
	t.Setenv("DENDRA_BENCH_SEALING", hex.EncodeToString(c.sealing.Bytes()))
	chain, engine := c.read, c.gateway(t, t.TempDir(), nil).g.jobs.(*networkJobs)
	engine.chain = chain

	t.Run("an opening and a settlement in one block", func(t *testing.T) {
		for try := 1; ; try++ {
			jid, _, _ := o.answeredJob(t, engine)
			o.nextBlock()
			opening, settlement := &txMeter{}, &txMeter{}
			settled := make(chan error, 1)
			go func() {
				_, err := chain.settleMetered(jid, 1, "client", settleThreshBps, settlement)
				settled <- err
			}()
			time.Sleep(50 * time.Millisecond) // the settlement has the key first: the opening is the one that would wait
			start := time.Now()
			require.NoError(t, chain.openJobMetered(fmt.Sprintf("beside%d", try), ownFee, "client", modelID, opening))
			took := time.Since(start).Round(time.Millisecond)
			require.NoError(t, <-settled)
			o, s := onlyRecord(t, opening), onlyRecord(t, settlement)
			t.Logf("opening in block %d after %s, settlement in block %d", o.height, took, s.height)
			if o.class != txIncludedOK || s.class != txIncludedOK {
				t.Fatalf("opening %+v, settlement %+v: want both accepted", o, s)
			}
			if o.height == s.height {
				return
			}
			if try == 3 {
				t.Fatal("three tries, and never both in one block")
			}
		}
	})
	t.Run("sent twice and replayed: one pay", func(t *testing.T) { o.checkReplay(t, engine) })
	t.Run("expired in a block: no fee, then one pay", func(t *testing.T) {
		for try := 1; ; try++ {
			jid, opened, before := o.answeredJob(t, engine)
			o.fillNextBlock(t) // the settlement waits for the block after, dated past its timeout
			chain.settleLife = time.Second
			out, err := chain.txFrom("client", "settle-semantic", settleArgs(jid), nil, &txMeter{})
			chain.settleLife = 0
			require.NoError(t, err)
			expired, why := chain.txVerdict(out, 24)
			expired.sub = "settle-semantic"
			t.Logf("settlement in block %d, fee %d: %s", expired.height, expired.fee, why)
			if expired.class == txIncludedOK && try < 3 {
				t.Log("its block came before its timeout: played again")
				continue
			}
			state := observeNode(chain).jobState(jid)
			if expired.class != txIncludedFailed || expired.fee != 0 || state != "open" {
				t.Fatalf("a settlement past its timeout: %+v, state %q; want a refusal that costs nothing", expired, state)
			}
			if debit := before.client - o.balance(t, c.client); debit != ownFee+opened.fee {
				t.Errorf("the paying key was debited %d udndr, want the escrow and the opening, %d", debit, ownFee+opened.fee)
			}
			again := &txMeter{}
			if s, err := chain.settleMetered(jid, 1, "client", settleThreshBps, again); err != nil || !s.Settled {
				t.Fatalf("the settlement sent again: %+v, %v", s, err)
			}
			if o.paidOnce(t, jid, before, []txRecord{opened, expired, onlyRecord(t, again)}) {
				return
			}
		}
	})
	t.Run("a gateway killed with its settlement on the way", o.checkKilledGateway)
	t.Run("a settlement the node lost", func(t *testing.T) { o.checkLostSettlement(t, false) })
	t.Run("paid before the answer, and lost", func(t *testing.T) { o.checkLostSettlement(t, true) })
	t.Run("a gateway whose clock is wrong", func(t *testing.T) { o.checkClockSkew(t, engine) })
}

func (o *ownChain) checkReplay(t *testing.T, engine *networkJobs) {
	o.read.settleLife = 30 * time.Second // short enough to see the same bytes refused after their timeout too
	defer func() { o.read.settleLife = 0 }()
	for {
		jid, opened, before := o.answeredJob(t, engine)
		o.nextBlock()
		var recs []txRecord
		var sent []string
		for range 2 {
			out, err := o.read.txFrom("client", "settle-semantic", settleArgs(jid), nil, &txMeter{})
			require.NoError(t, err)
			sent = append(sent, out)
		}
		timedOut := time.Now().Add(o.read.lifetime())
		for _, out := range sent {
			rec, why := o.read.txVerdict(out, 24)
			rec.sub = "settle-semantic"
			t.Logf("settlement in block %d, fee %d: %s", rec.height, rec.fee, why)
			recs = append(recs, rec)
		}
		if recs[0].class != txIncludedOK || recs[1].class != txIncludedFailed {
			t.Errorf("two settlements of one job: %+v, want one accepted and one refused in its block", recs)
		}
		// Anyone can read these bytes in the block and send them again.
		raw := o.bytesOf(recs[0].hash)
		require.NotEmpty(t, raw)
		if code, why := o.broadcast(raw); code < 1 || !strings.Contains(why, "already used timeout") {
			t.Errorf("the same bytes sent again: code %d, %q; want a refusal of the used timeout", code, why)
		} else {
			t.Logf("the same bytes sent again: code %d, %s", code, clip(why, 160))
		}
		if !o.paidOnce(t, jid, before, append([]txRecord{opened}, recs...)) {
			continue
		}
		earned, debit := o.balance(t, o.wallet), o.balance(t, o.client)
		o.gatewayUntil(t, "the timeout to pass on chain", time.Minute, func() bool { return o.read.passed(timedOut) })
		o.nextBlock() // a block can be read just before the application commits it
		if code, why := o.broadcast(raw); code != txTimeoutCode {
			t.Errorf("the same bytes after their timeout: code %d, %q; want %d", code, why, txTimeoutCode)
		} else {
			t.Logf("the same bytes after their timeout: code %d, %s", code, clip(why, 160))
		}
		o.nextBlock()
		if e, d := o.balance(t, o.wallet), o.balance(t, o.client); e != earned || d != debit {
			t.Errorf("the replays moved the miner's wallet by %d and the paying key by %d", e-earned, d-debit)
		}
		return
	}
}

func (o *ownChain) checkKilledGateway(t *testing.T) {
	for try := 1; ; try++ {
		day := time.Now().UTC().Format(time.DateOnly)
		home := t.TempDir()
		before := o.lookBefore(t)
		cmd, lines := settleBenchChild(t, "TestUnorderedSettlementOnChain", home)
		waitLine(t, lines, "ANSWERED")
		o.gatewayUntil(t, "a settlement in the mempool", time.Minute, func() bool { return o.pending("MsgSettleSemantic") })
		if err := cmd.Process.Kill(); err != nil { // SIGKILL
			t.Fatal(err)
		}
		_ = cmd.Wait()
		b := o.gateway(t, home, nil)
		files := b.files()
		if len(files) != 1 {
			t.Fatalf("after the kill: files %v, want one\n%s", files, b.log.String())
		}
		jid := files[0]
		raw, _ := os.ReadFile(filepath.Join(home, "home", "settlements", jid))
		state := observeNode(o.read).jobState(jid)
		if jobPaid(state) && try < 3 {
			t.Logf("the settlement was in its block before the kill (%s): played again", state)
			continue
		}
		if state != "open" {
			t.Fatalf("job %s at the stop: got %q, want open", jid, state)
		}
		t.Logf("killed with the job open and %s on disk", bytes.TrimSpace(raw))
		var kept queuedSettlement
		if err := json.Unmarshal(raw, &kept); err != nil || kept.Sent != 1 || kept.Until <= time.Now().Unix() {
			t.Errorf("the file does not say that a settlement is out, nor until when: %v", err)
		}
		b.g.settlements.resume()
		b.until("the payment", 5*time.Minute, func() bool { return b.g.settlements.running() == 0 })
		if len(b.files()) != 0 {
			t.Errorf("files %v after the payment", b.files())
		}
		if crossedMidnight(t, day) {
			continue
		}
		b.money("the reservation counted whole, once", o.reservation(b), 0)
		if o.paidWith(t, jid, before, 2) {
			return
		}
	}
}

func (o *ownChain) checkClockSkew(t *testing.T, engine *networkJobs) {
	for {
		jid, opened, before := o.answeredJob(t, engine)
		debit := o.balance(t, o.client)
		// Ten minutes ahead, the dry run is refused and nothing is sent.
		restore := o.dateTimeouts(t, "11m")
		meter := &txMeter{}
		out, err := o.read.settleMetered(jid, 1, "client", settleThreshBps, meter)
		restore()
		require.NoError(t, err)
		t.Logf("ten minutes ahead: %s", clip(out.Reason, 200))
		if rec := onlyRecord(t, meter); out.Settled || out.Unknown || rec.class != txNotSent || !strings.Contains(out.Reason, "ttl exceeds") {
			t.Errorf("ten minutes ahead: %+v, %+v; want a refusal of the dry run that names the timeout", out, rec)
		}
		// 70 s behind, the timeout is ten seconds old when it leaves. No flag of dendrad says that, so
		// the transaction is written by hand and the chain judges it.
		if code, why := o.broadcast(o.settlementDated(t, jid, time.Now().Add(-10*time.Second))); code != txTimeoutCode {
			t.Errorf("70 s behind: code %d, %q; want %d", code, why, txTimeoutCode)
		} else {
			t.Logf("70 s behind: code %d, %s", code, clip(why, 200))
		}
		o.nextBlock()
		if now := o.balance(t, o.client); now != debit {
			t.Errorf("the refusals cost %d udndr", debit-now)
		}
		again := &txMeter{}
		if s, err := o.read.settleMetered(jid, 1, "client", settleThreshBps, again); err != nil || !s.Settled {
			t.Fatalf("the settlement with the right clock: %+v, %v", s, err)
		}
		if o.paidOnce(t, jid, before, []txRecord{opened, onlyRecord(t, again)}) {
			return
		}
	}
}

// A lost settlement must be followed even when the queue was full at dispatch.
func (o *ownChain) checkLostSettlement(t *testing.T, full bool) {
	for try := 1; ; try++ {
		day := time.Now().UTC().Format(time.DateOnly)
		before := o.lookBefore(t)
		b := o.gateway(t, t.TempDir(), nil)
		remaining := 0
		replied := make(chan string, 1)
		if full {
			remaining = settleQueueMax
			b.fillQueue()
			b.g.settlements.firstPause = 30 * time.Second
			go func() {
				code, doc, _ := o.ask(b)
				meta, _ := doc["dendra"].(map[string]any)
				replied <- fmt.Sprintf("HTTP %d, settled %v", code, meta["settled"])
			}()
		} else {
			o.askAnswered(t, b)
		}
		o.gatewayUntil(t, "a settlement in the mempool", time.Minute, func() bool { return o.pending("MsgSettleSemantic") })
		sent := time.Now()
		o.kill()
		var reply string
		if full {
			reply = <-replied
		}
		o.start()
		o.mu.Lock()
		jid := o.jid
		o.mu.Unlock()
		state := observeNode(o.read).jobState(jid)
		b.until("the payment", 5*time.Minute, func() bool { return b.g.settlements.running() == remaining })
		if jobPaid(state) && try < 3 {
			t.Logf("settlement landed before the stop (%s), retrying", state)
			continue
		}
		if state != "open" {
			t.Fatalf("job %s at the stop: got %q, want open", jid, state)
		}
		if full {
			if reply != "HTTP 200, settled <nil>" {
				t.Errorf("unexpected reply while the node was down: %s", reply)
			}
			if len(b.files()) != 0 {
				t.Errorf("remaining payment files %v", b.files())
			}
		} else if took := time.Since(sent); took < settleLifetime {
			t.Errorf("payment retried after %s while the first transaction was still valid", took)
		}
		if crossedMidnight(t, day) {
			continue
		}
		b.money("a settlement of unknown fee counts the reservation whole", o.reservation(b), 0)
		if o.paidWith(t, jid, before, 2) {
			return
		}
	}
}

// crossedMidnight: the ledger counts by UTC day and starts again from zero, so a case that began the
// day before cannot read its own amounts there. It is played again.
func crossedMidnight(t *testing.T, day string) bool {
	t.Helper()
	if time.Now().UTC().Format(time.DateOnly) == day {
		return false
	}
	t.Log("midnight UTC passed during this case: played again")
	return true
}

// settlementDated is a signed settlement with this timeout.
func (o *ownChain) settlementDated(t *testing.T, jid string, timeout time.Time) []byte {
	t.Helper()
	file := filepath.Join(t.TempDir(), "tx.json")
	client := append([]string{"--from", "client", "--chain-id", o.id, "--output", "json"}, o.keyring...)
	draft := o.run(append(append([]string{"tx", "jobs", "settle-semantic", "--node", o.node, "--generate-only", "--unordered", "--timeout-duration", "1m",
		"--gas", "300000", "--fees", "3000udndr"}, client...), append([]string{"--"}, settleArgs(jid)...)...)...)
	dated := regexp.MustCompile(`"timeout_timestamp":"[^"]*"`).ReplaceAllString(draft, `"timeout_timestamp":"`+timeout.UTC().Format(time.RFC3339Nano)+`"`)
	if dated == draft {
		t.Fatalf("no timeout in %s", clip(draft, 400))
	}
	write := func(text string) {
		require.NoError(t, os.WriteFile(file, []byte(text), 0600))
	}
	write(dated)
	signer := relaySigner{node: o.node}
	number, _, err := signer.accountNumberAndSequence(o.client)
	require.NoError(t, err)
	write(o.run(append([]string{"tx", "sign", file, "--offline", "--account-number", number, "--sequence", "0"}, client...)...))
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(o.run("tx", "encode", file)))
	require.NoError(t, err)
	return raw
}

// dateTimeouts gives every settlement this life instead of the one the gateway asks for, which is what a
// clock ahead of the chain's does to its timeout. restore ends it.
func (o *ownChain) dateTimeouts(t *testing.T, duration string) (restore func()) {
	t.Helper()
	real, err := exec.LookPath("dendrad")
	require.NoError(t, err)
	bin := t.TempDir()
	script := "#!/bin/sh\nlast=\nfor a in \"$@\"; do\n  shift\n  [ \"$last\" != --timeout-duration ] || a=" + duration +
		"\n  last=$a\n  set -- \"$@\" \"$a\"\ndone\nexec " + real + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "dendrad"), []byte(script), 0700))
	path := os.Getenv("PATH")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	return func() { t.Setenv("PATH", path) }
}

const (
	benchNetwork = "dendra-bench-unordered"
	ownFee       = int64(860)        // the escrow of a question of the bench
	ownBlockGas  = int64(10_000_000) // what one block of the bench holds
)

func settleArgs(jid string) []string {
	return []string{jid, "1", strconv.FormatInt(settleThreshBps, 10)}
}

func onlyRecord(t *testing.T, m *txMeter) txRecord {
	t.Helper()
	recs := m.records()
	if len(recs) != 1 {
		t.Fatalf("%d transactions, want one: %+v", len(recs), recs)
	}
	return recs[0]
}

// playKilledGateway asks one question of a gateway of its own process and lives until it is killed.
func playKilledGateway(t *testing.T, home string) {
	raw, err := hex.DecodeString(os.Getenv("DENDRA_BENCH_SEALING"))
	require.NoError(t, err)
	key, err := ecdh.X25519().NewPrivateKey(raw)
	require.NoError(t, err)
	env := func(name string) string { return os.Getenv("DENDRA_ANSWER_FIRST_" + name) }
	c := &firstChain{t: t, node: env("NODE"), rest: env("REST"), id: env("CHAIN_ID"), keys: env("KEYRING_DIR"),
		price: env("PRICE"), miner: env("MINER"), wallet: env("WALLET"), sealing: key, commits: map[string]bool{}}
	b := c.gateway(t, home, nil)
	c.read, c.client = b.g.jobs.(*networkJobs).chain, b.g.gwAddr
	c.askAnswered(t, b)
	fmt.Println("ANSWERED")
	select {}
}

// ownChain is the chain of this bench: the keys, the node and its genesis, built by the binary under test.
type ownChain struct {
	*firstChain
	t         *testing.T
	home      string
	rpc, rest string
	keyring   []string
	validator string
	process   *exec.Cmd
	fillers   int
}

func newOwnChain(t *testing.T, dendrad string, more ...func(state map[string]any)) *ownChain {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{bin, filepath.Join(dir, "user")} {
		require.NoError(t, os.MkdirAll(d, 0700))
	}
	require.NoError(t, os.Symlink(dendrad, filepath.Join(bin, "dendrad")))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", filepath.Join(dir, "user"))
	keys := filepath.Join(dir, "keys")
	o := &ownChain{t: t, home: filepath.Join(dir, "chain"), keyring: []string{"--keyring-backend", "test", "--keyring-dir", keys}}
	const id, price = benchNetwork, "0.01udndr"

	o.run("init", "bench", "--chain-id", id, "--default-denom", "udndr", "--home", o.home)
	addr := map[string]string{}
	for _, name := range []string{"val", "client", "miner", "wallet"} {
		o.run(append([]string{"keys", "add", name, "--output", "json"}, o.keyring...)...)
		addr[name] = strings.TrimSpace(o.run(append([]string{"keys", "show", name, "-a"}, o.keyring...)...))
	}
	o.validator = addr["val"]
	miner := ownMinerID(t, addr["miner"])
	o.run(append([]string{"keys", "rename", "miner", miner, "--yes"}, o.keyring...)...)
	for _, name := range []string{"val", "client", "miner"} {
		o.run("genesis", "add-genesis-account", addr[name], "100000000000udndr", "--home", o.home)
	}
	o.patchGenesis(addr["val"], more...)
	o.run(append([]string{"genesis", "gentx", "val", "1000000000udndr", "--chain-id", id, "--home", o.home}, o.keyring...)...)
	o.run("genesis", "collect-gentxs", "--home", o.home)
	o.run("genesis", "validate", "--home", o.home)

	ports := freePorts(t, 5)
	o.rpc, o.rest = "http://127.0.0.1:"+ports[0], "http://127.0.0.1:"+ports[4]
	o.edit("config.toml", map[string]string{
		`(?m)^laddr = "tcp://127.0.0.1:26657"`: `laddr = "tcp://127.0.0.1:` + ports[0] + `"`,
		`(?m)^laddr = "tcp://0.0.0.0:26656"`:   `laddr = "tcp://127.0.0.1:` + ports[1] + `"`,
		`(?m)^proxy_app = .*`:                  `proxy_app = "tcp://127.0.0.1:` + ports[2] + `"`,
		`(?m)^timeout_commit = .*`:             `timeout_commit = "5s"`,
		`(?m)^pprof_laddr = .*`:                `pprof_laddr = ""`,
		`(?m)^cache_size = .*`:                 `cache_size = 0`, // the chain itself judges bytes it has seen
	})
	o.edit("app.toml", map[string]string{
		`(?ms)(\[grpc\].*?address = )"[^"]*"`: `${1}"127.0.0.1:` + ports[3] + `"`,
		`(?ms)(\[api\].*?enable = )\w+`:       `${1}true`,
		`(?ms)(\[api\].*?address = )"[^"]*"`:  `${1}"tcp://127.0.0.1:` + ports[4] + `"`,
		`(?ms)(\[grpc-web\].*?enable = )\w+`:  `${1}false`,
	})
	for name, value := range map[string]string{"NODE": "tcp://127.0.0.1:" + ports[0], "REST": o.rest, "CHAIN_ID": id,
		"KEYRING_DIR": keys, "PRICE": price, "STAKE": "1000000000", "MINER": miner, "OPERATOR": addr["miner"], "WALLET": addr["wallet"]} {
		t.Setenv("DENDRA_ANSWER_FIRST_"+name, value)
	}
	t.Cleanup(o.kill)
	o.start()
	return o
}

func (o *ownChain) run(args ...string) string {
	o.t.Helper()
	var stderr bytes.Buffer
	cmd := exec.Command("dendrad", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		o.t.Fatalf("dendrad %s: %v\n%s", strings.Join(args[:min(3, len(args))], " "), err, clip(stderr.String(), 600))
	}
	return string(out)
}

// patchGenesis is the genesis of dendra_answer_first_disposable_test.sh, with the gas of a block bounded, then what the
// test adds to the state.
func (o *ownChain) patchGenesis(team string, more ...func(state map[string]any)) {
	o.t.Helper()
	file := filepath.Join(o.home, "config", "genesis.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		o.t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var genesis map[string]any
	if err := dec.Decode(&genesis); err != nil {
		o.t.Fatal(err)
	}
	at := func(path ...string) map[string]any {
		doc := genesis
		for _, name := range path {
			next, ok := doc[name].(map[string]any)
			if !ok {
				o.t.Fatalf("the genesis has no %s", strings.Join(path, "."))
			}
			doc = next
		}
		return doc
	}
	params := at("app_state", "jobs", "params")
	for name, value := range map[string]string{"verification_mode": "1", "audit_sample_bps": "500", "audit_min_quorum": "4",
		"audit_resolve_timeout": "150", "audit_unwind_blocks": "300", "dispute_window": "10", "dispute_bond": "1000000",
		"slash_leak_bps": "8000", "committee_reveal_delay": "1", "committee_seed_source": "0", "committee_min_vrf_contributors": "0",
		"avail_epoch_blocks": "0", "min_stake": "100000000", "hold_bps": "10000", "team_address": team} {
		params[name] = value
	}
	params["sealed_verdicts"] = false
	at("app_state", "staking", "params")["bond_denom"] = "udndr"
	at("consensus", "params", "block")["max_gas"] = strconv.FormatInt(ownBlockGas, 10)
	for _, change := range more {
		change(at("app_state"))
	}
	if raw, err = json.Marshal(genesis); err == nil {
		err = os.WriteFile(file, raw, 0600)
	}
	if err != nil {
		o.t.Fatal(err)
	}
}

func (o *ownChain) edit(name string, changes map[string]string) {
	o.t.Helper()
	file := filepath.Join(o.home, "config", name)
	raw, err := os.ReadFile(file)
	if err != nil {
		o.t.Fatal(err)
	}
	for pattern, value := range changes {
		re := regexp.MustCompile(pattern)
		at := re.FindSubmatchIndex(raw)
		if at == nil {
			o.t.Fatalf("%s has no %s", name, pattern)
		}
		raw = append(append(append([]byte{}, raw[:at[0]]...), re.Expand(nil, []byte(value), raw, at)...), raw[at[1]:]...)
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		o.t.Fatal(err)
	}
}

func (o *ownChain) start() {
	o.t.Helper()
	journal, err := os.OpenFile(filepath.Join(filepath.Dir(o.home), "node.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		o.t.Fatal(err)
	}
	defer journal.Close()
	o.process = exec.Command("dendrad", "start", "--home", o.home, "--minimum-gas-prices", "0.01udndr")
	o.process.Env = append(os.Environ(), "DENDRA_ALLOW_UNBACKED_RESERVE=1")
	o.process.Stdout, o.process.Stderr = journal, journal
	if err := o.process.Start(); err != nil {
		o.t.Fatal(err)
	}
	from := int64(0)
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if h := o.head(); h > 0 && from == 0 {
			from = max(h, 1)
		} else if from > 0 && h > from && o.restUp() { // it makes blocks, and the gateway can read them
			return
		}
	}
	tail, _ := os.ReadFile(journal.Name())
	o.t.Fatalf("the chain makes no block:\n%s", tail[max(0, len(tail)-1500):])
}

func (o *ownChain) kill() {
	if o.process != nil {
		_ = o.process.Process.Kill()
		_ = o.process.Wait()
		o.process = nil
	}
}

func (o *ownChain) restUp() bool {
	resp, err := http.Get(o.rest + "/cosmos/base/tendermint/v1beta1/blocks/latest")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// call reads one route of the node's RPC, false when it does not answer.
func (o *ownChain) call(route string, query url.Values, result any) bool {
	client := &http.Client{Timeout: 48 * time.Second}
	// Status and mempool already have an outer poll. A broadcast is a write
	// even though Comet exposes it as an HTTP GET.
	if route == "/tx" || route == "/tx_search" {
		client.Transport = observationTransport{http.DefaultTransport, 2 * time.Second}
	}
	resp, err := client.Get(o.rpc + route + "?" + query.Encode())
	if err != nil {
		o.t.Logf("RPC %s: %v", route, err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		o.t.Logf("RPC %s: %s", route, resp.Status)
		return false
	}
	var doc struct {
		Result json.RawMessage
		Error  json.RawMessage
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		o.t.Logf("RPC %s: %v", route, err)
		return false
	}
	if len(doc.Error) > 0 && string(doc.Error) != "null" || string(doc.Result) == "null" {
		o.t.Logf("RPC %s: refused result %s", route, doc.Error)
		return false
	}
	if err := json.Unmarshal(doc.Result, result); err != nil {
		o.t.Logf("RPC %s: %v", route, err)
		return false
	}
	return true
}

func (o *ownChain) head() int64 {
	var status struct {
		Node     struct{ Network string } `json:"node_info"`
		SyncInfo struct {
			Height string `json:"latest_block_height"`
		} `json:"sync_info"`
	}
	if !o.call("/status", nil, &status) || status.Node.Network != benchNetwork {
		return 0
	}
	h, _ := uintField(status.SyncInfo.Height)
	return h
}

func (o *ownChain) nextBlock() {
	o.t.Helper()
	var from int64
	o.gatewayUntil(o.t, "the next block", 30*time.Second, func() bool {
		if from == 0 {
			from = o.head()
			return false
		}
		return o.head() > from
	})
}

func (c *firstChain) gatewayUntil(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	(&settleBench{t: t}).until(what, limit, ok)
}

// pending says whether a message of this kind waits in the mempool.
func (o *ownChain) pending(kind string) bool {
	var pool struct{ Txs []string }
	o.call("/unconfirmed_txs", url.Values{"limit": {"100"}}, &pool)
	for _, tx := range pool.Txs {
		if raw, _ := base64.StdEncoding.DecodeString(tx); bytes.Contains(raw, []byte(kind)) {
			return true
		}
	}
	return false
}

func (o *ownChain) bytesOf(hash string) []byte {
	var tx struct{ Tx string }
	if !o.call("/tx", url.Values{"hash": {"0x" + hash}}, &tx) {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(tx.Tx)
	if err != nil || !strings.EqualFold(hash, fmt.Sprintf("%x", sha256.Sum256(raw))) {
		return nil
	}
	return raw
}

func (o *ownChain) broadcast(raw []byte) (int64, string) {
	var answer struct {
		Code      *int64
		Log, Hash string
	}
	if !o.call("/broadcast_tx_sync", url.Values{"tx": {"0x" + hex.EncodeToString(raw)}}, &answer) ||
		answer.Code == nil || !strings.EqualFold(answer.Hash, fmt.Sprintf("%x", sha256.Sum256(raw))) {
		return -1, "no verdict for these bytes"
	}
	return *answer.Code, answer.Log
}

// sightings is what one case compares: two balances, and the transactions the paying key paid for.
type sightings struct {
	client, wallet int64
	paid           int
}

func (o *ownChain) look(t *testing.T) sightings {
	t.Helper()
	var found struct {
		Total string `json:"total_count"`
	}
	if !o.call("/tx_search", url.Values{"query": {`"tx.fee_payer='` + o.client + `'"`}, "per_page": {"1"}}, &found) {
		t.Fatal("the transactions of the paying key could not be read")
	}
	n, err := strconv.Atoi(found.Total)
	if err != nil || n < 0 {
		t.Fatalf("the transactions of the paying key: invalid count %q", found.Total)
	}
	return sightings{o.balance(t, o.client), o.balance(t, o.wallet), n}
}

// lookBefore is the look a case starts from, two blocks on: a settlement pays the miner in the block
// after its own, and the pay of the job played just before is not this case's.
func (o *ownChain) lookBefore(t *testing.T) sightings {
	t.Helper()
	for range 2 {
		o.nextBlock()
	}
	return o.look(t)
}

// answeredJob opens a job whose miner answers and commits, and returns once the commit is on chain.
func (o *ownChain) answeredJob(t *testing.T, engine *networkJobs) (string, txRecord, sightings) {
	t.Helper()
	before, opening := o.lookBefore(t), &txMeter{}
	sub, err := engine.submitJob("hi", ownFee, "client", modelID, 1, 32, opening)
	require.NoError(t, err)
	o.gatewayUntil(t, "the commit", time.Minute, func() bool { return engine.chain.commitsAnchored(sub.jid, sub.committee, nil) > 0 })
	return sub.jid, onlyRecord(t, opening), before
}

// paidOnce checks one job against the records of every transaction sent for it, and answers as earnedOnce.
func (o *ownChain) paidOnce(t *testing.T, jid string, before sightings, recs []txRecord) bool {
	t.Helper()
	if state := observeNode(o.read).jobState(jid); !jobPaid(state) {
		t.Fatalf("the job reads %q, want it paid", state)
	}
	counted, _ := questionSpend(recs, ownFee, 20000, 0)
	if debit := before.client - o.balance(t, o.client); debit != counted {
		t.Errorf("the paying key was debited %d udndr, the ledger counts %d", debit, counted)
	}
	return o.earnedOnce(t, before)
}

// paidWith checks one job by the number of transactions the paying key signed for it, and answers as earnedOnce.
func (o *ownChain) paidWith(t *testing.T, jid string, before sightings, want int) bool {
	t.Helper()
	if state := observeNode(o.read).jobState(jid); !jobPaid(state) {
		t.Fatalf("the job reads %q, want it paid", state)
	}
	o.nextBlock()
	now := o.look(t)
	t.Logf("the paying key signed %d transactions in blocks and was debited %d udndr", now.paid-before.paid, before.client-now.client)
	if now.paid-before.paid != want {
		t.Errorf("%d transactions of the paying key for one question, want %d", now.paid-before.paid, want)
	}
	return o.earnedOnce(t, before)
}

// earnedOnce reads the miner's pay, 80 % of the escrow, over the blocks that would hold a second one.
// The draw sends one job in twenty to an audit, which keeps its pay: false, and the case is played again.
func (o *ownChain) earnedOnce(t *testing.T, before sightings) bool {
	t.Helper()
	for range 3 {
		o.nextBlock()
	}
	switch earned := o.balance(t, o.wallet) - before.wallet; earned {
	case ownFee * 8 / 10:
		t.Logf("the miner received %d udndr, once", earned)
	case 0:
		t.Log("the pay of this job is held for an audit: played again")
		return false
	default:
		t.Errorf("the miner received %d udndr, want %d", earned, ownFee*8/10)
	}
	return true
}

// fillNextBlock takes the room of the next block with a transfer of the validator to itself.
func (o *ownChain) fillNextBlock(t *testing.T) {
	t.Helper()
	o.nextBlock()
	o.fillers++
	out := o.run(append([]string{"tx", "bank", "send", o.validator, o.validator, "1udndr", "--chain-id", o.id, "--node", o.node,
		"--gas", strconv.FormatInt(ownBlockGas-1000, 10), "--gas-prices", o.price, "--note", strconv.Itoa(o.fillers), "-y", "-o", "json"}, o.keyring...)...)
	if code, ok := txCode(out); !ok || code != 0 {
		t.Fatalf("the filler was not accepted: %s", txReason(out))
	}
}

// ownMinerID derives a miner id as x/jobs/types/miner_id.go::DeriveMinerID does.
func ownMinerID(t *testing.T, operator string) string {
	t.Helper()
	_, raw, err := bech32.DecodeAndConvert(operator)
	require.NoError(t, err)
	sum := sha256.Sum256(append([]byte("dendra/miner-id/v1"), raw...))
	id, err := bech32.ConvertAndEncode("dm", sum[:10])
	require.NoError(t, err)
	return id
}

func freePorts(t *testing.T, n int) []string {
	t.Helper()
	var ports []string
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()
		_, port, _ := net.SplitHostPort(l.Addr().String())
		ports = append(ports, port)
	}
	return ports
}
