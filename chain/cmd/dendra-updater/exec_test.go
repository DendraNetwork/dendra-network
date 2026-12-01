package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// alive says whether a pid names a process that has not exited (a zombie counts as gone).
func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] != 'Z'
	}
	return true
}

// TestRunCmdBoundsADescendant: a step whose process leaves a child that keeps its output open returns at its
// timeout, and the child is killed with it (third review, R1). Before, runCmd waited for the child.
func TestRunCmdBoundsADescendant(t *testing.T) {
	needTools(t, "bash", "sleep")
	start := time.Now()
	r := runCmd("", nil, time.Second, "bash", "-c", "sleep 30 & echo $!; sleep 30")
	took := time.Since(start)
	if took > 8*time.Second {
		t.Fatalf("runCmd with a timeout of 1 s returned after %s", took.Round(time.Second))
	}
	if r.ok() {
		t.Fatalf("a step killed at its timeout answered success: %+v", r)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(r.text()))
	if err != nil {
		t.Fatalf("the child's pid was not read: %q", r.text())
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	deadline := time.Now().Add(2 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatalf("the child %d outlived its step's timeout", pid)
	}
}

// TestRunCmdDescendantAfterExit: a command that exits with success while a child it left keeps its output
// open returns within runWaitDelay, with its own code and its output (third review, R1).
func TestRunCmdDescendantAfterExit(t *testing.T) {
	needTools(t, "bash", "sleep")
	defer func(d time.Duration) { runWaitDelay = d }(runWaitDelay)
	runWaitDelay = 300 * time.Millisecond
	start := time.Now()
	r := runCmd("", nil, 0, "bash", "-c", "sleep 30 & echo $!")
	took := time.Since(start)
	if pid, err := strconv.Atoi(strings.TrimSpace(r.text())); err == nil {
		defer syscall.Kill(pid, syscall.SIGKILL)
	}
	if took > 8*time.Second {
		t.Fatalf("runCmd returned after %s, held by a child that keeps the output open", took.Round(time.Second))
	}
	if !r.ok() {
		t.Fatalf("a command that exited with success answered %d (%s)", r.Code, r.Err)
	}
}

// TestRunCmdStreamDescendantAfterExit: the same for the streamed re-run of the join, which has no timeout.
func TestRunCmdStreamDescendantAfterExit(t *testing.T) {
	needTools(t, "bash", "sleep")
	defer func(d time.Duration) { runWaitDelay = d }(runWaitDelay)
	runWaitDelay = 300 * time.Millisecond
	var out strings.Builder
	start := time.Now()
	code := runCmdStream("", &out, "", "bash", "-c", "sleep 30 & echo $!")
	took := time.Since(start)
	if pid, err := strconv.Atoi(strings.TrimSpace(out.String())); err == nil {
		defer syscall.Kill(pid, syscall.SIGKILL)
	}
	if took > 8*time.Second {
		t.Fatalf("runCmdStream returned after %s, held by a child that keeps the output open", took.Round(time.Second))
	}
	if code != 0 {
		t.Fatalf("a command that exited with success answered %d", code)
	}
}
