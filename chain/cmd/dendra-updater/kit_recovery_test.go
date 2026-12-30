package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func kitHost(t *testing.T, scripts ...string) *controlFixture {
	t.Helper()
	w := newControlFixture(t)
	for _, name := range scripts {
		path := filepath.Join("deploy", "mainnet-miner", name)
		data, err := os.ReadFile(filepath.Join("../../..", path))
		if err != nil {
			t.Fatal(err)
		}
		// On WSL the kit asks the Windows driver by its full path: the real card must not answer here.
		data = bytes.ReplaceAll(data, []byte("/usr/lib/wsl/"), []byte(w.dir+"/wsl/"))
		if err := os.WriteFile(filepath.Join(w.repo, path), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", w.dir)
	t.Setenv("PATH", w.dir+":/usr/bin:/bin")
	return w
}

func (w *controlFixture) kitCommand(want int, name string, args ...string) {
	w.t.Helper()
	path := filepath.Join(w.repo, "deploy", "mainnet-miner", name)
	cmd := exec.CommandContext(w.t.Context(), "bash", append([]string{path}, args...)...)
	cmd.Dir = w.dir
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
		w.t.Fatalf("%s %v gave %v, want exit %d\n%s", name, args, err, want, out)
	}
}

func TestKitUpdateVisit(t *testing.T) {
	w := kitHost(t, "kit_update.sh", "keep-running.sh", "update-schedule.sh")
	w.write("docker", "#!/bin/sh\nexit 1\n")
	visit := func(want int) {
		t.Helper()
		w.kitCommand(want, "kit_update.sh", "--due", "--dir", filepath.Dir(w.dir))
	}
	const nonce = "deadbeefdeadbeefdeadbeefdeadbeef"
	w.write(".kit-update.probe", nonce+"\n")
	w.write("kit-update.schedule", "scheduler=none\nstopped=1\n")
	visit(0)
	if w.read(".kit-update.probe") != nonce+"\n" {
		t.Fatal("a stopped schedule answered a probe")
	}
	w.write("kit-update.schedule", "scheduler=loop\n")
	visit(0)
	schedule := w.read("kit-update.schedule")
	if !strings.Contains(schedule, "proof=no_docker_access\n") || !strings.Contains(schedule, "answered="+nonce+"\n") {
		t.Fatalf("the scheduler did not record the failed Docker check in %q", schedule)
	}
	if _, err := os.Stat(filepath.Join(w.dir, ".kit-update.probe")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the answered probe is still pending")
	}
	// The removal marker stops a due visit before it can touch a release.
	w.write(".kit-removed", "")
	w.write("kit-update.last", "previous")
	w.write("date", `#!/bin/sh
if [ "$2" = +%s ]
then
	echo 1800000000
else
	exec /bin/date "$@"
fi
`)
	if err := os.Chmod(filepath.Join(w.dir, "date"), 0700); err != nil {
		t.Fatal(err)
	}
	w.write(".kit-update.next", "1800000060\n")
	visit(0)
	if w.read("kit-update.last") != "previous" {
		t.Fatal("a visit ran early")
	}
	for _, due := range []string{"1799999999", "1900000000", "unreadable"} {
		w.write(".kit-update.next", due+"\n")
		w.write("kit-update.last", "previous")
		visit(2)
		if last := w.read("kit-update.last"); last == "previous" || last == "" {
			t.Fatalf("no visit recorded for due date %q", due)
		}
	}
}

func TestKitNetworkRecovery(t *testing.T) {
	w := kitHost(t, "network-boot.sh", "update-schedule.sh")
	if err := os.Mkdir(filepath.Join(w.dir, "app"), 0700); err != nil {
		t.Fatal(err)
	}
	w.write("app/kit-clone", w.repo)
	w.write(".kit-update.lock", "")
	holder := strings.Repeat("a", 64)
	miner := strings.Repeat("b", 64)
	w.write("docker", `#!/bin/sh
case "$1" in
	ps)
		case "$*" in
			*volume=*) cat users ;;
			*) cat ids ;;
		esac
		;;
	inspect)
		cat rows
		cp recheck rows
		;;
	start) echo "$2" >> started ;;
	*) exit 9 ;;
esac
`)
	w.write("ids", holder+"\n"+miner+"\n")
	project := " dendra-miner-mainnet "
	owner := holder + project + "node-net running bridge always keys= /net \"\"\n"
	row := miner + project + "miner exited container:" + holder + " unless-stopped keys=dendra-mainnet-miner-keys /miner "
	join := row + `"cannot join network namespace of a non running container: container net is restarting"` + "\n"
	missing := row + `"No such container: ` + holder + `"` + "\n"
	foreign := strings.Replace(join, project, " other-project ", 1)
	wrongKey := strings.Replace(join, "keys=dendra-mainnet-miner-keys", "keys=other", 1)
	running := strings.Replace(join, "miner exited", "miner running", 1)
	otherSlot := strings.ReplaceAll(owner+join, "dendra-miner-mainnet", "dendra-miner-mainnet-g1")
	otherSlot = strings.ReplaceAll(otherSlot, "node-net", "card-net")
	otherSlot = strings.ReplaceAll(otherSlot, "dendra-mainnet-miner-keys", "dendra-mainnet-g1-miner-keys")
	if err := os.MkdirAll(filepath.Join(w.dir, "gpu/1"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, first, second, users, marker string
		code                               int
		want                               string
	}{
		{"unrelated failure", row + `"disk full"`, join, miner, "", 0, ""},
		{"foreign project", foreign, foreign, miner, "", 0, ""},
		{"already running", running, running, miner, "", 0, ""},
		{"lost network", missing, missing, miner, "", 1, ""},
		{"duplicate service", join + join, join, miner, "", 1, ""},
		{"changed after lock", join, row + `"disk full"`, miner, "", 1, ""},
		{"shared keys", join, join, miner + "\n" + holder, "", 1, ""},
		{"wrong keys", wrongKey, wrongKey, miner, "", 1, ""},
		{"paused card", otherSlot, otherSlot, miner, "gpu/1/.card-slot-paused", 1, ""},
		{"unconfirmed card", otherSlot, otherSlot, miner, ".card-slot-1.pending", 1, ""},
		{"second card", otherSlot, otherSlot, miner, "", 0, miner + "\n"},
		{"update", join, join, miner, ".kit-update.pending", 1, ""},
		{"memory check", join, join, miner, "memtest.window", 1, ""},
		{"owner stop", join, join, miner, "app/stopped-0", 0, ""},
		{"ready", join, join, miner, "", 0, miner + "\n"},
	} {
		w.write("users", tc.users+"\n")
		holderRow := owner
		if tc.first == otherSlot {
			holderRow = ""
		}
		w.write("rows", holderRow+tc.first)
		w.write("recheck", holderRow+tc.second)
		w.write("started", "")
		if tc.marker != "" {
			w.write(tc.marker, "")
		}
		w.kitCommand(tc.code, "network-boot.sh", w.dir, "pid", "socket")
		if got := w.read("started"); got != tc.want {
			t.Errorf("%s started %q, want %q", tc.name, got, tc.want)
		}
		if tc.marker != "" {
			if err := os.Remove(filepath.Join(w.dir, tc.marker)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
