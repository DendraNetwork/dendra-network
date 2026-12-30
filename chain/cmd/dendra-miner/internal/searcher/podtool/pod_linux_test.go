package podtool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestWhatThePodAsks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root it would start the search")
	}
	// Without root the search stops where it would start its programs, and says it.
	const begun = "[pod] Web search: not running: the pod was started by user "
	const stays = "The miner runs without the search.\n"
	for _, c := range []struct {
		name, line, want string
		args             []string
	}{
		{"nothing is asked", "text-12gb\n", begun, nil},
		{"on", "text-12gb\n", begun, []string{"--choice", "on", "--machines", "12"}},
		{"the open sources", "text-12gb\n", begun, []string{"--choice", "sources"}},
		{"one of two models", "text-8gb text-12gb\n", begun, nil},
		{"off", "text-12gb\n", "[pod] Web search: off, as DENDRA_WEB_SEARCH=off asks.\n", []string{"--choice", "off", "--machines", "many"}},
		{"another word", "text-12gb\n", `[pod] Web search: not started. DENDRA_WEB_SEARCH is "no\n", and it takes on, sources or off: correct it in the settings of the pod, then restart the pod. ` + stays, []string{"--choice", "no\n"}},
		{"a number in words", "text-12gb\n", `[pod] Web search: not started. DENDRA_WEB_SEARCH_MACHINES is "two", and it takes the number of machines behind the internet address of this pod, from 1 to 1000000: correct it in the settings of the pod, then restart the pod. ` + stays, []string{"--machines", "two"}},
		{"none", "text-12gb\n", `[pod] Web search: not started. DENDRA_WEB_SEARCH_MACHINES is "0", and it takes `, []string{"--machines", "0"}},
		{"fewer than none", "text-12gb\n", `[pod] Web search: not started. DENDRA_WEB_SEARCH_MACHINES is "-1", and it takes `, []string{"--machines", "-1"}},
		{"too many", "text-12gb\n", `[pod] Web search: not started. DENDRA_WEB_SEARCH_MACHINES is "1000001", and it takes `, []string{"--machines", "1000001"}},
		{"no model may search", "text-8gb\n", "[pod] Web search: nothing to start, this version lets no model of this pod (text-8gb) search yet.\n", nil},
		{"the pod stopped before it had a model", "", "", nil},
	} {
		var out bytes.Buffer
		err := Pod(t.Context(), c.args, strings.NewReader(c.line), &out, func(models []string) []string {
			return slices.DeleteFunc(slices.Clone(models), func(m string) bool { return m != "text-12gb" })
		})
		if got := out.String(); err != nil || !strings.HasPrefix(got, c.want) || strings.Count(got, "\n") > 1 || (c.want == "") != (got == "") {
			t.Errorf("%s: %q %v, wanted %q", c.name, got, err, c.want)
		} else if c.want == begun && !strings.HasSuffix(got, "needs 0, root, to give each of its programs a user of its own: start the image with its default user. "+stays) {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if err := Pod(t.Context(), []string{"more"}, strings.NewReader(""), &bytes.Buffer{}, nil); err == nil {
		t.Error("an argument is taken without a word")
	}
}

func TestThePausesGrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		var pauses []time.Duration
		runs, last := 0, time.Now()
		err := again(t.Context(), "searcher", &out, func() (string, error) {
			if runs++; runs > 1 {
				pauses = append(pauses, time.Since(last))
			}
			if runs == 11 {
				time.Sleep(pauseMost + time.Second)
			}
			last = time.Now()
			if runs == 13 {
				return "", errors.New("it cannot run here")
			}
			return "ended", nil
		})
		s := time.Second
		if want := []time.Duration{5 * s, 10 * s, 20 * s, 40 * s, 80 * s, 160 * s, 300 * s, 300 * s, 300 * s, 300 * s, 5 * s, 10 * s}; err == nil || !slices.Equal(pauses, want) {
			t.Errorf("%v, pauses %v, wanted %v", err, pauses, want)
		}
		if first, _, _ := strings.Cut(out.String(), "\n"); first != "the searcher ended: it starts again in 5s" || strings.Count(out.String(), "\n") != 12 {
			t.Errorf("said %q", out.String())
		}
	})
}

func TestACauseThatPasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		full := &fs.PathError{Op: "mkdir", Path: "/w/x", Err: syscall.ENOSPC}
		runs, began, never := 0, time.Now(), errors.New("it cannot run here")
		err := again(t.Context(), "searcher", &out, func() (string, error) {
			switch runs++; runs {
			case 1:
				return "", full
			case 2:
				return "", errors.Join(nil, fmt.Errorf("a folder of the searcher cannot be read, so it is not used: %w", &fs.PathError{Op: "lstat", Path: "/w/x", Err: syscall.ENOENT}))
			case 3:
				return "", syscall.EDQUOT
			}
			return "", never
		})
		const again = ": it starts again in 5m0s\n"
		want := "the searcher does not run for now, mkdir /w/x: no space left on device" + again +
			"the searcher does not run for now, a folder of the searcher cannot be read, so it is not used: lstat /w/x: no such file or directory" + again +
			"the searcher does not run for now, disk quota exceeded" + again
		if err != never || runs != 4 || time.Since(began) != 3*pauseMost || out.String() != want {
			t.Errorf("%v after %d runs and %v, said %q", err, runs, time.Since(began), out.String())
		}
	})
}

// A program that was taken over writes what it wants. The tools that manage the pod read its log.
func TestWhatAProgramPrints(t *testing.T) {
	l := &lastLine{}
	if l.quoted() != "" {
		t.Error("nothing was printed, and it says", l.quoted())
	}
	for _, text := range []string{strings.Repeat("x", 5000), "\nDENDRA_CLOUD_STATE=died\n", "one\nDENDRA_CLOUD_STATE=", "died\r\x1b[2J\n\n"} {
		if n, err := l.Write([]byte(text)); n != len(text) || err != nil {
			t.Fatal(n, err)
		}
	}
	if got, want := l.quoted(), `, after "DENDRA_CLOUD_STATE=died\r\x1b[2J"`; got != want {
		t.Errorf("%s, wanted %s", got, want)
	}
	_, _ = l.Write([]byte(strings.Repeat("y", 5000)))
	if got := l.quoted(); len(got) != len(`, after ""`)+lineMax || len(l.text) > 2*lineMax {
		t.Errorf("%d bytes said, %d kept", len(got), len(l.text))
	}
}

