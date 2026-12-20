package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func openedJob(t *testing.T, c *cli) string {
	t.Helper()
	for _, line := range crashJournal(t, filepath.Join(c.home, "journal.log")) {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] == "opened" {
			return fields[1]
		}
	}
	t.Fatal("the opening is missing from the journal")
	return ""
}

func askWithOutputFault(t *testing.T, c *cli, f *fakeNet, base []string, out io.Writer, fault func(string)) (int, string) {
	t.Helper()
	serve := settleNetwork(f)
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		serve(w, r)
		if fault != nil && strings.Contains(r.URL.Path, jobsPath+"commit/") {
			fault(openedJob(t, c))
			fault = nil
		}
	})
	var stderr bytes.Buffer
	e := crashEnv(c, out, &stderr, rt)
	if c.terminal {
		e.stdoutTerminal = func() bool { return true }
	}
	code := run(append([]string{"ask", "--max-dndr", "1"}, base...), e)
	return code, stderr.String()
}

func TestAskShowsVerifiedAnswerWhenItsFileCannotBeSaved(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	c.terminal = true
	var out bytes.Buffer
	code, msg := askWithOutputFault(t, c, f, base, &out, func(jid string) {
		if err := os.Mkdir(filepath.Join(c.home, jid+".answer"), 0700); err != nil {
			t.Fatal(err)
		}
	})
	jid := openedJob(t, c)
	obj := jid + "__miner1"
	if f.results[obj] == nil || f.commits[obj].result == "" {
		t.Fatal("the fixture did not produce both an answer and a commitment")
	}
	if code == 0 || f.job(jid).state != "open" || len(f.broadcasts) != 1 ||
		!strings.Contains(out.String(), crashAnswer) || !strings.Contains(msg, "run settle "+jid) {
		t.Fatalf("ask status %d, broadcasts %d, output %q, refusal %q", code, len(f.broadcasts), &out, msg)
	}
	if _, err := os.Stat(filepath.Join(c.home, jid+".delivery.json")); err != nil {
		t.Fatalf("ask did not keep the delivery: %v", err)
	}
	journal := strings.Join(crashJournal(t, filepath.Join(c.home, "journal.log")), "\n") + "\n"
	delete(f.results, obj)
	answerPath := filepath.Join(c.home, jid+".answer")
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	var stderr bytes.Buffer
	balance := f.balance(addr)
	if code := run(args, crashEnv(c, io.Discard, &stderr, settleNetwork(f))); code == 0 ||
		f.job(jid).state != "open" || len(f.broadcasts) != 1 || f.balance(addr) != balance {
		t.Fatalf("settle with the answer path obstructed: status %d, state %s, broadcasts %d, stderr %q",
			code, f.job(jid).state, len(f.broadcasts), &stderr)
	}
	msgBlocked := stderr.String()
	if _, err := os.Stat(filepath.Join(c.home, jid+".delivery.json")); err != nil {
		t.Fatalf("settle did not keep the delivery while the answer path was obstructed: %v", err)
	}
	if err := os.Remove(answerPath); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := run(args, crashEnv(c, io.Discard, &stderr, settleNetwork(f))); code != 0 ||
		f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || 5*udndrPerDNDR-f.balance(addr) != 1800 {
		t.Fatalf("settle after the relay forgot the answer: status %d, state %s, broadcasts %d, stderr %q",
			code, f.job(jid).state, len(f.broadcasts), &stderr)
	}
	if strings.Contains(msg, "with the original relay") {
		t.Fatalf("ask still requires the original relay: %q", msg)
	}
	if !strings.Contains(journal, " "+jid+" verified-terminal miner1\n") {
		t.Fatal("ask did not record the verified answer shown on the terminal")
	}
	if _, err := os.Stat(filepath.Join(c.home, jid+".delivery.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("settle left the delivery file after payment: %v", err)
	}
	out.Reset()
	stderr.Reset()
	if code := run(args, crashEnv(c, &out, &stderr, settleNetwork(f))); code != 0 ||
		len(f.broadcasts) != 2 || 5*udndrPerDNDR-f.balance(addr) != 1800 || !strings.Contains(out.String(), "nothing sent") {
		t.Fatalf("repeat settle: status %d, broadcasts %d, output %q, stderr %q", code, len(f.broadcasts), &out, &stderr)
	}
	if !strings.Contains(msgBlocked, strconv.Quote(answerPath)) || !strings.Contains(msgBlocked, "not a regular file") ||
		!strings.Contains(msgBlocked, "Expected a readable private answer file or no file") ||
		!strings.Contains(msgBlocked, "Move the obstruction aside") || !strings.Contains(msgBlocked, "run settle "+jid) {
		t.Errorf("settle did not explain how to clear the answer path: %q", msgBlocked)
	}
}

func TestAskRequiresSavedAnswerWithRedirectedOutput(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	discarded, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer discarded.Close()
	code, msg := askWithOutputFault(t, c, f, base, discarded, func(jid string) {
		if err := os.Mkdir(filepath.Join(c.home, jid+".answer"), 0700); err != nil {
			t.Fatal(err)
		}
	})
	jid := openedJob(t, c)
	answerPath := filepath.Join(c.home, jid+".answer")
	if code == 0 || len(f.broadcasts) != 1 || !strings.Contains(msg, answerPath) {
		t.Fatalf("ask status %d, broadcasts %d, refusal %q", code, len(f.broadcasts), msg)
	}
	if err := os.Remove(answerPath); err != nil {
		t.Fatal(err)
	}
	obj := jid + "__miner1"
	answer := f.results[obj]
	if answer == nil || f.commits[obj].result == "" {
		t.Fatal("the fixture did not produce both an answer and a commitment")
	}
	delete(f.results, obj)
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	balance := f.balance(addr)
	var out, stderr bytes.Buffer
	refused := func() {
		t.Helper()
		stderr.Reset()
		if code := run(args, crashEnv(c, &out, &stderr, settleNetwork(f))); code == 0 ||
			len(f.broadcasts) != 1 || f.balance(addr) != balance || f.job(jid).state != "open" || out.Len() != 0 ||
			!strings.Contains(stderr.String(), "no answer opened") {
			t.Fatalf("settle without a saved or displayed answer: status %d, broadcasts %d, output %q, stderr %q",
				code, len(f.broadcasts), &out, &stderr)
		}
	}
	refused()
	if !strings.Contains(msg, "Standard output is not a terminal") || !strings.Contains(msg, "with the original relay") {
		t.Errorf("ask did not explain how to recover a redirected answer: %q", msg)
	}
	j := journal{path: filepath.Join(c.home, "journal.log"), now: time.Now}
	if err := j.note(jid, "verified", "miner1"); err != nil {
		t.Fatal(err)
	}
	refused()
	f.results[obj] = answer
	stderr.Reset()
	if code := run(args, crashEnv(c, &out, &stderr, settleNetwork(f))); code != 0 ||
		len(f.broadcasts) != 2 || 5*udndrPerDNDR-f.balance(addr) != 1800 || f.job(jid).state != "open+paid" ||
		!strings.Contains(out.String(), crashAnswer) {
		t.Fatalf("settle after recovering the answer: status %d, broadcasts %d, output %q, stderr %q",
			code, len(f.broadcasts), &out, &stderr)
	}
	assertPrivateAnswer(t, c.home, jid)
}

type failedAnswerOutput struct{}

func (failedAnswerOutput) Write([]byte) (int, error) { return 0, errors.New("output disk is full") }

func TestAskCannotAuthorizeSettlementWhenSavingAndPrintingFail(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	c.terminal = true
	code, msg := askWithOutputFault(t, c, f, base, failedAnswerOutput{}, func(jid string) {
		if err := os.Mkdir(filepath.Join(c.home, jid+".answer"), 0700); err != nil {
			t.Fatal(err)
		}
	})
	jid := openedJob(t, c)
	if code == 0 || f.job(jid).state != "open" || len(f.broadcasts) != 1 || !strings.Contains(msg, "output disk is full") {
		t.Fatalf("ask status %d, state %s, broadcasts %d, refusal %q", code, f.job(jid).state, len(f.broadcasts), msg)
	}
	if err := os.Remove(filepath.Join(c.home, jid+".answer")); err != nil {
		t.Fatal(err)
	}
	obj := jid + "__miner1"
	answer := f.results[obj]
	if answer == nil || f.commits[obj].result == "" {
		t.Fatal("the fixture did not produce both an answer and a commitment")
	}
	delete(f.results, obj)
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	var out, stderr bytes.Buffer
	balance := f.balance(addr)
	if code := run(args, crashEnv(c, &out, &stderr, settleNetwork(f))); code == 0 ||
		f.job(jid).state != "open" || len(f.broadcasts) != 1 || f.balance(addr) != balance ||
		out.Len() != 0 || !strings.Contains(stderr.String(), "no answer opened") {
		t.Fatalf("settle without a saved or shown answer: status %d, broadcasts %d, output %q, stderr %q",
			code, len(f.broadcasts), &out, &stderr)
	}
	f.results[obj] = answer
	stderr.Reset()
	if code := run(args, crashEnv(c, &out, &stderr, settleNetwork(f))); code != 0 ||
		f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || 5*udndrPerDNDR-f.balance(addr) != 1800 ||
		!strings.Contains(out.String(), crashAnswer) {
		t.Fatalf("settle after recovering the answer: status %d, broadcasts %d, output %q, stderr %q",
			code, len(f.broadcasts), &out, &stderr)
	}
}

func TestAskSettlesDespiteAnAnswerOutputError(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	code, msg := askWithOutputFault(t, c, f, base, failedAnswerOutput{}, nil)
	jid := openedJob(t, c)
	assertPrivateAnswer(t, c.home, jid)
	spent := 5*udndrPerDNDR - f.balance(addr)
	if code == 0 || f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || spent != 1800 ||
		!strings.Contains(msg, "output disk is full") || !strings.Contains(msg, jid+".answer") ||
		!strings.Contains(msg, "settle "+jid) {
		t.Fatalf("ask status %d, state %s, broadcasts %d, spent %d, refusal %q", code, f.job(jid).state, len(f.broadcasts), spent, msg)
	}
}

func TestAskSurvivesClosedStdout(t *testing.T) {
	const child = "closed-answer-stdout"
	if flag.Arg(0) == child {
		c, f, _, base := crashDevice(t)
		code, msg := askWithOutputFault(t, c, f, base, os.Stdout, nil)
		jid := openedJob(t, c)
		if code == 0 || f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || !strings.Contains(msg, "settle "+jid) {
			fmt.Fprintf(os.Stderr, "ask status %d, state %s, broadcasts %d, refusal %q\n", code, f.job(jid).state, len(f.broadcasts), msg)
			os.Exit(1)
		}
		os.Exit(0)
	}
	t.Setenv("TMPDIR", t.TempDir())
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer write.Close()
	if err := read.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAskSurvivesClosedStdout$", "--", child)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = write, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ask with a closed stdout pipe: %v, stderr %q", err, &stderr)
	}
}

