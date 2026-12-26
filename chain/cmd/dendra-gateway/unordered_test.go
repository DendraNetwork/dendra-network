package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Bench of the unordered settlement on the fake chain of settle_queue_test.go. Its files: "block",
// where the key signs one ordered transaction a block; "unseen", where a settlement is accepted and
// never found; "lost", where it pays nothing; "expire", where its block refuses it for its date; and
// "clock", the date of the last block. TestUnorderedSettlementOnChain plays the same on a real chain.

const settleOutcome = "paid" // the log line of a payment

func (b *settleBench) argv(sub string) (dry, sent []string) {
	raw, _ := os.ReadFile(b.chainFile("argv"))
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "tx jobs "+sub) {
			if strings.Contains(line, "--dry-run") {
				dry = append(dry, line)
			} else {
				sent = append(sent, line)
			}
		}
	}
	return dry, sent
}

func (b *settleBench) clock(at time.Time) {
	b.t.Helper()
	b.set("clock", at.UTC().Format(time.RFC3339Nano))
}

// record is the file of the only queued job.
func (b *settleBench) record() (jid string, kept queuedSettlement) {
	b.t.Helper()
	files := b.files()
	if len(files) != 1 {
		b.t.Fatalf("files %v, want one", files)
	}
	raw, err := os.ReadFile(filepath.Join(b.dir, "home", "settlements", files[0]))
	if err != nil || json.Unmarshal(raw, &kept) != nil {
		b.t.Fatalf("the file of %s: %v %s", files[0], err, raw)
	}
	return files[0], kept
}

// A settlement and an opening of one key, in one block. An ordered settlement would take the only
// sequence of the block, and the reader who asks would wait for the next one.
func TestSettlementLeavesTheSequenceToTheOpening(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.set("commit", "")
	b.set("job-before", "open")
	b.set("block", "3600")
	client := b.g.cfg.subsidyClient
	if s, err := b.g.payer.settleMetered("before", 1, client, settleThreshBps, &txMeter{}); err != nil || !s.Settled {
		t.Fatalf("the settlement: %+v, %v", s, err)
	}
	if err := b.g.payer.openJobMetered("after", 100, client, modelID, &txMeter{}); err != nil {
		t.Fatalf("an opening in the block of a settlement: %v", err)
	}
	b.set("job-late", "open")
	if s, err := b.g.payer.settleMetered("late", 1, client, settleThreshBps, &txMeter{}); err != nil || !s.Settled {
		t.Fatalf("a settlement in the block of an opening: %+v, %v", s, err)
	}
	dry, sent := b.argv("settle-semantic")
	if len(dry) != 2 || len(sent) != 2 {
		t.Fatalf("%d dry runs and %d settlements, want two and two", len(dry), len(sent))
	}
	for _, line := range append(dry, sent...) {
		if !strings.Contains(line, " --unordered --timeout-duration 1m0s ") || strings.Contains(line, "--sequence") {
			t.Errorf("a settlement that is not unordered for a minute: %s", line)
		}
	}
	dry, sent = b.argv("open-job")
	for _, line := range append(dry, sent...) {
		if strings.Contains(line, "--unordered") || strings.Contains(line, "--timeout-duration") {
			t.Errorf("an opening changed: %s", line)
		}
	}
}

// The private jobs keep their ordered settlement, dated by a height.
func TestPrivateSettlementStaysOrdered(t *testing.T) {
	c, _ := privateTxFixture(t)
	m := reserveFixture(t, c, deliveryID)
	if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err != nil {
		t.Fatal(err)
	}
	m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
	m.sending = func(time.Time) { t.Error("a private settlement was sent as an unordered one") }
	if _, err := c.settleMetered(deliveryID, 100, "payer", settleThreshBps, m); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(os.Getenv("GW_LOG"))
	if log := string(raw); !strings.Contains(log, "settle-semantic --broadcast-mode sync --timeout-height") ||
		strings.Contains(log, "--unordered") || strings.Contains(log, "--timeout-duration") {
		t.Errorf("the private settlement changed:\n%s", log)
	}
}