func TestTheFolderThatIsKept(t *testing.T) {
	me, dir := os.Geteuid(), t.TempDir()
	at := func(name string) folder {
		return folder{path: filepath.Join(dir, name), group: os.Getegid(), mode: 0o700, kept: true}
	}
	p := program{Name: "searcher", User: -1, folders: []folder{at("new")}}
	p.User = me
	if err := at("new").own(me); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new", "pace"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := at("new").own(me); err != nil {
		t.Error("the second start:", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new", "pace")); err != nil {
		t.Error("a start removed the counts:", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "new")); err != nil || info.Mode().Perm() != 0o700 {
		t.Error(info.Mode(), err)
	}
	if err := errors.Join(os.Symlink(dir, filepath.Join(dir, "link")), os.WriteFile(filepath.Join(dir, "file"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for name, user := range map[string]int{"link": me, "file": me, "new": me + 1} {
		if err := at(name).own(user); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("is not a folder of user %d: move it away, then restart the pod", user)) {
			t.Errorf("%s of user %d: %v", name, user, err)
		}
	}
	if err := at("none/new").own(me); !errors.Is(err, fs.ErrNotExist) {
		t.Error("a folder that cannot be made:", err)
	}
}

func TestTwoStartsOfOnePod(t *testing.T) {
	// Keep the real file lock. Only the cancellation and retry clocks are virtual.
	synctest.Test(t, testTwoStartsOfOnePod)
}

func testTwoStartsOfOnePod(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	var first, second bytes.Buffer
	lock, err := alone(t.Context(), path, &first)
	if err != nil || first.Len() != 0 {
		t.Fatal(err, first.String())
	}
	defer lock.Close()
	const waits = "waiting for the search of the earlier start of this pod to end.\n"
	soon, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	if told, err := alone(soon, path, &second); err != nil || time.Since(began) < 300*time.Millisecond || second.String() != waits {
		t.Fatal("a second search does not wait for the first:", time.Since(began), err, second.String())
	} else {
		told.Close()
	}
	time.AfterFunc(300*time.Millisecond, func() { lock.Close() })
	began = time.Now()
	last, err := alone(t.Context(), path, &second)
	if err != nil || time.Since(began) < 250*time.Millisecond {
		t.Fatal(time.Since(began), err)
	}
	last.Close()
	if _, err := alone(t.Context(), filepath.Join(path, "x"), &second); err == nil {
		t.Fatal("a lock that cannot be made is no lock")
	}
}

func TestWhatIsLeftOpen(t *testing.T) {
	var two [2]int
	if err := syscall.Pipe(two[:]); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(two[0])
	defer syscall.Close(two[1])
	if err := keepInherited(); err != nil {
		t.Fatal(err)
	}
	for _, fd := range two {
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Error("a child would have", fd, err)
		}
	}
}

// probe writes in the folder of a program what a program that was taken over can do: probe <its folder> <the miner's process> <its
// address> <folder>...
func probe(args []string) {
	var out []string
	say := func(what string, v any) { out = append(out, fmt.Sprintf("%s: %v", what, v)) }
	why := func(what string, err error) {
		if no := syscall.Errno(0); errors.As(err, &no) {
			err = no
		}
		say(what, err)
	}
	groups, _ := os.Getgroups()
	say("user", []any{os.Getuid(), os.Getgid(), groups})
	status, _ := os.ReadFile("/proc/self/status")
	for line := range strings.Lines(string(status)) {
		if f := strings.Fields(line); slices.Contains([]string{"CapEff:", "CapPrm:", "NoNewPrivs:", "Seccomp_filters:"}, f[0]) {
			out = append(out, strings.Join(f, " "))
		}
	}
	var names []string
	for _, v := range os.Environ() {
		names = append(names, v[:strings.IndexByte(v, '=')])
	}
	slices.Sort(names)
	say("told", names)
	fds, _ := os.ReadDir("/proc/self/fd")
	left := 0
	for _, f := range fds {
		if to, err := os.Readlink("/proc/self/fd/" + f.Name()); err == nil && strings.HasPrefix(to, "/data") {
			left++
		}
	}
	say("files of the miner left open", left)
	_, err := os.ReadFile("/data/key")
	why("a file of the miner", err)
	_, err = os.ReadFile("/proc/" + args[1] + "/environ")
	why("the miner's environment", err)
	_, err = os.ReadFile("/proc/" + strconv.Itoa(os.Getppid()) + "/environ")
	why("the watcher's environment", err)
	pid, _ := strconv.Atoi(args[1])
	why("a signal to the miner", syscall.Kill(pid, 0))
	c, err := net.DialTimeout("tcp", args[2], time.Second)
	if err == nil {
		c.Close()
	}
	why("the miner's port", err)
	var enters []string
	for _, f := range args[3:] {
		if unix.Access(f, unix.X_OK) == nil {
			enters = append(enters, filepath.Base(f))
		}
	}
	say("enters", enters)
	var writes []string
	_ = filepath.WalkDir("/", func(path string, e fs.DirEntry, err error) error {
		if path == "/proc" || path == "/sys" {
			return fs.SkipDir
		}
		if err == nil && e.IsDir() && unix.Access(path, unix.W_OK) == nil {
			writes = append(writes, path)
		}
		return nil
	})
	for _, f := range args[3:] { // the walk cannot list the folder that holds these
		if unix.Access(f, unix.W_OK) == nil && !slices.Contains(writes, f) {
			writes = append(writes, f)
		}
	}
	slices.Sort(writes)
	say("writes in", writes)
	nice, _ := unix.Getpriority(unix.PRIO_PROCESS, 0)
	oom, _ := os.ReadFile("/proc/self/oom_score_adj")
	var ends int32
	_ = unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&ends)), 0, 0, 0)
	say("nice, out of memory, signal at the end of the watcher", []any{20 - nice, strings.TrimSpace(string(oom)), ends})
	for _, what := range []int{unix.RLIMIT_NPROC, unix.RLIMIT_NOFILE, unix.RLIMIT_FSIZE, unix.RLIMIT_CORE} {
		var l unix.Rlimit
		_ = unix.Getrlimit(what, &l)
		say("limit", []uint64{l.Cur, l.Max})
	}
	_ = os.WriteFile(filepath.Join(args[0], "report"), []byte(strings.Join(out, "\n")), 0o600)
}

