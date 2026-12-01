//go:build linux

package confine

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The confinement holds for the whole process: every thread carries NoNewPrivs, the process is not dumpable,
// and no core dump is written.
func TestApplyConfinesEveryThread(t *testing.T) {
	r := Apply(false)
	if !r.NoNewPrivs && r.NoNewPrivsWhy == "" {
		t.Fatal("the flag is not set and the report does not say why")
	}
	if !r.NonDumpable || !r.CoreDumpsDisabled || !r.Umask0077 || r.Mlockall || r.MlockallRequested ||
		!r.ResidualRootRisk || r.Platform != "Linux" {
		t.Fatalf("%+v", r)
	}
	tasks, err := filepath.Glob("/proc/self/task/*/status")
	if err != nil || len(tasks) == 0 {
		t.Skip("no /proc to read")
	}
	for _, p := range tasks {
		if !r.NoNewPrivs {
			break
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if !strings.Contains(string(b), "NoNewPrivs:\t1") {
			t.Fatalf("thread %s may still gain privileges", p)
		}
	}
	if d, _, _ := syscall.RawSyscall(syscall.SYS_PRCTL, 3, 0, 0); d != 0 {
		t.Fatal("the process is still dumpable")
	}
	if old := syscall.Umask(0o077); old != 0o077 {
		t.Fatalf("files are created with umask %o", old)
	}
	var lim syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_CORE, &lim) != nil || lim.Cur != 0 || lim.Max != 0 {
		t.Fatal("core dumps still allowed:", lim)
	}
	if !MlockallRequested(func(string) string { return "1" }) || MlockallRequested(func(string) string { return "true" }) {
		t.Fatal("DENDRA_MLOCKALL is 1 or nothing")
	}
}