// A settlement that no block shows is not sent again before the chain is past its timeout and the job
// was read after that. The clock of the machine is no proof: the chain may stand still.
func TestLostSettlementWaitsForItsTimeout(t *testing.T) {
	lost := func(t *testing.T) (*settleBench, time.Time) {
		t.Helper()
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.g.payer.settleLife = 2 * time.Second
		for _, name := range []string{"commit", "unseen", "lost"} {
			b.set(name, "")
		}
		stopped := time.Now()
		b.clock(stopped)
		if code, doc, _ := b.ask(benchClient); code != 200 {
			t.Fatal(code, doc)
		}
		b.until("a settlement", 10*time.Second, func() bool { return b.lines("settle") > 0 })
		time.Sleep(6 * time.Second) // three lifetimes: only the chain stands still
		if n := b.lines("settle"); n != 1 {
			t.Fatalf("%d settlements while the first may still enter a block", n)
		}
		if _, kept := b.record(); kept.Sent != 1 || kept.Until <= stopped.Unix() || kept.Until > stopped.Unix()+20 {
			t.Errorf("the file holds %+v, want one settlement and its timeout", kept)
		}
		b.money("while its outcome is unknown", 0, b.fee()+4*700)
		return b, stopped
	}
	t.Run("sent again once, when the chain is past it", func(t *testing.T) {
		b, stopped := lost(t)
		_, kept := b.record()
		b.unset("unseen")
		b.unset("lost")
		b.clock(time.Unix(kept.Until, 0)) // a block of this very date could hold it
		time.Sleep(500 * time.Millisecond)
		if n := b.lines("settle"); n != 1 {
			t.Fatalf("%d settlements, with the chain at the timeout of the first", n)
		}
		b.clock(stopped.Add(time.Hour))
		b.until("the payment", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
		if b.lines("settle") != 2 || b.lines(settleOutcome) != 1 || len(b.files()) != 0 {
			t.Errorf("%d settlements, %d payments, files %v; want two, one and none", b.lines("settle"), b.lines(settleOutcome), b.files())
		}
		b.money("a fee nobody read counts the reservation whole", b.fee()+4*700, 0)
	})
	t.Run("in a block at last", func(t *testing.T) {
		b, stopped := lost(t)
		jid, _ := b.record()
		b.set("job-"+jid, "open+paid+optimistic")
		b.clock(stopped.Add(time.Hour))
		b.until("the file gone", 10*time.Second, func() bool { return len(b.files()) == 0 })
		if n := b.lines("settle"); n != 1 {
			t.Errorf("%d settlements for a job the first one paid", n)
		}
	})
	t.Run("in a block between two reads", func(t *testing.T) {
		b, stopped := lost(t)
		jid, _ := b.record()
		b.mu.Lock()
		b.landing = func() {
			b.set("job-"+jid, "open+paid+optimistic")
			b.clock(stopped.Add(time.Hour))
		}
		b.mu.Unlock()
		b.until("the file gone", 10*time.Second, func() bool { return len(b.files()) == 0 })
		if dry, sent := b.argv("settle-semantic"); len(dry) != 1 || len(sent) != 1 {
			t.Errorf("%d dry runs and %d settlements: the job was read before the block that paid it", len(dry), len(sent))
		}
	})
	t.Run("not on a job that cannot be read", func(t *testing.T) {
		b, stopped := lost(t)
		b.set("unreadable", "")
		b.unset("unseen")
		b.unset("lost")
		b.clock(stopped.Add(time.Hour))
		time.Sleep(time.Second)
		if n := b.lines("settle"); n != 1 {
			t.Errorf("%d settlements, the second without reading the job", n)
		}
		b.unset("unreadable")
		b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && len(b.files()) == 0 })
	})
}

// A command that ends with an error may have sent its transaction all the same.
func TestBrokenBroadcastWaitsForItsTimeout(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.g.payer.settleLife = 2 * time.Second
	b.set("commit", "")
	b.set("broken", "")
	stopped := time.Now()
	b.clock(stopped)
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	b.until("a settlement", 10*time.Second, func() bool { return b.lines("settle") > 0 })
	time.Sleep(5 * time.Second)
	if n := b.lines("settle"); n != 1 {
		t.Fatalf("%d settlements while the first may still enter a block", n)
	}
	b.unset("broken")
	b.clock(stopped.Add(time.Hour))
	b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && len(b.files()) == 0 })
}

// A settlement found in a block at the end of its life counts the fee it paid, not the reservation.
func TestLateSettlementCountsItsFee(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.g.payer.settleLife = 2 * time.Second
	b.set("commit", "")
	b.set("unseen", "")
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 })
	time.Sleep(time.Second) // past the first look
	b.unset("unseen")
	b.until("the file gone", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
	b.money("with the fee read at last", b.fee()+openGasPaid+settleGasPaid, 0)
}

