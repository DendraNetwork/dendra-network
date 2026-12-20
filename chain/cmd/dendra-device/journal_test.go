package main

// The journal is the memory of the escrows, so it fails closed: a line that cannot be written stops
// the run. Before a signature or a send nothing leaves; after one the run ends with a clear error and
// signs and sends nothing more (the entry stays as the journal last showed it, which is pending).

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// breakJournal makes the next write of the journal fail: the file is made read-only, or, when it does
// not exist yet, its directory. It skips the test for an account that can write anyway (root).
func breakJournal(t *testing.T, r *rig) {
	t.Helper()
	jp := r.d.journal.path
	dir := filepath.Dir(jp)
	t.Cleanup(func() { os.Chmod(dir, 0o700); os.Chmod(jp, 0o600) })
	if _, err := os.Stat(jp); err == nil {
		if err := os.Chmod(jp, 0o400); err != nil {
			t.Fatal(err)
		}
		if f, err := os.OpenFile(jp, os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			f.Close()
			t.Skip("this account can write a read-only file")
		}
		return
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if f, err := os.OpenFile(jp, os.O_WRONLY|os.O_CREATE, 0o600); err == nil {
		f.Close()
		os.Remove(jp)
		t.Skip("this account can write in a read-only directory")
	}
}

// sendCounter counts what leaves the client for the outside: transactions broadcast and prompts
// deposited with the relay.
type sendCounter struct{ txs, deposits, all atomic.Int64 }

func (c *sendCounter) pair() [2]int64 { return [2]int64{c.txs.Load(), c.deposits.Load()} }

func countSends(r *rig) *sendCounter {
	c := &sendCounter{}
	wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
		c.all.Add(1)
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/rest/cosmos/tx/v1beta1/txs":
			c.txs.Add(1)
		case req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/relay/req"):
			c.deposits.Add(1)
		}
		return false
	})
	return c
}

func journalLines(r *rig) int { return strings.Count(r.journalText(), "\n") }

// openAQuick is openA with a short wait for the opening to show: the run that leaves it pending.
func openAQuick(t *testing.T, r *rig) []pendingTx {
	t.Helper()
	f := r.f
	f.mu.Lock()
	f.holdBlocks, f.dropReply = true, true
	f.mu.Unlock()
	o := fastOptions("q")
	o.TxWait = 150 * time.Millisecond
	r.d.ask(t.Context(), o)
	f.mu.Lock()
	held := f.mempool
	f.mempool = nil
	f.holdBlocks = false
	f.mu.Unlock()
	if len(held) != 1 {
		t.Fatalf("%d openings held", len(held))
	}
	return held
}

type journalCase struct {
	name  string
	want  string                  // a journal line the honest run of the case must write
	setup func(t *testing.T) *rig // everything that happens before the run under test
}

