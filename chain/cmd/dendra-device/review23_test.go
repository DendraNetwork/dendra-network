package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

func TestJournalRepairInAnEditor(t *testing.T) {
	for _, tc := range []struct{ name, ending string }{{"empty line", "\r\n\r\n"}, {"missing newline", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := recoveryDevice(t, 5)
			j := d.journal
			noteRecoveryOpening(t, j, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "opened")
			lines, err := j.lines()
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Join(lines, "\r\n")
			if err := os.WriteFile(j.path, []byte(edited+tc.ending), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.ending == "" {
				_, err := d.resolveEarlier(t.Context())
				if err == nil || !strings.Contains(err.Error(), "restore the final newline") || !strings.Contains(err.Error(), j.path) {
					t.Fatalf("refusal without an editor repair: %v", err)
				}
				if err := os.WriteFile(j.path, []byte(edited+"\r\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if h, err := j.settlement(firstJob); err != nil || !h.opened {
				t.Fatalf("settlement after following the repair: %v", err)
			}
		})
	}
}

func TestAskDoesNotDeliverWhenRecoveryCannotBeSaved(t *testing.T) {
	c, f, _, base := crashDevice(t)
	var jid string
	var stdout, stderr bytes.Buffer
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			r.Body = http.NoBody
		}
		if strings.Contains(r.URL.Path, jobsPath+"assigned_committee/") && jid == "" {
			jid = filepath.Base(r.URL.Path)
			// Block the rename while leaving the journal writable, even when running as root.
			if err := os.Mkdir(filepath.Join(c.home, jid+".delivery.json"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		f.serve(w, r)
	})
	e := crashEnv(c, &stdout, &stderr, rt)
	if code := run(append([]string{"ask", "--max-dndr", "1"}, base...), e); code == 0 || jid == "" ||
		f.job(jid) == nil || !strings.Contains(stderr.String(), jid) {
		t.Fatalf("ask: status %d, job %q, stderr %q", code, jid, &stderr)
	}
	if len(f.posts) != 0 {
		t.Fatal("the relay received a prompt whose session could not be saved")
	}
	before := len(f.broadcasts)
	stderr.Reset()
	if code := run(append(append([]string{"settle"}, base...), jid), e); code == 0 ||
		!strings.Contains(stderr.String(), "chain's expiry rule") || len(f.broadcasts) != before {
		t.Fatalf("settle for undelivered job: status %d, stderr %q", code, &stderr)
	}
}

func TestSettleRefusesAnUnverifiedDelivery(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	f.answerMode = "wrongkey"
	jid, _ := killDeviceAt(t, c, f, "delivered", base)
	var stdout, stderr bytes.Buffer
	e := crashEnv(c, &stdout, &stderr, settleNetwork(f))
	balance, before := f.balance(addr), len(f.broadcasts)
	if code := run(append(append([]string{"settle"}, base...), jid), e); code == 0 ||
		!strings.Contains(stderr.String(), "no answer opened") || stdout.Len() != 0 ||
		f.job(jid).state != "open" || f.balance(addr) != balance || len(f.broadcasts) != before {
		t.Fatalf("unverified settlement: status %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
}

func TestSettleProtectsSavedAnswer(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "opened")
	if err := d.journal.note(firstJob, "delivered", "miner1"); err != nil {
		t.Fatal(err)
	}
	path := d.journal.jobFile(firstJob, ".answer")
	for _, tc := range []struct {
		name, data, want string
		mode             os.FileMode
	}{
		{"empty", "", "empty or too large", 0600},
		{"public", "private answer", "chmod 600", 0644},
		{"link", "private answer", "not a regular file", 0600},
		{"terminal", "\x1b[2Jowned", "", 0600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && (tc.name == "public" || tc.name == "link") {
				t.Skip("requires Unix permissions")
			}
			writePath := path
			if tc.name == "link" {
				writePath = filepath.Join(t.TempDir(), "target")
			}
			if err := os.WriteFile(writePath, []byte(tc.data), tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(writePath, tc.mode); err != nil {
				t.Fatal(err)
			}
			if tc.name == "link" {
				if err := os.Symlink(writePath, path); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { os.Remove(path) })
			recoveryHook(d, f, func(w http.ResponseWriter, _ *http.Request, _ *fakeNet) bool {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return true
			})
			var out bytes.Buffer
			err := d.resumeSettlement(t.Context(), firstJob, "", &out)
			if tc.want == "" {
				if got := out.String(); got != safeText(tc.data)+"\n" || strings.ContainsRune(got, '\x1b') {
					t.Fatalf("unsafe or missing saved answer: %q", got)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
				t.Fatalf("unsafe saved answer read: output %q, error %v", &out, err)
			}
			if len(f.broadcasts) != 0 {
				t.Fatal("sent a transaction with an unreachable node")
			}
		})
	}
}

func TestSavedDeliveryRequiresJournalAndSession(t *testing.T) {
	d, _ := recoveryDevice(t, 5)
	for _, tc := range []struct {
		name, body, want string
	}{
		{"wrong miner", `{"Members":["miner2"],"Delivered":["miner2"],"Sessions":{"miner2":{"Key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","PromptNonce":"AAAAAAAAAAAAAAAA"}}}`, "does not match the journal"},
		{"short key", `{"Members":["miner1"],"Delivered":["miner1"],"Sessions":{"miner1":{"Key":"AA==","PromptNonce":"AAAAAAAAAAAAAAAA"}}}`, "no usable session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := d.journal.saveJobFile(firstJob, ".delivery.json", []byte(tc.body)); err != nil {
				t.Fatal(err)
			}
			if _, err := d.journal.readDelivery(firstJob, "miner1"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("read invalid delivery: %v", err)
			}
		})
	}
}

func TestSettleRetainsDeliveryWhenAnswerCannotBeSaved(t *testing.T) {
	c, f, _, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "delivered", base)
	delivery := filepath.Join(c.home, jid+".delivery.json")
	answer := filepath.Join(c.home, jid+".answer")
	var stdout, stderr bytes.Buffer
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			r.Body = http.NoBody
		}
		f.serve(w, r)
		if w.(*httptest.ResponseRecorder).Code == http.StatusOK && strings.Contains(r.URL.Path, jobsPath+"commit/") {
			if err := os.Mkdir(answer, 0700); err != nil {
				t.Fatal(err)
			}
		}
	})
	args := append(append([]string{"settle"}, base...), jid)
	before := len(f.broadcasts)
	if code := run(args, crashEnv(c, &stdout, &stderr, rt)); code == 0 || !strings.Contains(stderr.String(), "restore write access") ||
		!strings.Contains(stderr.String(), "settle "+jid) || stdout.Len() != 0 || len(f.broadcasts) != before {
		t.Fatalf("settle with blocked answer file: status %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
	if _, err := os.Stat(delivery); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(answer); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	normal := settleNetwork(f)
	if code := run(args, crashEnv(c, &stdout, &stderr, normal)); code != 0 ||
		!strings.Contains(stdout.String(), crashAnswer) || f.job(jid).state != "open+paid" {
		t.Fatalf("settle after repair: status %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
	assertPrivateAnswer(t, c.home, jid)
	if _, err := os.Stat(delivery); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delivery sessions remain after the answer was saved: %v", err)
	}
}

func TestSettleRecoversAnAnswerSavedBeforeJournalWrite(t *testing.T) {
	c, f, _, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "verified", base)
	path := filepath.Join(c.home, "journal.log")
	lines := crashJournal(t, path)
	if !strings.Contains(lines[len(lines)-1], jid+" verified ") {
		t.Fatal("the last journal entry does not record verification")
	}
	// Reproduce the disk state just before appending the verification entry.
	if err := os.WriteFile(path, []byte(strings.Join(lines[:len(lines)-1], "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.home, jid+".delivery.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the delivery remains after the answer was saved: %v", err)
	}
	var stdout, stderr bytes.Buffer
	serve := settleNetwork(f)
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, txRoute) {
			history := strings.Join(crashJournal(t, path), "\n")
			if !strings.Contains(history, jid+" verified saved answer") {
				t.Error("settlement sent before recovering the verification entry")
			}
		}
		serve(w, r)
	})
	args := append(append([]string{"settle"}, base...), jid)
	if code := run(args, crashEnv(c, &stdout, &stderr, rt)); code != 0 ||
		!strings.Contains(stdout.String(), crashAnswer) || f.job(jid).state != "open+paid" {
		t.Fatalf("settle from the saved answer: status %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
}

func settleNetwork(f *fakeNet) memoryTransport {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			r.Body = http.NoBody
		}
		f.serve(w, r)
	}
}

