//go:build linux

package minerapp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const searchSettings = "DENDRA_NETWORK=mainnet\nDENDRA_MINER_GO_IMAGE=example.invalid/local\n"
const allSearch = "search-door\nsearcher\nsearch-tool\n"

type kitSearchRig struct {
	t         *testing.T
	root, kit string
}

func newKitSearchRig(t *testing.T) kitSearchRig {
	t.Helper()
	root := rig(t).install.root
	kit, err := filepath.Abs("../../../../../deploy/mainnet-miner")
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, ".env", searchSettings)
	put(t, root, "web-search", "choice=sources\nmachines=7\n")
	put(t, root, "web-search.flight-sheet", "")
	put(t, root, "miner", "")
	put(t, root, "models", "text-8gb\n")
	put(t, root, "status", answering)
	put(t, root, "up", "")
	put(t, root, "meminfo", "MemAvailable: 2097152 kB\n")
	s := kitSearchRig{t, root, kit}
	s.tool("docker", kitDocker)
	s.tool("date", "#!/bin/sh\necho 2027-01-02\n")
	return s
}

func (s kitSearchRig) tool(name, body string) {
	s.t.Helper()
	put(s.t, s.root, name, body)
	if err := os.Chmod(filepath.Join(s.root, name), 0700); err != nil {
		s.t.Fatal(err)
	}
}

func (s kitSearchRig) read(name string) string {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join(s.root, name))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(data)
}

func (s kitSearchRig) run(want int, env []string, args ...string) string {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", args...)
	// A refused HiveOS start waits for the owner. Stop its sleep process on timeout too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	cmd.Dir = s.root
	cmd.Env = append([]string{"FAKE=" + s.root, "HOME=" + s.root, "PATH=" + s.root + ":/usr/bin:/bin",
		"DENDRA_MEMINFO=" + s.root + "/meminfo"}, env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
		s.t.Fatalf("%v gave %v, want exit %d\n%s", args, err, want, out)
	}
	return string(out)
}

func (s kitSearchRig) search(command, state, services string) {
	s.t.Helper()
	out := s.run(0, nil, filepath.Join(s.kit, "search.sh"), s.root, command)
	if command == "visit" && state != "failed" && out != "" {
		s.t.Fatalf("unexpected visit message %q", out)
	}
	if last := s.read("web-search.last"); !strings.Contains(last, "\nstate="+state+"\n") {
		s.t.Fatalf("%s wanted %s in %q", command, state, last)
	}
	if got := s.read("up"); got != services {
		s.t.Fatalf("%s left %q running, want %q", command, got, services)
	}
}

func TestKitSearchVisit(t *testing.T) {
	s := newKitSearchRig(t)
	put(t, s.root, ".kit-update.pending", "busy")
	s.search("visit", "waits", "")
	if err := os.Remove(filepath.Join(s.root, ".kit-update.pending")); err != nil {
		t.Fatal(err)
	}
	s.search("visit", "sources", "search-door\nsearcher\n")
	put(t, s.root, "web-search", "choice=off\nmachines=7\n")
	s.search("visit", "off", "")
	if s.read(".env") != searchSettings || s.read("web-search") != "choice=off\nmachines=7\n" {
		t.Fatal("the daily visit changed the miner settings or the owner's choice")
	}
}

func TestKitSilentEngine(t *testing.T) {
	s := newKitSearchRig(t)
	put(t, s.root, "web-search", "machines=7\n")
	put(t, s.root, "up", allSearch)
	s.search("check", "on", allSearch)
	put(t, s.root, "status", `{"tool":"silent"}`)
	s.search("check", "sources", allSearch)
	put(t, s.root, "status", "")
	s.search("check", "sources", allSearch)
	put(t, s.root, "status", answering)
	s.search("check", "on", allSearch)
	if s.read("web-search") != "machines=7\n" {
		t.Fatal("an engine outage changed the owner's choice")
	}
}

func TestKitSearchClock(t *testing.T) {
	s := newKitSearchRig(t)
	put(t, s.root, "web-search.last", "at=2099-12-31T23:59:59Z\nstate=on\n")
	s.tool("date", "#!/bin/sh\necho 2026-11-30\n")
	s.search("visit", "failed", "")
	s.tool("date", "#!/bin/sh\necho 2026-12-01\n")
	s.search("visit", "sources", "search-door\nsearcher\n")
}

func TestKitSearchDiskFull(t *testing.T) {
	s := newKitSearchRig(t)
	// The temporary file opens, but its first write finds no space.
	s.tool("mktemp", `#!/bin/sh
ln -s /dev/full "$1" || exit 1
echo "$1"
`)
	s.run(0, nil, filepath.Join(s.kit, "search.sh"), s.root, "visit")
	if s.read("up") != "" {
		t.Fatal("search started without saving its settings")
	}
	put(t, s.root, "up", allSearch)
	s.run(0, nil, filepath.Join(s.kit, "search.sh"), s.root, "off")
	if s.read("web-search") != "choice=off\nmachines=7\n" || s.read("up") != "" {
		t.Fatal("a full disk prevented stopping search or saving the stop")
	}
}

func TestKitStopDuringStart(t *testing.T) {
	s := newKitSearchRig(t)
	// The owner changes the choice after Compose has accepted the start.
	put(t, s.root, "engine", kitDocker)
	s.tool("docker", `#!/bin/sh
if [ "$1" = compose ]
then
	echo choice=off > "$FAKE/web-search"
fi
exec bash "$FAKE/engine" "$@"
`)
	s.search("visit", "off", "")
	if s.read("web-search") != "choice=off\n" {
		t.Fatal("the start overwrote the owner's stop")
	}
}