func journalCases() []journalCase {
	fast := func(f *fakeNet) {}
	return []journalCase{
		{"honest", " settled ", func(t *testing.T) *rig { return newRig(t, 100, fast) }},
		{"refused at check", " refused-at-check ", func(t *testing.T) *rig {
			return newRig(t, 100, func(f *fakeNet) {
				f.holdBlocks = true
				f.lieAtCheck = func(settle bool) bool { return !settle }
			})
		}},
		{"opening fate unknown", " open-unknown ", func(t *testing.T) *rig {
			return newRig(t, 100, func(f *fakeNet) { f.holdBlocks, f.dropReply = true, true })
		}},
		{"opening failed in its block", " failed-in-block ", func(t *testing.T) *rig {
			r := newRig(t, 100, nil)
			f := r.f
			f.mu.Lock()
			f.onRequest = func() { // the account is left with the fee and not the escrow when the block comes
				if f.restPaths[len(f.restPaths)-1] == "/cosmos/tx/v1beta1/txs" {
					f.accts[r.d.addr].bal = 500
				}
			}
			f.mu.Unlock()
			return r
		}},
		{"opening not signed", " open-failed ", func(t *testing.T) *rig {
			r := newRig(t, 100, nil)
			wrap(r, func(w http.ResponseWriter, req *http.Request, body []byte, inner http.Handler) bool {
				if req.URL.Path == "/rest/cosmos/tx/v1beta1/simulate" {
					w.WriteHeader(500)
					return true
				}
				return false
			})
			return r
		}},
		{"no answer verified", " unverified ", func(t *testing.T) *rig {
			return newRig(t, 10, func(f *fakeNet) { f.answerMode = "nocommit" })
		}},
		{"settlement fails in its block", " settle-pending ", func(t *testing.T) *rig {
			return newRig(t, 100, func(f *fakeNet) { f.settleFailsTx = true })
		}},
		{"earlier opening still pending", " open-released ", func(t *testing.T) *rig {
			r := newRig(t, 100, nil)
			openAQuick(t, r)
			return r
		}},
		{"earlier opening landed", " opened ", func(t *testing.T) *rig {
			r := newRig(t, 100, nil)
			held := openAQuick(t, r)
			r.f.mu.Lock()
			r.f.mempool = append(r.f.mempool, held...)
			r.f.mine()
			r.f.mu.Unlock()
			return r
		}},
	}
}

// breakNow makes the journal unwritable from the write that is being made: the file is made
// read-only, or its directory when the file does not exist yet.
func breakNow(r *rig) {
	jp := r.d.journal.path
	if _, err := os.Stat(jp); err == nil {
		os.Chmod(jp, 0o400)
	} else {
		os.Chmod(filepath.Dir(jp), 0o500)
	}
}

func mendNow(r *rig) {
	jp := r.d.journal.path
	os.Chmod(filepath.Dir(jp), 0o700)
	os.Chmod(jp, 0o600)
}

// For each case, a run with an honest journal says where the client writes. Then, for each of those
// writes, a run where that write fails (and stays failed, or is mended at once: the run must not go on
// because a later write works): the run ends with the journal's error, and from the moment of the
// failed write it has sent nothing and asked nothing, so nothing is signed, deposited or read on after it.
func TestAskStopsWhenTheJournalCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	for _, c := range journalCases() {
		t.Run(c.name, func(t *testing.T) {
			opts := fastOptions("q")
			opts.TxWait = 400 * time.Millisecond
			// the reference run
			r := c.setup(t)
			writes := 0
			r.d.journal.now = func() time.Time { writes++; return time.Now() }
			before := journalLines(r)
			r.d.ask(t.Context(), opts)
			if c.want != "" && !strings.Contains(r.journalText(), c.want) {
				t.Fatalf("the honest run did not write %q:\n%s", c.want, r.journalText())
			}
			if writes < 2 || journalLines(r)-before != writes {
				t.Fatalf("%d writes, %d lines", writes, journalLines(r)-before)
			}
			for _, mend := range []bool{false, true} {
				for k := 1; k <= writes; k++ {
					r := c.setup(t)
					t.Cleanup(func() { mendNow(r) })
					cnt := countSends(r)
					before := journalLines(r)
					n := 0
					var atFailure int64 = -1
					r.d.journal.now = func() time.Time {
						switch n++; {
						case n == k:
							atFailure = cnt.all.Load()
							breakNow(r)
						case n == k+1 && mend:
							mendNow(r)
						}
						return time.Now()
					}
					_, err := r.d.ask(t.Context(), opts)
					if err == nil || !strings.Contains(err.Error(), "journal cannot be written") {
						t.Fatalf("mend=%v: write %d of %d fails: the run ended with %v", mend, k, writes, err)
					}
					if after := cnt.all.Load(); after != atFailure {
						t.Fatalf("mend=%v: write %d of %d fails: %d requests were made after it (sent %v)\n%s", mend, k, writes, after-atFailure, cnt.pair(), r.journalText())
					}
					if got := journalLines(r) - before; got != k-1 {
						t.Fatalf("mend=%v: write %d fails: %d lines were written, %d expected", mend, k, got, k-1)
					}
				}
			}
		})
	}
}