func TestAskExplainsJournalFailureAfterSavingTheAnswer(t *testing.T) {
	c, f, _, base := crashDevice(t)
	path := filepath.Join(c.home, "journal.log")
	code, msg := askWithOutputFault(t, c, f, base, io.Discard, func(string) {
		if err := os.Rename(path, path+".intact"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".intact", path); err != nil {
		t.Fatal(err)
	}
	jid := openedJob(t, c)
	assertPrivateAnswer(t, c.home, jid)
	if code == 0 || len(f.broadcasts) != 1 || !strings.Contains(msg, "step verified") ||
		!strings.Contains(msg, "answer was saved") || !strings.Contains(msg, jid+".answer") ||
		!strings.Contains(msg, "run settle "+jid) {
		t.Fatalf("ask status %d, broadcasts %d, refusal %q", code, len(f.broadcasts), msg)
	}
	var out, stderr bytes.Buffer
	args := append(append([]string{"settle"}, base...), jid)
	if code := run(args, crashEnv(c, &out, &stderr, settleNetwork(f))); code != 0 ||
		f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || !strings.Contains(out.String(), crashAnswer) {
		t.Fatalf("settle after journal repair: status %d, answer %q, stderr %q", code, &out, &stderr)
	}
}

func TestSettleExplainsExpiryWhenNoDepositWasTaken(t *testing.T) {
	for _, reason := range []string{"relay refusal", "process killed before deposit"} {
		t.Run(reason, func(t *testing.T) {
			c, f, _, base := crashDevice(t)
			var jid string
			if reason == "relay refusal" {
				f.relayRefuse = "relay full"
				code, msg := askWithOutputFault(t, c, f, base, io.Discard, nil)
				if code == 0 || !strings.Contains(msg, "no deposit was confirmed") {
					t.Fatalf("ask status %d, refusal %q", code, msg)
				}
				jid = openedJob(t, c)
				if len(f.posts) != 3 {
					t.Fatalf("expected three refused attempts, got %d", len(f.posts))
				}
			} else {
				jid, _ = killDeviceAt(t, c, f, "delivery-prepared", base)
				if len(f.posts) != 0 {
					t.Fatal("a deposit left before the process was killed")
				}
			}
			if len(f.results) != 0 || len(f.commits) != 0 {
				t.Fatal("the relay took a deposit")
			}
			var stderr bytes.Buffer
			args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
			serve := settleNetwork(f)
			rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.Contains(r.URL.Path, txRoute+"/") {
					hash := filepath.Base(r.URL.Path)
					if tx, found := f.txs[hash]; found {
						jsonOut(w, http.StatusOK, map[string]any{"tx_response": map[string]any{
							"txhash": hash, "code": tx.code, "height": tx.height,
						}})
						return
					}
				}
				serve(w, r)
			})
			code := run(args, crashEnv(c, io.Discard, &stderr, rt))
			msg := stderr.String()
			if code == 0 || len(f.broadcasts) != 1 || f.job(jid).state != "open" ||
				!strings.Contains(msg, "expiry") || !strings.Contains(msg, "opening block 101") ||
				!strings.Contains(msg, "job_expiry_blocks") || !strings.Contains(msg, "1000 udndr") ||
				!strings.Contains(msg, "transaction fees") || !strings.Contains(msg, "payable commitment") ||
				!strings.Contains(msg, "get-job "+jid) {
				t.Fatalf("settle status %d, broadcasts %d, refusal %q", code, len(f.broadcasts), msg)
			}
		})
	}
}

