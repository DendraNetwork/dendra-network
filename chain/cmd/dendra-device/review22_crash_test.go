package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const crashInfoURL = "http://127.0.0.1/network-info.txt"
const crashAnswer = "answer from miner1 to: crash probe"

type crashRequest struct {
	Method, URL string
	Header      http.Header
	Body        []byte
}

type crashResponse struct {
	Status int
	Body   []byte
}

func crashEnv(c *cli, stdout, stderr io.Writer, transport http.RoundTripper) *env {
	return &env{
		configDir: c.configDir, stdin: strings.NewReader("crash probe"), stdout: stdout, stderr: stderr,
		getenv: func(string) string { return "" }, now: time.Now, httpClient: &http.Client{Transport: transport},
		isTerminal: func() bool { return false }, stdinTerminal: func() bool { return false },
	}
}

// The child runs the command with real files and locks. Its transport passes HTTP messages
// over pipes to the parent's fake network so the crash test also works in a socketless sandbox.
func TestDeviceCrashChild(t *testing.T) {
	args := flag.Args()
	if len(args) < 3 || args[0] != "device-crash-child" {
		t.Skip("child process only")
	}
	out, err := os.Create(args[1])
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	enc, dec := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	rt := transportFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			defer r.Body.Close()
			var err error
			body, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
		}
		if err := enc.Encode(crashRequest{r.Method, r.URL.String(), r.Header, body}); err != nil {
			return nil, err
		}
		var reply crashResponse
		if err := dec.Decode(&reply); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: reply.Status, Body: io.NopCloser(bytes.NewReader(reply.Body))}, nil
	})
	c := &cli{home: filepath.Join(filepath.Dir(args[1]), "home")}
	if code := run(args[2:], crashEnv(c, out, os.Stderr, rt)); code != 0 {
		t.Fatalf("ask exited with %d before the crash", code)
	}
}

func crashJournal(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

func killDeviceAt(t *testing.T, c *cli, f *fakeNet, step string, base []string) (jid, output string) {
	t.Helper()
	journal := filepath.Join(c.home, "journal.log")
	out := filepath.Join(filepath.Dir(c.home), "before-kill")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	args := []string{"-test.run=^TestDeviceCrashChild$", "--", "device-crash-child", out, "ask", "--max-dndr", "1"}
	cmd := exec.CommandContext(ctx, os.Args[0], append(args, base...)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	requests, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	enc, dec := json.NewEncoder(in), json.NewDecoder(requests)
	for {
		var msg crashRequest
		if err := dec.Decode(&msg); err != nil {
			cmd.Wait()
			waited = true
			t.Fatalf("child did not reach %s: %v\n%s", step, err, &stderr)
		}
		for _, line := range crashJournal(t, journal) {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[2] == step {
				jid = fields[1]
				break
			}
		}
		if jid != "" {
			break
		}
		req := httptest.NewRequest(msg.Method, msg.URL, bytes.NewReader(msg.Body))
		req.Header = msg.Header
		rec := httptest.NewRecorder()
		f.serve(rec, req)
		if step == "deposit" && msg.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/relay/req/") {
			if rec.Code != http.StatusOK {
				t.Fatalf("the relay did not accept the deposit: %d", rec.Code)
			}
			jid, _, _ = strings.Cut(filepath.Base(req.URL.Path), "__")
			break // The client has not received the relay's reply.
		}
		if err := enc.Encode(crashResponse{rec.Code, rec.Body.Bytes()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if _, ok := err.(*exec.ExitError); !ok {
		t.Fatalf("child was not killed: %v", err)
	}
	printed, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return jid, string(printed)
}

func crashDevice(t *testing.T) (*cli, *fakeNet, string, []string) {
	t.Helper()
	c := newCLI(t)
	if code := c.run("", append([]string{"init", "--no-phrase"}, c.common()...)...); code != 0 {
		t.Fatal(c.err.String())
	}
	if code := c.run("", append([]string{"address"}, c.common()...)...); code != 0 {
		t.Fatal(c.err.String())
	}
	addr := strings.TrimSpace(strings.TrimPrefix(c.out.String(), "address:"))
	f := fakeNetwork(t)
	f.fund(addr, 5*udndrPerDNDR)
	f.snapshotOpened = func() map[string]bool {
		opened := map[string]bool{}
		for _, line := range crashJournal(t, filepath.Join(c.home, "journal.log")) {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[2] == "opened" {
				opened[fields[1]] = true
			}
		}
		return opened
	}
	base := append([]string{"--info-url", crashInfoURL}, c.common()...)
	return c, f, addr, base
}

func TestDeviceRecoversAnswerAfterCrash(t *testing.T) {
	for _, step := range []string{"deposit", "delivered", "verified", "settle-signed"} {
		t.Run(step, func(t *testing.T) {
			c, f, addr, base := crashDevice(t)
			jid, printed := killDeviceAt(t, c, f, step, base)
			if strings.Contains(printed, crashAnswer) != (step == "verified" || step == "settle-signed") {
				t.Errorf("answer before kill at %s: %q", step, printed)
			}
			if step == "verified" || step == "settle-signed" {
				assertPrivateAnswer(t, c.home, jid)
			}
			var stdout, stderr bytes.Buffer
			rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Body == nil {
					r.Body = http.NoBody
				}
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, txRoute) && !strings.Contains(stdout.String(), crashAnswer) {
					t.Error("resumed settlement sent before printing the answer")
				}
				f.serve(w, r)
			})
			args := append(append([]string{"settle"}, base...), jid)
			e := crashEnv(c, &stdout, &stderr, rt)
			if step == "delivered" {
				t.Run("missing recovery", func(t *testing.T) {
					// Keep the valid session for the successful replay below, under a different name.
					path := filepath.Join(c.home, jid+".delivery.json")
					saved := filepath.Join(filepath.Dir(c.home), "saved-delivery")
					err := os.Rename(path, saved)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
					if err == nil {
						defer func() {
							if err := os.Rename(saved, path); err != nil {
								t.Fatal(err)
							}
						}()
					}
					before := len(f.broadcasts)
					code := run(args, e)
					msg := stderr.String()
					if code == 0 || !strings.Contains(msg, "chain's expiry rule") || !strings.Contains(msg, "get-job "+jid) ||
						!strings.Contains(msg, "payable commitment") || strings.Contains(msg, "before retrying settle") {
						t.Errorf("missing recovery advice: status %d, %s", code, msg)
					}
					if f.job(jid).state != "open" || len(f.broadcasts) != before {
						t.Error("settlement changed an escrow with no usable answer")
					}
				})
			}
			stdout.Reset()
			stderr.Reset()
			if code := run(args, e); code != 0 || strings.Count(stdout.String(), crashAnswer) != 1 || f.job(jid).state != "open+paid" {
				t.Fatalf("resume: status %d, stdout %q, stderr %q, job %v", code, &stdout, &stderr, f.job(jid))
			}
			assertPrivateAnswer(t, c.home, jid)
			balance := f.balance(addr)
			if spent := 5*udndrPerDNDR - balance; spent == 0 || spent > udndrPerDNDR || len(f.openViolations()) != 0 {
				t.Fatalf("unexpected spending: %d udndr; %v", spent, f.openViolations())
			}
			stdout.Reset()
			broadcasts := len(f.broadcasts)
			if code := run(args, e); code != 0 || !strings.Contains(stdout.String(), crashAnswer) || f.balance(addr) != balance ||
				len(f.broadcasts) != broadcasts {
				t.Fatalf("second resume: status %d, stdout %q, stderr %q", code, &stdout, &stderr)
			}
		})
	}
}

func assertPrivateAnswer(t *testing.T, home, jid string) {
	t.Helper()
	path := filepath.Join(home, jid+".answer")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("read saved answer: %v", err)
		return
	}
	if !strings.Contains(string(raw), crashAnswer) {
		t.Error("saved answer did not contain the verified text")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("saved answer mode: %o", info.Mode().Perm())
	}
}