// Once a write has failed, signAndSend signs nothing, whoever asks (the guard is not only the callers').
func TestSignAndSendSignsNothingAfterAJournalFailure(t *testing.T) {
	r := newRig(t, 100, nil)
	cnt := countSends(r)
	r.d.jerr = errors.New("the journal cannot be written (test)")
	st, err := r.d.signAndSend(t.Context(), "devx", "open", nil, "", 1_000_000, nil, true)
	if err == nil || st.Attempted || cnt.pair() != [2]int64{} || r.f.accepted != 0 {
		t.Fatalf("err %v attempted %v sent %v", err, st.Attempted, cnt.pair())
	}
}

// resolveEarlier writes its proofs and marks before anything is signed: a write that fails stops the
// run there, nothing is sent, and the journal is as it was.
func TestResolveEarlierStopsWhenItCannotWriteWhatItReads(t *testing.T) {
	// the node shows an earlier opening landed
	landed := func(t *testing.T) (*rig, string) {
		r := newRig(t, 100, nil)
		held := openAQuick(t, r)
		r.f.mu.Lock()
		r.f.mempool = append(r.f.mempool, held...)
		r.f.mine()
		r.f.mu.Unlock()
		return r, " opened "
	}
	// the transaction of an earlier opening failed in its block, the job was not made
	failed := func(t *testing.T) (*rig, string) {
		r := newRig(t, 100, nil)
		held := openAQuick(t, r)
		r.f.mu.Lock()
		r.f.accts[r.d.addr].bal = 500
		r.f.mempool = append(r.f.mempool, held...)
		r.f.mine()
		r.f.mu.Unlock()
		return r, " failed-in-block "
	}
	// an opening is pending and the node shows nothing: it is marked released
	marked := func(t *testing.T) (*rig, string) {
		r := newRig(t, 100, nil)
		openAQuick(t, r)
		return r, " open-released "
	}
	// two openings at one sequence, one of them known to be included
	abandoned := func(t *testing.T) (*rig, string) {
		r := newRig(t, 100, nil)
		ts := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00")
		j := ts + " devx open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400 limit=50\n" + ts + " devx opened fee_udndr=1000\n" +
			ts + " devy open-signed tx=" + strings.Repeat("CD", 32) + " seq=0 fee_udndr=400 limit=50\n"
		if err := os.WriteFile(r.d.journal.path, []byte(j), 0o600); err != nil {
			t.Fatal(err)
		}
		r.f.mu.Lock()
		r.f.accts[r.d.addr].seq = 1
		r.f.mu.Unlock()
		return r, " open-abandoned "
	}
	for name, mk := range map[string]func(*testing.T) (*rig, string){"opened": landed, "failed in block": failed, "released": marked, "abandoned": abandoned} {
		t.Run(name, func(t *testing.T) {
			r, step := mk(t)
			r.d.journal.now = time.Now
			// the reference: the line is written
			text := r.journalText()
			if _, err := r.d.resolveEarlier(t.Context()); err != nil || !strings.Contains(r.journalText()[len(text):], step) {
				t.Fatalf("honest journal: %v\n%s", err, r.journalText())
			}
			// the same with the journal broken
			r2, _ := mk(t)
			r2.d.journal.now = time.Now
			breakJournal(t, r2)
			cnt2 := countSends(r2)
			before := r2.journalText()
			_, err := r2.d.resolveEarlier(t.Context())
			if err == nil || !strings.Contains(err.Error(), "journal cannot be written") || r2.journalText() != before || cnt2.pair() != [2]int64{} {
				t.Fatalf("%s: err %v, sent %v, journal changed %v", name, err, cnt2.pair(), r2.journalText() != before)
			}
		})
	}
}