func TestSavedJobFileReplacesTheDirectoryEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix symlinks")
	}
	d, _ := recoveryDevice(t, 5)
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("prior file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, d.journal.jobFile(firstJob, ".answer")); err != nil {
		t.Fatal(err)
	}
	if err := d.journal.saveJobFile(firstJob, ".answer", []byte("verified answer")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "prior file" {
		t.Fatalf("publishing followed the symlink: %q, %v", got, err)
	}
	if got, err := d.journal.readJobFile(firstJob, ".answer"); err != nil || string(got) != "verified answer" {
		t.Fatalf("publishing did not replace the entry: %q, %v", got, err)
	}
}

type failingJobFileSync struct {
	bytes.Buffer
	err    error
	closed bool
}

func (f *failingJobFileSync) Sync() error { return f.err }

func (f *failingJobFileSync) Close() error {
	f.closed = true
	return nil
}

func TestSavedJobFileReportsSyncFailure(t *testing.T) {
	syncErr := errors.New("sync failed")
	f := &failingJobFileSync{err: syncErr}
	if err := writeJobFile(f, []byte("verified answer")); !errors.Is(err, syncErr) ||
		f.String() != "verified answer" || !f.closed {
		t.Fatalf("write: error %v, contents %q, closed %t", err, f.String(), f.closed)
	}
}