func TestSettlementBeforeOpeningTellsUserToRunAsk(t *testing.T) {
	d, f := recoveryDevice(t, 4)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "broadcast")
	err := d.resumeSettlement(t.Context(), firstJob, "", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "run ask") || strings.Contains(err.Error(), "before retrying settle") || len(f.broadcasts) != 0 {
		t.Fatalf("expected a refusal directing the user to ask: %v", err)
	}
}

func TestSettlementNodeUnavailableCanBeRetried(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "opened")
	if err := d.journal.note(firstJob, "verified", "miner1"); err != nil {
		t.Fatal(err)
	}
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return true
	})
	err := d.resumeSettlement(t.Context(), firstJob, "", io.Discard)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("Check the journal and node before retrying settle %s", firstJob)) || len(f.broadcasts) != 0 {
		t.Fatalf("missing retry advice: %v", err)
	}
}

func TestAskRecoversUnsentOpeningWithoutIndex(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "open-signed", base)
	if len(f.opens) != 0 || f.accts[addr].seq != 0 {
		t.Fatal("the killed process sent the opening")
	}
	var stdout, stderr bytes.Buffer
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, txRoute) {
			http.Error(w, "indexer is null", http.StatusInternalServerError)
			return
		}
		if r.Body == nil {
			r.Body = http.NoBody
		}
		f.serve(w, r)
	})
	args := append([]string{"ask", "--max-dndr", "1"}, base...)
	code := run(args, crashEnv(c, &stdout, &stderr, rt))
	if code != 0 || len(f.opens) != 1 || f.opens[0].seq != 0 || f.job(jid) != nil ||
		!strings.Contains(stdout.String(), crashAnswer) || len(f.openViolations()) != 0 {
		t.Fatalf("ask did not recover at the original sequence: status %d, stdout %q, stderr %q, openings %v", code, &stdout, &stderr, f.opens)
	}
}

func TestSettlementWithoutAnAnswerRefusesBeforeNodeReads(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "opened")
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
		t.Errorf("a job with no answer read the node: %s", r.URL)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return true
	})
	err := d.resumeSettlement(t.Context(), firstJob, "", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "chain's expiry rule") || strings.Contains(err.Error(), "before retrying settle") {
		t.Fatalf("wrong advice for a job with no answer: %v", err)
	}
}