// A gateway killed while its settlement is on the way finds it on disk, already counted.
func TestKilledGatewayRemembersItsSettlement(t *testing.T) {
	if dir := os.Getenv("DENDRA_BENCH_CHILD"); dir != "" {
		b := newSettleBench(t, dir, nil)
		b.ask(benchClient)
		select {}
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "chain"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"commit", "unseen", "lost"} {
		if err := os.WriteFile(filepath.Join(dir, "chain", name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd, _ := settleBenchChild(t, "TestKilledGatewayRemembersItsSettlement", dir)
	watch := &settleBench{t: t, dir: dir}
	watch.until("a settlement under way", 20*time.Second, func() bool { return watch.lines("settle") == 1 })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	b := newSettleBench(t, dir, nil)
	b.quicken()
	if _, kept := b.record(); kept.Sent != 1 || kept.Until < time.Now().Unix()+signingLimit || kept.Until > time.Now().Unix()+signingLimit+61 {
		t.Errorf("after the kill the file holds %+v, want one settlement and its timeout", kept)
	}
	b.g.settlements.resume()
	time.Sleep(1500 * time.Millisecond)
	if n := b.lines("settle"); n != 1 {
		t.Fatalf("%d settlements after the restart, while the first may still enter a block", n)
	}
	b.unset("unseen")
	b.unset("lost")
	b.clock(time.Now().Add(time.Hour))
	b.until("the payment", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
	if b.lines("settle") != 2 || b.lines(settleOutcome) != 1 || len(b.files()) != 0 {
		t.Errorf("%d settlements, %d payments, files %v; want two, one and none", b.lines("settle"), b.lines(settleOutcome), b.files())
	}
	b.money("after the restart, the reservation counted whole", b.fee()+4*700, 0)
}

// A damaged date holds a payment back for three minutes, not for ever.
func TestTimeoutOnDiskIsBounded(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("commit", "")
	b.set("job-far", "open")
	folder := filepath.Join(b.dir, "home", "settlements")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "far"), []byte(`{"until":9000000000000000000}`), 0600); err != nil {
		t.Fatal(err)
	}
	b.clock(time.Now().Add(signingLimit*time.Second + settleLifetime + 5*time.Second))
	b.g.settlements.resume()
	b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && len(b.files()) == 0 })
}

// A settlement its block refused for its date paid no fee: it is not counted, and another is sent.
func TestExpiredSettlementCostsNothing(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("commit", "")
	b.set("expire", "")
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	b.until("more settlements than the reserved ones", 20*time.Second, func() bool { return b.lines("settle") > freeSettleTries+1 })
	if _, kept := b.record(); kept.Sent > 1 { // the one under way
		t.Errorf("the file counts %d settlements that cost nothing", kept.Sent)
	}
	b.unset("expire")
	b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && b.g.settlements.running() == 0 })
	b.money("only the settlement that paid", b.fee()+openGasPaid+settleGasPaid, 0)
}

// The code of an expired transaction means that in the SDK only. The same number from another module is
// a settlement that ran, and paid its fee.
func TestTheTimeoutCodeOfAnotherModuleIsAFee(t *testing.T) {
	for codespace, want := range map[string]int64{"sdk": 0, "jobs": settleGasPaid} {
		b := newSettleBench(t, t.TempDir(), nil)
		b.set("job-now", "open")
		b.set("commit", "")
		b.set("expire", "")
		b.set("codespace", codespace)
		meter := &txMeter{}
		if _, err := b.g.payer.settleMetered("now", 1, b.g.cfg.subsidyClient, settleThreshBps, meter); err != nil {
			t.Fatal(err)
		}
		if recs := meter.records(); len(recs) != 1 || recs[0].class != txIncludedFailed || recs[0].fee != want {
			t.Errorf("code %d of %q: %+v, want a fee of %d", txTimeoutCode, codespace, recs, want)
		}
	}
}

