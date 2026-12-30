package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Bench of the settlements made before the reply, on the fake chain of settle_queue_test.go: the queue
// is full, its folder cannot be written, or the caller pays. One that has not paid the miner when the
// reply leaves is followed to its end, and nothing more is sent for it before it is dead.

func (b *settleBench) fillQueue() {
	b.t.Helper()
	for i := range settleQueueMax {
		if !b.g.settlements.enter(fmt.Sprintf("other%d", i), true) {
			b.t.Fatalf("no room for job %d", i+1)
		}
	}
}

// noFolder puts a file in the place of the folder of the queue, which refuses root too.
func (b *settleBench) noFolder() string {
	b.t.Helper()
	at := filepath.Join(b.dir, "home", "settlements")
	if err := os.WriteFile(at, nil, 0600); err != nil {
		b.t.Fatal(err)
	}
	return at
}

// lostFirst is a chain that stands still from now on and loses the settlement it accepts.
func (b *settleBench) lostFirst() (stopped time.Time) {
	b.t.Helper()
	b.quicken()
	b.g.payer.settleLife = 2 * time.Second
	for _, name := range []string{"commit", "unseen", "lost"} {
		b.set(name, "")
	}
	stopped = time.Now()
	b.clock(stopped)
	return stopped
}

// back is the same chain, whose blocks come again an hour later with an empty mempool.
func (b *settleBench) back(stopped time.Time) {
	b.t.Helper()
	b.unset("unseen")
	b.unset("lost")
	b.clock(stopped.Add(time.Hour))
}

func TestUnknownSettlementBeforeTheAnswerIsFollowed(t *testing.T) {
	asked := func(t *testing.T, b *settleBench) {
		t.Helper()
		code, doc, _ := b.ask(benchClient)
		if code != 200 {
			t.Fatalf("HTTP %d %v\n%s", code, doc, b.log.String())
		}
		if settled, present := benchMeta(t, doc)["settled"]; !present || settled != nil {
			t.Errorf(`"settled" is %v (present: %v), want null: nobody knows`, settled, present)
		}
		b.money("while its outcome is unknown", 0, b.fee()+4*700)
	}
	paidOnce := func(t *testing.T, b *settleBench, others int) {
		t.Helper()
		b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && b.g.settlements.running() == others })
		if n := b.lines("settle"); n != 2 {
			t.Errorf("%d settlements, want the lost one and one more", n)
		}
	}
	waits := func(t *testing.T, b *settleBench) {
		t.Helper()
		time.Sleep(3 * time.Second) // past its life on the clock of this machine, not on the chain's
		if n := b.lines("settle"); n != 1 {
			t.Fatalf("%d settlements while the first may still enter a block", n)
		}
	}
	clockedSettlement(t, "the queue is full", func(t *testing.T) {
		b := startSettleBench(t, t.TempDir(), nil, true)
		b.fillQueue()
		stopped := b.lostFirst()
		asked(t, b)
		if _, kept := b.record(); kept.Sent != 1 || kept.Until <= stopped.Unix() || kept.Until > stopped.Unix()+20 || kept.Client != b.g.cfg.subsidyClient {
			t.Errorf("the file holds %+v, want one settlement, its timeout and its key", kept)
		}
		waits(t, b)
		b.back(stopped)
		paidOnce(t, b, settleQueueMax)
		if files := b.files(); len(files) != 0 {
			t.Errorf("files %v after the payment", files)
		}
		b.money("a fee nobody read counts the reservation whole", b.fee()+4*700, 0)
	})
	clockedSettlement(t, "the folder cannot be written", func(t *testing.T) {
		b := startSettleBench(t, t.TempDir(), nil, true)
		b.noFolder()
		stopped := b.lostFirst()
		asked(t, b)
		waits(t, b)
		if n := strings.Count(b.log.String(), "could not be counted on disk"); n != 1 {
			t.Errorf("%d lines for a disk that refuses every write, want one", n)
		}
		b.back(stopped)
		paidOnce(t, b, 0)
		log := b.log.String()
		if n := strings.Count(log, "could not be counted on disk"); n != 1 {
			t.Errorf("%d lines after a second settlement, want still one", n)
		}
		if strings.Contains(log, "could not be removed") {
			t.Errorf("a file that never was could not be removed:\n%s", log)
		}
		b.money("a fee nobody read counts the reservation whole", b.fee()+4*700, 0)
	})
	clockedSettlement(t, "the folder is written again", func(t *testing.T) {
		b := startSettleBench(t, t.TempDir(), nil, true)
		at := b.noFolder()
		stopped := b.lostFirst()
		asked(t, b)
		if err := os.Remove(at); err != nil {
			t.Fatal(err)
		}
		b.until("its file", 5*time.Second, func() bool { return len(b.files()) == 1 })
		if _, kept := b.record(); kept.Sent != 1 || kept.Until == 0 {
			t.Errorf("the file holds %+v, want one settlement and its timeout", kept)
		}
		b.back(stopped)
		paidOnce(t, b, 0)
		if files := b.files(); len(files) != 0 {
			t.Errorf("files %v after the payment", files)
		}
	})
	clockedSettlement(t, "the job is not read after a settlement", func(t *testing.T) {
		b := startSettleBench(t, t.TempDir(), nil, true)
		b.fillQueue()
		b.quicken()
		b.set("commit", "")
		b.set("fail", "")
		b.set("unreadable", "")
		asked(t, b)
		b.unset("fail")
		b.unset("unreadable")
		paidOnce(t, b, settleQueueMax)
		b.money("with both fees", b.fee()+openGasPaid+2*settleGasPaid, 0)
	})
	for name, ask := range map[string]func(n *networkJobs, client string) (*jobResult, error){
		"a flat price": func(n *networkJobs, client string) (*jobResult, error) { return n.quick("hi", 500, 100, client, "", 5) },
		"a metered price": func(n *networkJobs, client string) (*jobResult, error) {
			return n.quickMetered("hi", 100, 1, 32, client, "", 5)
		},
	} {
		clockedSettlement(t, "the caller pays "+name, func(t *testing.T) {
			b := startSettleBench(t, t.TempDir(), nil, true)
			stopped := b.lostFirst()
			r, err := ask(b.g.jobs.(*networkJobs), "payer")
			if err != nil || r.Settle == nil || !r.Settle.Unknown || r.Settle.Settled {
				t.Fatalf("%+v, %v; want an answer whose settlement is unknown", r, err)
			}
			if _, kept := b.record(); kept.Sent != 1 || kept.Until == 0 || kept.Client != "payer" {
				t.Errorf("the file holds %+v, want one settlement, its timeout and the caller's key", kept)
			}
			waits(t, b)
			b.back(stopped)
			paidOnce(t, b, 0)
			if _, sent := b.argv("settle-semantic"); len(sent) != 2 || !strings.Contains(sent[1], " --from payer ") {
				t.Errorf("the second settlement is not signed by the key of the first: %q", sent)
			}
		})
	}
}