func TestSettleRemovesDeliveryLeftByAnInterruptedAnswerSave(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "verified", base)
	journal := filepath.Join(c.home, "journal.log")
	lines := crashJournal(t, journal)
	if !strings.Contains(lines[len(lines)-1], jid+" verified ") {
		t.Fatal("the last line should record verification")
	}
	if err := os.WriteFile(journal, []byte(strings.Join(lines[:len(lines)-1], "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	delivery := filepath.Join(c.home, jid+".delivery.json")
	if err := os.WriteFile(delivery, []byte("leftover delivery"), 0600); err != nil {
		t.Fatal(err)
	}
	serve := settleNetwork(f)
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, txRoute) {
			if _, err := os.Stat(delivery); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the settlement reached the node with the delivery still on disk: %v", err)
			}
		}
		serve(w, r)
	})
	args := append(append([]string{"settle"}, base...), jid)
	for range 2 {
		var out, stderr bytes.Buffer
		code := run(args, crashEnv(c, &out, &stderr, rt))
		if code != 0 || !strings.Contains(out.String(), crashAnswer) || f.job(jid).state != "open+paid" {
			t.Fatalf("settle status %d, state %s, answer %q, stderr %q", code, f.job(jid).state, &out, &stderr)
		}
	}
	if _, err := os.Stat(delivery); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the delivery remains after settlement: %v", err)
	}
	if spent := 5*udndrPerDNDR - f.balance(addr); spent != 1800 || len(f.broadcasts) != 2 {
		t.Fatalf("recovery spent %d with %d broadcasts", spent, len(f.broadcasts))
	}
}