// The last look, past the timeout, may find a settlement that its block refused: its fee is known, and
// so is the job.
func TestRefusalFoundAtTheLastLookCountsItsFee(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.g.payer.settleLife = 2 * time.Second
	for _, name := range []string{"commit", "unseen", "lost", "turned"} {
		b.set(name, "")
	}
	b.set("job-now", "open")
	stopped := time.Now()
	b.clock(stopped)
	go func() {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && b.lines("settle") < 1; {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(time.Second) // past the first look
		_ = os.Remove(b.chainFile("unseen"))
		at := []byte(stopped.Add(time.Hour).UTC().Format(time.RFC3339Nano))
		_ = os.WriteFile(b.chainFile("clock"), at, 0600)
	}()
	meter := &txMeter{}
	s, err := b.g.payer.settleMetered("now", 1, b.g.cfg.subsidyClient, settleThreshBps, meter)
	if err != nil || s.Settled || s.Unknown {
		t.Errorf("%+v, %v; want a settlement refused for sure", s, err)
	}
	if recs := meter.records(); len(recs) != 1 || recs[0].class != txIncludedFailed || recs[0].fee != settleGasPaid {
		t.Errorf("%+v, want one refusal and its fee of %d", recs, settleGasPaid)
	}
}

// The settlement made before the answer, when the queue has no room, follows the same rule.
func TestSettlementBeforeTheAnswerIsNotSentBlindly(t *testing.T) {
	settle := func(t *testing.T, b *settleBench, wait time.Duration) *settleOut {
		t.Helper()
		b.set("commit", "")
		b.set("job-now", "open")
		s, err := b.g.payer.settleWhenReadyUntil(context.Background(), wait, "now", 1, []string{"dm1"}, b.g.cfg.subsidyClient, &txMeter{}, freeSettleTries)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("a settlement that may still enter a block", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.g.payer.settleLife = 2 * time.Second
		b.set("unseen", "")
		b.set("lost", "")
		b.clock(time.Now())
		started := time.Now()
		s := settle(t, b, 30*time.Second)
		if s.Settled || !s.Unknown || s.until.IsZero() || b.lines("settle") != 1 {
			t.Errorf("%+v after %d settlements, want one whose timeout is known", s, b.lines("settle"))
		}
		if s.until.Before(started.Add(b.g.payer.settleLife)) {
			t.Errorf("held as dead %s after it was asked for, before the timeout it carries", s.until.Sub(started))
		}
	})
	t.Run("a command whose end was not read", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.g.payer.settleLife = 2 * time.Second
		b.set("cut", "")
		b.clock(time.Now())
		if s := settle(t, b, 30*time.Second); s.Settled || !s.Unknown || s.until.IsZero() {
			t.Errorf("%+v, want a settlement whose timeout is known", s)
		}
	})
	t.Run("a job that is not read after a settlement", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.set("fail", "")
		b.set("unreadable", "")
		if s := settle(t, b, 8*time.Second); s.Settled || !s.Unknown || b.lines("settle") != 1 {
			t.Errorf("%+v after %d settlements, want one and an unknown state", s, b.lines("settle"))
		}
	})
	t.Run("past its timeout, sent again", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.g.payer.settleLife = 2 * time.Second
		b.set("unseen", "")
		b.set("lost", "")
		go func() {
			for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && b.lines("settle") < 1; {
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(time.Second) // the command that logged this line reads "lost" just after
			os.Remove(b.chainFile("lost"))
		}()
		if s := settle(t, b, 40*time.Second); !s.Settled || b.lines("settle") != 2 || b.lines(settleOutcome) != 1 {
			t.Errorf("%+v after %d settlements and %d payments, want two and one", s, b.lines("settle"), b.lines(settleOutcome))
		}
	})
}

// The wait for a chain that stands still has an end, and a gateway that stops does not wait.
func TestOutlivedDoesNotWaitForEver(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	c := b.g.payer
	b.clock(time.Now().Add(-time.Hour))
	c.settleLife = 2 * time.Second
	start := time.Now()
	if c.outlived(start) {
		t.Error("a chain an hour behind is past now")
	}
	if took := time.Since(start); took < time.Second || took > 20*time.Second {
		t.Errorf("a chain that stands still was waited for %s, want half a lifetime", took)
	}
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	c.stopping, c.settleLife = stop, 0
	start = time.Now()
	if c.outlived(start.Add(settleLifetime)) || time.Since(start) > 20*time.Second {
		t.Errorf("a gateway that stops waited %s for the chain", time.Since(start))
	}
}

// The date of the last block, over REST and by the command, and nothing taken for a date.
func TestPassedReadsTheChainNotTheClock(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	b.clock(at)
	rest := b.g.payer
	bin := t.TempDir()
	script := "#!/bin/sh\necho 'warning: newer toolchain'\n" +
		`echo '{"node_info":{"network":"n"},"sync_info":{"latest_block_time":"` + at.Format(time.RFC3339Nano) + `"}}'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	command := newChainClient(&config{chainRead: "cli", env: envReader(nil)}, func(string, ...any) {})
	for name, chain := range map[string]*chainClient{"rest": rest, "command": command} {
		if !chain.passed(at.Add(-time.Nanosecond)) || chain.passed(at) || chain.passed(at.Add(time.Second)) {
			t.Errorf("%s: a block dated %s does not pass just what is before it", name, at)
		}
	}
	b.set("clock", "soon")
	if rest.passed(time.Unix(0, 0)) {
		t.Error("a block with no readable date passes a time")
	}
	if newChainClient(&config{chainRead: "cli", env: envReader(nil), node: "x"}, func(string, ...any) {}).lifetime() != 60*time.Second {
		t.Error("a settlement lives another time than a minute")
	}
}
