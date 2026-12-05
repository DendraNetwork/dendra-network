// Package confine is the process confinement the miner applies once at startup (modea/confine.py, its process
// part): no same-user ptrace and no core dump, no privilege gained later, private files by default, and, on
// request, all memory locked out of swap. Everything is best effort and reported as applied or not; a root
// operator still reads memory, and the report says so.
//
// ExecutableSHA256 supplies the binary measurement signed by the registered operator at bootstrap.
package confine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// Note is the residual risk, always true, and said (modea/confine.py::apply_process_confinement).
const Note = "best-effort process hardening: raises the bar against same-user, non-root snooping and against core " +
	"dumps; a root operator is still able to read memory (only Mode B with MPC, or a TEE, closes that hole)."

// Report is what was applied, with the field names of modea/confine.py::apply_process_confinement.
type Report struct {
	Platform    string `json:"platform"`
	NonDumpable bool   `json:"non_dumpable"`
	NoNewPrivs  bool   `json:"no_new_privs"`
	// NoNewPrivsWhy says why the flag is not on every thread; empty when it is (not in the Python report).
	NoNewPrivsWhy     string `json:"no_new_privs_why,omitempty"`
	CoreDumpsDisabled bool   `json:"core_dumps_disabled"`
	Umask0077         bool   `json:"umask_0077"`
	Mlockall          bool   `json:"mlockall"`
	MlockallRequested bool   `json:"mlockall_requested"`
	ResidualRootRisk  bool   `json:"residual_root_risk"`
	Note              string `json:"note"`
}

// MlockallRequested is DENDRA_MLOCKALL == "1" (off by default: it is costly on an inference process).
func MlockallRequested(env func(string) string) bool { return env("DENDRA_MLOCKALL") == "1" }

// platformName is Python's platform.system() for the systems the miner runs on.
func platformName() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux"
	case "darwin":
		return "Darwin"
	case "windows":
		return "Windows"
	}
	return strings.ToUpper(runtime.GOOS[:1]) + runtime.GOOS[1:]
}

// Apply applies the process confinement and returns what was applied (modea/confine.py::apply_process_confinement).
func Apply(mlockall bool) Report {
	r := Report{Platform: platformName(), ResidualRootRisk: true, Note: Note, MlockallRequested: mlockall}
	r.Umask0077 = setUmask()
	r.NonDumpable = setNonDumpable()
	r.NoNewPrivs, r.NoNewPrivsWhy = setNoNewPrivs()
	r.CoreDumpsDisabled = disableCoreDumps()
	if mlockall {
		r.Mlockall = lockAllMemory()
	}
	return r
}

// ExecutableSHA256 measures the running Linux image. Opening procfs directly keeps
// the descriptor on the original inode even if an updater replaces its pathname.
func ExecutableSHA256() (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("executable measurement is unavailable on %s", runtime.GOOS)
	}
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