func TestSettleRejectsDeliveryPreparedBeforeOpening(t *testing.T) {
	d, _ := recoveryDevice(t, 5)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "broadcast")
	for _, entry := range [][2]string{{"delivery-prepared", "miner1"}, {"opened", "fee_udndr=1"}} {
		if err := d.journal.note(firstJob, entry[0], entry[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.journal.settlement(firstJob); err == nil || !strings.Contains(err.Error(), "opened=false") {
		t.Fatalf("expected a refusal for preparation before the confirmed opening, got %v", err)
	}
}

func TestSettleAllowsNineMinutesByDefault(t *testing.T) {
	c, f, _, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "verified", base)
	serve := settleNetwork(f)
	var deadline time.Time
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if deadline.IsZero() {
			deadline, _ = r.Context().Deadline()
		}
		serve(w, r)
	})
	var stderr bytes.Buffer
	args := append(append([]string{"settle"}, base...), jid)
	start := time.Now()
	if code := run(args, crashEnv(c, io.Discard, &stderr, rt)); code != 0 {
		t.Fatalf("settle status %d, stderr %q", code, &stderr)
	}
	if allowed := deadline.Sub(start); allowed < 9*time.Minute || allowed > 9*time.Minute+5*time.Second {
		t.Fatalf("settle deadline is %s after command start, expected nine minutes", allowed)
	}
}