// A payment made leaves nothing behind: no file and nobody to follow it.
func TestAPaymentMadeBeforeTheAnswerLeavesNoFile(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.fillQueue()
	b.set("commit", "")
	code, doc, _ := b.ask(benchClient)
	if settled := benchMeta(t, doc)["settled"]; code != 200 || settled != true {
		t.Errorf("HTTP %d, settled %v, want true", code, settled)
	}
	if files := b.files(); len(files) != 0 || b.g.settlements.running() != settleQueueMax {
		t.Errorf("files %v and %d jobs followed", files, b.g.settlements.running()-settleQueueMax)
	}
}

// The chain said that nobody is paid: the miner answered all the same, and the queue pays it once what stood in the way
// is gone. The reply says that the payment is not over, never that there will be none.
func TestAnAnswerNotPaidBeforeTheReplyIsPaidAfterIt(t *testing.T) {
	ways := map[string]struct {
		here, gone string // the state of the chain when the question is asked, and what ends it
		fees       int    // the settlements that entered a block and failed before the reply
	}{
		"no commit at the end of the wait": {},
		"refused by the dry run":           {here: "refuse"},
		"failed in its block":              {here: "fail", fees: 2},
	}
	for name, way := range ways {
		start := func(t *testing.T) *settleBench {
			b := newSettleBench(t, t.TempDir(), nil)
			b.quicken()
			b.g.settlements.firstPause, b.g.settlements.maxPause = time.Second, time.Second
			if way.here != "" {
				b.set("commit", "")
				b.set(way.here, "")
			}
			return b
		}
		paid := func(t *testing.T, b *settleBench, client string, others int) {
			t.Helper()
			if _, kept := b.record(); kept.Client != client || kept.Sent != way.fees || kept.Until != 0 || kept.Unanswered {
				t.Errorf("the file holds %+v, want the key %q and %d settlements", kept, client, way.fees)
			}
			if n := b.g.settlements.running(); n != others+1 {
				t.Errorf("%d jobs followed, want %d", n, others+1)
			}
			if n := strings.Count(b.log.String(), "it is not paid yet, its payment is followed after the reply"); n != 1 {
				t.Errorf("%d lines that name the payment still to come, want one\n%s", n, b.log.String())
			}
			if way.here == "" {
				b.set("commit", "")
			} else {
				b.unset(way.here)
			}
			b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && b.g.settlements.running() == others })
			if files := b.files(); len(files) != 0 {
				t.Errorf("files %v after the payment", files)
			}
		}
		t.Run(name+", the free tier", func(t *testing.T) {
			b := start(t)
			b.fillQueue()
			code, doc, _ := b.ask(benchClient)
			if settled, present := benchMeta(t, doc)["settled"]; code != 200 || !present || settled != nil {
				t.Errorf("HTTP %d, settled %v (present: %v), want null while the payment is followed", code, settled, present)
			}
			b.money("while its payment is followed", 0, b.fee()+4*700)
			paid(t, b, b.g.cfg.subsidyClient, settleQueueMax)
			b.money("after the payment", b.fee()+openGasPaid+int64(way.fees+1)*settleGasPaid, 0)
		})
		for price, ask := range map[string]func(n *networkJobs) (*jobResult, error){
			"a flat price":    func(n *networkJobs) (*jobResult, error) { return n.quick("hi", 500, 100, "payer", "", 5) },
			"a metered price": func(n *networkJobs) (*jobResult, error) { return n.quickMetered("hi", 100, 1, 32, "payer", "", 5) },
		} {
			t.Run(name+", the caller pays "+price, func(t *testing.T) {
				b := start(t)
				r, err := ask(b.g.jobs.(*networkJobs))
				if err != nil || r.Answer == nil || r.Settle == nil || !r.Settle.Unknown || r.Settle.Settled {
					t.Fatalf("%+v, %v; want an answer whose payment is still to come", r, err)
				}
				paid(t, b, "payer", 0)
			})
		}
	}
}