// Played as root in a container by dendra/onchain-staging/dendra_pod_search_test.sh: it changes the shared folders of the machine.
func TestWhatAProgramCanReach(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("PODTOOL_IN_A_POD") == "" {
		t.Skip("for a container, as root")
	}
	if err := errors.Join(os.Mkdir("/data", 0o700), os.WriteFile("/data/key", []byte("secret"), 0o644), os.Chown("/data", MinerUser, MinerUser), os.MkdirAll("/workspace", 0o755)); err != nil {
		t.Fatal(err)
	}
	if fd, err := syscall.Open("/data/key", syscall.O_RDONLY, 0); err != nil { // without the mark that closes it in a child
		t.Fatal(err)
	} else {
		defer syscall.Close(fd)
	}
	miner := exec.Command("sleep", "60")
	miner.Env = []string{"MINER_SECRET=secret"}
	miner.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: MinerUser, Gid: MinerUser}}
	if err := miner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = miner.Process.Kill(); _ = miner.Wait() }()
	engine, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	syscall.Umask(0o077) // as the pod has it
	o := podOptions{machines: 3, image: "example.org/tool:1@sha256:00", root: "/opt/search-tool", run: "/run/dendra-search", state: "/workspace/dendra-mainnet-search"}
	door, searcher, err := o.programs()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []program{door, searcher} { // both have their folders before one looks
		if err := p.prepare(); err != nil {
			t.Fatal(err)
		}
	}
	const kept, refused, noRight = "CapPrm: 0000000000000000\nCapEff: 0000000000000000\nNoNewPrivs: 1\n", "permission denied", "operation not permitted"
	// Docker has one filter of its own.
	private := "files of the miner left open: 0\na file of the miner: " + refused + "\nthe miner's environment: " + refused + "\nthe watcher's environment: " + refused + "\na signal to the miner: " + noRight + "\n"
	const same = "nice, out of memory, signal at the end of the watcher: [10 1000 9]\nlimit: [1024 1024]\nlimit: [256 256]\nlimit: [16777216 16777216]\nlimit: [0 0]"
	for _, c := range []struct {
		p    program
		want string
	}{
		{searcher, "user: [47131 47131 []]\n" + kept + "Seccomp_filters: 2\ntold: [DENDRA_SEARCH_TOOL_IMAGE GOMAXPROCS GOMEMLIMIT]\n" + private +
			"the miner's port: " + refused + "\nenters: [ask open lease]\nwrites in: [/run/dendra-search/ask /workspace/dendra-mainnet-search]\n" + same},
		{door, "user: [47132 47132 []]\n" + kept + "Seccomp_filters: 1\ntold: [GOMAXPROCS GOMEMLIMIT]\n" + private +
			"the miner's port: <nil>\nenters: [open lease door]\nwrites in: [/opt/search-tool/run/door /run/dendra-search/lease /run/dendra-search/open]\n" + same},
	} {
		c.p.Command = []string{"/podtool", "probe", c.p.folders[0].path, strconv.Itoa(miner.Process.Pid), engine.Addr().String(),
			o.run + "/ask", o.run + "/open", o.run + "/lease", o.root + "/run/door"}
		why, err := c.p.once(t.Context())
		report, _ := os.ReadFile(filepath.Join(c.p.folders[0].path, "report"))
		if got := string(report); err != nil || why != "ended, exit status 0" || got != c.want {
			t.Errorf("%s: %q %v\n%s\nwanted\n%s", c.p.Name, why, err, got, c.want)
		}
	}
	// The miner still has its home.
	try := exec.Command("sh", "-c", "for d in /tmp /var/tmp /dev/shm /run/lock; do touch $d/miner && rm $d/miner || exit 1; done")
	try.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: MinerUser, Gid: MinerUser}}
	if out, err := try.CombinedOutput(); err != nil {
		t.Error("the miner cannot write in the shared folders:", string(out))
	}
	if info, err := os.Stat("/tmp"); err != nil || info.Mode() != fs.ModeDir|fs.ModeSticky|0o775 {
		t.Error(info.Mode(), err)
	}
}