func TestOpeningIndexDoesNotDiscardAForeignJobFoundOnRecheck(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	other, err := addressOf(secp256k1.GenPrivKey())
	if err != nil {
		t.Fatal(err)
	}
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	d.key = key
	raw, hash := signedOpening(t, key, nextJob, 4)
	pending := strings.Repeat("A", 64)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local", pending, 4, "broadcast")
	before := lastRecoveryLine(t, d.journal)
	index := openingIndex(key, raw, hash)
	reads := 0
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
		if r.URL.Path == jobsPath+"job/"+firstJob {
			reads++
			if reads == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return true
			}
			jsonOut(w, http.StatusOK, map[string]any{"job": map[string]any{
				"job_id": firstJob, "client": other, "model_id": "text", "fee": 1, "state": "open",
			}})
			return true
		}
		return index(w, r, f)
	})
	pin, err := d.resolveEarlier(t.Context())
	if err == nil || pin != nil || reads != 2 || lastRecoveryLine(t, d.journal) != before ||
		!strings.Contains(err.Error(), other) {
		t.Fatalf("the other key's opening was not preserved: pin %v, error %v, reads %d", pin, err, reads)
	}
}

func TestSettleExplainsRecoveryObstacles(t *testing.T) {
	t.Run("file mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires Unix permissions")
		}
		d, f := recoveryDevice(t, 5)
		noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "opened")
		if err := d.journal.note(firstJob, "delivered", "miner1"); err != nil {
			t.Fatal(err)
		}
		path := d.journal.jobFile(firstJob, ".delivery.json")
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		err := d.resumeSettlement(t.Context(), firstJob, "", io.Discard)
		if err == nil || strings.Count(err.Error(), path) != 1 || strings.Count(err.Error(), "mode 644") != 1 ||
			strings.Count(err.Error(), "chmod 600") != 1 || strings.Count(err.Error(), "retry settle "+firstJob) != 1 ||
			strings.Contains(err.Error(), "expiry rule") || len(f.broadcasts) != 0 {
			t.Fatalf("no repair advice for a private file: %v", err)
		}
	})
	t.Run("response unavailable", func(t *testing.T) {
		d, f := recoveryDevice(t, 5)
		d.relay = &relay{base: "http://127.0.0.1/relay", http: &http.Client{Transport: settleNetwork(f)}}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, err := d.recoverAnswer(ctx, firstJob, "text", keptDelivery{Members: []string{"miner1"}, Delivered: []string{"miner1"}})
		if err == nil || !strings.Contains(err.Error(), "--timeout") || !strings.Contains(err.Error(), "original relay") ||
			!strings.Contains(err.Error(), "retention") || len(f.broadcasts) != 0 {
			t.Fatalf("no recovery advice for an unavailable response: %v", err)
		}
	})
}
