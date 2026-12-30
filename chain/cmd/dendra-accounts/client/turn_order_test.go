package main

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func TestFundsCommandBeforeConfiguration(t *testing.T) {
	if os.Getenv("TEST_FUNDS_COMMAND") == "1" {
		os.Args = []string{"dendra-workload", "--check-funds"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFundsCommandBeforeConfiguration$")
	cmd.Env = []string{"TEST_FUNDS_COMMAND=1"}
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 2 || string(out) != "expected a signer, lifetime budget, balance floor and node REST endpoint\n" {
		t.Fatalf("funds check returned %v, %q", err, out)
	}
}

func TestGasReservationOverflow(t *testing.T) {
	env := goodEnv(t)
	env["DENDRA_FEE"] = "9223372036854771807"
	cfg, err := loadConfig(envOf(env))
	if err != nil || cfg.jobMax != 9223372036854775807 {
		t.Fatalf("maximum cost %d, %v", cfg.jobMax, err)
	}
	env["DENDRA_FEE"] = "9223372036854771808"
	delete(env, "DENDRA_WORKLOAD_FLOOR_UDNDR")
	if _, err := loadConfig(envOf(env)); err == nil || err.Error() != "invalid or overflowing workload gas reserve" {
		t.Fatalf("overflow returned %v", err)
	}
}

func TestWorkerValidationBeforeSelection(t *testing.T) {
	const base = `{"version":5,"address":"a","day":"2026-12-01","spent_udndr":2,"day_spent_udndr":1,"questions":0,"next":0,"pending":"","usage":{},"gross_udndr":2,"day_gross_udndr":1,"workers":`
	for workers, want := range map[string]string{
		`{"32":{"pending":"","ack":"x"}}`: "invalid worker reservation",
		`null`:                            "missing or ambiguous worker reservations",
		`{}`:                              "",
	} {
		s, err := decodeWorker([]byte(base+workers+"}"), 1)
		if want == "" {
			if err != nil || s.worker != 1 || s.Spent != 2 {
				t.Fatal(s, err)
			}
		} else if err == nil || err.Error() != want {
			t.Errorf("%s returned %v", workers, err)
		}
	}
}

func TestIdleRecoveryLeavesStatusAlone(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "status.json")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	sent, err := w.stepTurn(t.Context(), 0, true)
	got, readErr := os.ReadFile(path)
	if sent || err != nil || g.calls.Load() != 0 || readErr != nil || string(got) != "previous" || !w.mu.TryLock() {
		t.Fatalf("sent %v, error %v, status %q", sent, err, got)
	}
	w.mu.Unlock()
}

func TestReceiptSizeBoundaries(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	response := func(status, size int) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}" + strings.Repeat(" ", size-2)))}
	}
	for size, want := range map[int]string{1048576: "incomplete or mismatched workload answer", 1048577: "incomplete gateway response"} {
		j := &workloadobs.Job{JobID: "x"}
		if cost := w.decodeReply(j, response(200, size)); cost != nil || j.Error != want || j.HTTPStatus != 200 {
			t.Fatalf("size %d got %q, cost %v", size, j.Error, cost)
		}
	}
	s := state{jobSlot: jobSlot{Active: &workloadobs.Job{JobID: "x", HTTPStatus: 202}}}
	err := w.applyReconciliation(t.Context(), &s, history{}, response(202, 1025))
	if err == nil || !strings.Contains(err.Error(), "at most 1024 bytes") || s.Active.RecoveryReads != 1 {
		t.Fatalf("oversized waiting reply returned %v", err)
	}
	if err := w.applyReconciliation(t.Context(), &s, history{}, response(202, 1024)); err != nil || s.Active.RecoveryReads != 2 {
		t.Fatalf("waiting reply returned %v", err)
	}
}

func TestRetryChecksAnswerBeforeReceipt(t *testing.T) {
	w := workload{logf: t.Logf}
	s := state{jobSlot: jobSlot{Active: &workloadobs.Job{JobID: "x", HTTPStatus: 202, Interrupted: true}}}
	w.mu.Lock()
	defer w.mu.Unlock()
	sent, err := w.retryPrimary(t.Context(), &s, history{}, 0, "")
	if sent || err != nil || w.lateWhy["x"].gate != "answer" || s.SettlementHold != "" {
		t.Fatalf("sent %v, error %v, waits %v", sent, err, w.lateWhy)
	}
}

func TestStartupValidationOrder(t *testing.T) {
	if arg := os.Getenv("TEST_WORKLOAD_COMMAND"); arg != "" {
		os.Args = []string{"dendra-workload", arg}
		main()
		return
	}
	env := goodEnv(t)
	dir := env["DENDRA_WORKLOAD_DATA_DIR"]
	lock, err := lockData(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	check := func(arg, want string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStartupValidationOrder$")
		cmd.Env = []string{"TEST_WORKLOAD_COMMAND=" + arg}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.CombinedOutput()
		if err == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), want) {
			t.Fatalf("%s returned %v, %q, want %q", arg, err, out, want)
		}
	}
	check("--invalid", "invalid private telemetry scope")
	env["DENDRA_TELEMETRY_NETWORK"] = "private-driver-test"
	env["DENDRA_TELEMETRY_GENESIS"] = strings.Repeat("c", 64)
	check("--invalid", "private workload database connection file required")
	dsn := filepath.Join(dir, "dsn")
	if err := os.WriteFile(dsn, []byte("host=/no-such-socket"), 0600); err != nil {
		t.Fatal(err)
	}
	env["DENDRA_WORKLOAD_DSN_FILE"] = dsn
	check("--invalid", "expected --init-state or no arguments")
	/*
	*/
}