// A gateway killed before the reply, while the settlement it waits for is on the way.
func TestKilledGatewayRemembersASettlementMadeFirst(t *testing.T) {
	if dir := os.Getenv("DENDRA_BENCH_CHILD"); dir != "" {
		b := newSettleBench(t, dir, nil)
		b.fillQueue()
		b.ask(benchClient)
		return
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
	cmd, _ := settleBenchChild(t, "TestKilledGatewayRemembersASettlementMadeFirst", dir)
	watch := &settleBench{t: t, dir: dir}
	watch.until("a settlement under way", 20*time.Second, func() bool { return watch.lines("settle") == 1 })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	b := newSettleBench(t, dir, nil)
	b.quicken()
	if _, kept := b.record(); kept.Sent != 1 || kept.Until <= time.Now().Unix() {
		t.Errorf("after the kill the file holds %+v, want one settlement and its timeout", kept)
	}
	b.g.settlements.resume()
	time.Sleep(time.Second)
	if n := b.lines("settle"); n != 1 {
		t.Fatalf("%d settlements after the restart, while the first may still enter a block", n)
	}
	b.back(time.Now())
	b.until("the payment", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
	if b.lines("settle") != 2 || b.lines(settleOutcome) != 1 || len(b.files()) != 0 {
		t.Errorf("%d settlements, %d payments, files %v; want two, one and none", b.lines("settle"), b.lines(settleOutcome), b.files())
	}
}

// A stop loses what is on no disk: the journal names the job and the command that pays it.
func TestStopNamesThePaymentThatIsOnNoDisk(t *testing.T) {
	for name, onDisk := range map[string]bool{"on no disk": false, "on disk": true} {
		t.Run(name, func(t *testing.T) {
			b := newSettleBench(t, t.TempDir(), nil)
			if onDisk {
				b.fillQueue()
			} else {
				b.noFolder()
			}
			b.lostFirst()
			if code, doc, _ := b.ask(benchClient); code != 200 {
				t.Fatal(code, doc)
			}
			others := 0
			if onDisk {
				others = settleQueueMax
			}
			b.stop()
			b.until("the stop", 5*time.Second, func() bool { return b.g.settlements.running() == others })
			jobs, _ := filepath.Glob(b.chainFile("job-*"))
			if len(jobs) != 1 {
				t.Fatal(jobs)
			}
			line := "settle-semantic " + strings.TrimPrefix(filepath.Base(jobs[0]), "job-") + " 1 "
			if said := strings.Contains(b.log.String(), line); said == onDisk {
				t.Errorf("the stop names %q: %v\n%s", line, said, b.log.String())
			}
		})
	}
}

// The gas of a caller who pays is not the free tier's: past the settlements of a question, one more goes
// every hour whatever is left of the free budget, and none of it is counted there.
func TestThePaymentOfACallerIsNotHeldByTheFreeBudget(t *testing.T) {
	for client, want := range map[string]int{"payer": 1, "": 0} {
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.g.quota.budgetDay = 0
		b.set("commit", "")
		b.set("job-stuck", "open")
		folder := filepath.Join(b.dir, "home", "settlements")
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "stuck"), fmt.Appendf(nil, `{"client":%q,"sent":%d}`, client, freeSettleTries), 0600); err != nil {
			t.Fatal(err)
		}
		b.g.settlements.resume()
		time.Sleep(2 * time.Second)
		if n := b.lines(settleOutcome); n != want {
			t.Errorf("key %q: %d payments with an empty free budget, want %d", client, n, want)
		}
		if _, sent := b.argv("settle-semantic"); want == 1 && (len(sent) != 1 || !strings.Contains(sent[0], " --from payer ")) {
			t.Errorf("settlements %q, want one signed by the caller's key", sent)
		}
		b.money("the free budget", 0, 0)
	}
}

// The settlements made before the reply count for the hour too: when they used up what the question
// reserved, the queue waits its turn before it sends one more.
func TestSettlementsBeforeTheAnswerUseUpTheReservedOnes(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	const hour = 3 * time.Second
	b.g.settlements.lateEvery = hour
	b.set("job-stuck", "open")
	stopped := b.lostFirst()
	meter := &txMeter{}
	for range freeSettleTries - 1 {
		meter.add(txRecord{sub: "settle-semantic", class: txIncludedFailed, fee: settleGasPaid})
	}
	out, followed, err := b.g.settlements.payFirst("stuck", 1, []string{"dm1"}, "payer", false, meter, 1)
	if err != nil || !followed || !out.Unknown {
		t.Fatalf("%+v, followed %v, %v; want one settlement whose outcome is unknown", out, followed, err)
	}
	if _, kept := b.record(); kept.Sent != freeSettleTries {
		t.Fatalf("the file holds %+v, want %d settlements", kept, freeSettleTries)
	}
	sent := time.Now()
	b.back(stopped)
	b.until("one more", 10*time.Second, func() bool { return b.lines("settle") == 2 })
	if took := time.Since(sent); took < hour-500*time.Millisecond {
		t.Errorf("one more settlement after %s, want none within %s of the last one", took, hour)
	}
	b.until("the payment", 10*time.Second, func() bool { return b.lines(settleOutcome) == 1 && b.g.settlements.running() == 0 })
}

// The caller pays, and no answer was opened: nothing is signed and nothing is followed, whatever the miner committed. The
// other value of settleOnlyAnswered pays the commit.
func TestUnansweredQuestionOfACallerWhoPays(t *testing.T) {
	hi := []chatMessage{{rawContent: []byte(`"hi"`)}}
	for name, ask := range map[string]func(b *settleBench) (*jobResult, error){
		"a flat price": func(b *settleBench) (*jobResult, error) {
			return b.g.jobs.(*networkJobs).quick("hi", 500, 100, "payer", "", 1)
		},
		"a metered price": func(b *settleBench) (*jobResult, error) {
			return b.g.jobs.(*networkJobs).quickMetered("hi", 100, 1, 32, "payer", "", 1)
		},
		"a request": func(b *settleBench) (*jobResult, error) {
			b.g.cfg.freeBudget, b.g.cfg.freeTier, b.g.cfg.paidClient = false, false, "payer"
			_, out := b.g.runDendra(hi, "", "203.0.113.7", "")
			if out.fail == nil || out.fail.http != 504 || out.fail.code != "no_committee_response" {
				b.t.Errorf("the failure is %+v, want 504 no_committee_response", out.fail)
			}
			return out.res, nil
		},
	} {
		for _, onlyAnswered := range []bool{settleOnlyAnswered, false} {
			t.Run(fmt.Sprintf("%s, only answered %v", name, onlyAnswered), func(t *testing.T) {
				b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_TIMEOUT": "1"})
				b.quicken()
				b.silent = true
				b.set("commit", "")
				b.g.jobs.(*networkJobs).onlyAnswered = onlyAnswered
				r, err := ask(b)
				if err != nil || r == nil || r.JID == "" || r.Answer != nil {
					t.Fatalf("%+v, %v; want a job without an answer", r, err)
				}
				time.Sleep(500 * time.Millisecond)
				want := 1
				if onlyAnswered {
					want = 0
				}
				if n := b.lines("settle"); n != want || (r.Settle != nil) != (want == 1) {
					t.Errorf("%d settlements and the outcome %+v, want %d", n, r.Settle, want)
				}
				if files := b.files(); len(files) != 0 || b.g.settlements.running() != 0 {
					t.Errorf("files %v and %d jobs followed", files, b.g.settlements.running())
				}
			})
		}
		t.Run(name+", nobody committed", func(t *testing.T) {
			b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_TIMEOUT": "1"})
			b.quicken()
			b.silent = true
			b.g.jobs.(*networkJobs).onlyAnswered = false
			if r, err := ask(b); err != nil || r == nil || r.JID == "" || r.Answer != nil {
				t.Fatalf("%+v, %v; want a job without an answer", r, err)
			}
			b.until("the end of the job", 5*time.Second, func() bool { return len(b.files()) == 0 && b.g.settlements.running() == 0 })
			if n := b.lines("settle"); n != 0 {
				t.Errorf("%d settlements for a job that no miner committed", n)
			}
		})
	}
}
