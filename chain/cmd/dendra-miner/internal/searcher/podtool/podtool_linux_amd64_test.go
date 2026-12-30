package podtool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The test binary answers the verb too: dendra/onchain-staging/dendra_searcher_test.sh runs it as root in a pod of its own, with
// the files of the real tool. The tests below need no root, and TestFilesWithoutAName is played there with root's rights too: without
// them the kernel changes no number.
func TestMain(m *testing.M) {
	switch {
	case len(os.Args) > 1 && os.Args[1] == Verb:
		if _, err := os.Stat("/busy"); err == nil && slices.Contains(os.Args, "--inside") {
			busy()
		}
		if err := Run(context.Background(), os.Args[2:], os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case len(os.Args) > 5 && os.Args[1] == "probe":
		probe(os.Args[2:])
		os.Exit(0)
	case os.Getenv("PODTOOL_TRIES") != "":
		tries()
		os.Exit(0)
	case os.Getenv("PODTOOL_FIRST_ENDS") != "":
		firstEnds()
	}
	os.Exit(m.Run())
}

// busy makes the threads of this process ask for memory until it becomes the program, as they can at any time: the bench tells it to
// with a file, since the program that starts this one hands it no variable.
func busy() {
	for range 4 {
		go func() {
			var held [][]byte
			for range 2000 {
				held = append(held, make([]byte, 256<<10))
				time.Sleep(20 * time.Microsecond)
			}
			runtime.KeepAlive(held)
		}()
	}
}

// The shell sets the limit on memory and hands the program its words as they are.
func TestTheProgramStartsUnderItsLimit(t *testing.T) {
	show := []string{"/bin/sh", "-c", `echo "$(ulimit -v) $(ulimit -Hv) $1"`, "sh", `two  words; $HOME "x"`}
	for _, c := range []struct {
		most uint64
		want string
	}{{addressesMax, `1048576 1048576 two  words; $HOME "x"`}, {0, `unlimited unlimited two  words; $HOME "x"`}} {
		words, err := program{Addresses: c.most, Command: show}.words()
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(words[0], words[1:]...).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.want {
			t.Errorf("limit %d: %v, read %q, wanted %q", c.most, err, got, c.want)
		}
	}
	words, err := program{Addresses: addressesMax, Command: []string{"/usr/bin/env"}}.words()
	if err != nil {
		t.Fatal(err)
	}
	told := exec.Command(words[0], words[1:]...)
	told.Env = []string{"HOME=/tmp", "PATH=/usr/bin:/bin"}
	if out, err := told.CombinedOutput(); err != nil || string(out) != "HOME=/tmp\nPATH=/usr/bin:/bin\n" {
		t.Errorf("the program is told %q, %v", out, err)
	}
	missing := program{Root: "/x", Folder: "/", Addresses: addressesMax, Command: []string{"/nowhere/granian"}}
	if _, err := missing.words(); !errors.Is(err, unix.ENOENT) {
		t.Errorf("a program that is not there: %v", err)
	}
}

// verdict runs the filter as the kernel does, on one call.
func verdict(t *testing.T, arch, call, first uint32) uint32 {
	t.Helper()
	data, a := map[uint32]uint32{0: call, 4: arch, 16: first}, uint32(0)
	filter := socketFilter(unix.AUDIT_ARCH_X86_64)
	for i := 0; i < len(filter); i++ {
		switch f := filter[i]; f.Code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			a = data[f.K]
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
			i += jump(a == f.K, f)
		case unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K:
			i += jump(a >= f.K, f)
		case unix.BPF_RET | unix.BPF_K:
			return f.K
		default:
			t.Fatalf("line %d of the filter is not one of the four kinds", i)
		}
	}
	t.Fatal("the filter ends without an answer")
	return 0
}

func jump(yes bool, f unix.SockFilter) int {
	if yes {
		return int(f.Jt)
	}
	return int(f.Jf)
}

func TestTheCallsOfTheTool(t *testing.T) {
	const here, x32 = unix.AUDIT_ARCH_X86_64, 0x40000000
	for name, c := range map[string]struct {
		arch, call, first uint32
		allowed           bool
	}{
		"a Unix socket":              {here, unix.SYS_SOCKET, unix.AF_UNIX, true},
		"a network socket":           {here, unix.SYS_SOCKET, unix.AF_INET, false},
		"an IPv6 socket":             {here, unix.SYS_SOCKET, unix.AF_INET6, false},
		"a kernel socket":            {here, unix.SYS_SOCKET, unix.AF_NETLINK, false},
		"a host's socket":            {here, unix.SYS_SOCKET, unix.AF_VSOCK, false},
		"a file":                     {here, unix.SYS_READ, 0, true},
		"a call on a second socket":  {here, unix.SYS_CONNECT, unix.AF_INET, true},
		"io_uring":                   {here, unix.SYS_IO_URING_SETUP, 1, false},
		"the socket call of x32":     {here, x32 + unix.SYS_SOCKET, unix.AF_UNIX, false},
		"any call of x32":            {here, x32, 0, false},
		"the socket call of 32 bits": {unix.AUDIT_ARCH_I386, 359, unix.AF_INET, false},
		"any call of 32 bits":        {unix.AUDIT_ARCH_I386, 3, 0, false},
	} {
		want := refuseCall.K
		if c.allowed {
			want = unix.SECCOMP_RET_ALLOW
		}
		if got := verdict(t, c.arch, c.call, c.first); got != want {
			t.Errorf("%s: %#x, wanted %#x", name, got, want)
		}
	}
}

// tries prints what a process can still do once it gave up its sockets and took its limits.
func tries() {
	runtime.LockOSThread()
	if os.Getenv("PODTOOL_TRIES") == "in a pod that allows less" {
		if err := errors.Join(unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: 100, Max: 200}), unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 1 << 20, Max: 1 << 20})); err != nil {
			fmt.Println(err)
		}
	}
	if err := errors.Join(searchTool("").limits(), unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0), giveUpSockets()); err != nil {
		fmt.Println("not confined:", err)
		return
	}
	for _, family := range []int{unix.AF_UNIX, unix.AF_INET, unix.AF_INET6, unix.AF_NETLINK} {
		_, err := unix.Socket(family, unix.SOCK_DGRAM, 0)
		fmt.Println("socket", family, err)
	}
	_, _, no := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, 0, 0)
	fmt.Println("io_uring", no)
	for _, what := range []int{unix.RLIMIT_NPROC, unix.RLIMIT_NOFILE, unix.RLIMIT_FSIZE, unix.RLIMIT_CORE} {
		var l unix.Rlimit
		_ = unix.Getrlimit(what, &l)
		fmt.Println("limit", what, l.Cur, l.Max)
	}
}

func TestTheKernelKeepsTheLimits(t *testing.T) {
	for _, c := range [][3]string{
		{"in a pod", "limit 7 256 256", "limit 1 16777216 16777216"},
		{"in a pod that allows less", "limit 7 200 200", "limit 1 1048576 1048576"},
	} {
		cmd := exec.Command("/proc/self/exe")
		// The limit on threads counts those of this user on the whole machine, so this process must need no more of them.
		cmd.Env = []string{"PODTOOL_TRIES=" + c[0], "GOMAXPROCS=1", "GOGC=off"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		want := []string{
			"socket 1 <nil>", "socket 2 permission denied", "socket 10 permission denied", "socket 16 permission denied", "io_uring permission denied",
			"limit 6 1024 1024", c[1], c[2], "limit 4 0 0",
		}
		if got := strings.Split(strings.TrimSpace(string(out)), "\n"); !slices.Equal(got, want) {
			t.Errorf("%s: got %q\nwanted %q", c[0], got, want)
		}
	}
}

// firstEnds ends the first thread of this process, and goes on with others that hold 50 MB.
func firstEnds() {
	held := make([]byte, 50<<20)
	for i := range held {
		held[i] = 1
	}
	go func() {
		for {
			time.Sleep(time.Hour)
			held[0]++
		}
	}()
	if unix.Gettid() == os.Getpid() { // init locked the first thread to this function
		_, _, _ = unix.RawSyscall(unix.SYS_EXIT, 0, 0, 0)
	}
	fmt.Println("not the first thread")
	os.Exit(1)
}

func init() { runtime.LockOSThread() } // for firstEnds

// The kernel says that a process is a zombie when its first thread has ended. It may have others, with all its memory.
func TestAProcessWhoseFirstThreadEnded(t *testing.T) {
	cmd := exec.Command("/proc/self/exe")
	cmd.Env = []string{"PODTOOL_FIRST_ENDS=1"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid))
	mine := func() (process, bool) {
		all, err := processesOf("/proc", os.Getuid())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(all, func(p process) bool { return p.pid == cmd.Process.Pid })
		if i < 0 {
			return process{}, false
		}
		return all[i], true
	}
	for i := 0; ; i++ {
		if s, _ := readStatus(folder, os.Getuid()); s.ended && s.threads > 1 {
			break
		} else if i == 500 {
			t.Fatalf("its first thread goes on: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p, ok := mine(); !ok || p.memory < 50<<20 {
		t.Errorf("seen %v, with %d MB", ok, p.memory>>20)
	}
	if _, err := nameless("/proc", User, []process{{pid: cmd.Process.Pid}}); err != nil {
		t.Error("a thread that ended holds no file, and is said to hide some:", err)
	}
	// Once all of it ended, and until this test collects it, it is none.
	_ = cmd.Process.Kill()
	for i := 0; ; i++ {
		if s, _ := readStatus(folder, os.Getuid()); s.ended && s.threads <= 1 {
			break
		} else if i == 500 {
			t.Fatalf("it goes on: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := mine(); ok {
		t.Error("a process that ended counts, and no signal would remove it")
	}
	_ = cmd.Wait()
}

func TestFilesWithoutAName(t *testing.T) {
	dir := t.TempDir()
	me := []process{{pid: os.Getpid()}}
	before, err := nameless("/proc", User, me)
	if err != nil {
		t.Fatal(err)
	}
	open := func(size int) *os.File {
		f, err := os.CreateTemp(dir, "")
		if err == nil {
			_, err = f.Write(make([]byte, size))
		}
		if err := errors.Join(err, f.Sync()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	grew := func(what string, want int64) {
		t.Helper()
		if n, err := nameless("/proc", User, me); err != nil || n-before < want || n-before > want+want/8 {
			t.Errorf("%s: %d more, %v, wanted %d", what, n-before, err, want)
		}
	}
	a := open(3 << 20)
	grew("a file that its folder shows", 0)
	if err := os.Remove(a.Name()); err != nil {
		t.Fatal(err)
	}
	grew("the same without its name", 3<<20)
	again, err := unix.Dup(int(a.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(again)
	grew("the same open twice", 3<<20)
	memory, err := unix.MemfdCreate("x", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(memory)
	if _, err := unix.Write(memory, make([]byte, 2<<20)); err != nil {
		t.Fatal(err)
	}
	grew("with one in memory", 5<<20)
	if user, _ := unix.SetfsuidRetUid(-1); user != os.Geteuid() {
		t.Error("the thread keeps the number of the tool's user:", user)
	}
}

func TestTheSecretOfAStart(t *testing.T) {
	one, two := environment(), environment()
	if len(one) != len(settings)+1 || !slices.Equal(one[:len(settings)], settings) || !slices.Equal(two[:len(settings)], settings) {
		t.Fatal(one, two)
	}
	a, b := one[len(settings)], two[len(settings)]
	if !strings.HasPrefix(a, "SEARXNG_SECRET=") || len(a) < len("SEARXNG_SECRET=")+26 || a == b {
		t.Error("two starts have", a, "and", b)
	}
}

func TestWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("this one is about a user without rights")
	}
	err := Run(t.Context(), []string{"--root", t.TempDir()}, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("started by user %d and needs 0", os.Geteuid())) {
		t.Fatal(err)
	}
}

func TestWhatItTakes(t *testing.T) {
	proc := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(proc, name)), 0o755), os.WriteFile(filepath.Join(proc, name), []byte(text), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	write("7/status", "Name:\tgranian\nUid:\t47133\t47133\t47133\t47133\nVmRSS:\t   60000 kB\n")
	write("8/status", "Name:\tUid: 0\nUid:\t47133\t47133\t47133\t47133\nVmRSS:\t   30000 kB\nVmSwap:\t       9 kB\nThreads:\t12\n")
	write("9/status", "Name:\tminer\nUid:\t0\t0\t0\t0\nVmRSS:\t  900000 kB\n")
	write("10/status", "Name:\tnew\nState:\tR (running)\nUid:\t47133\t47133\t47133\t47133\n")
	write("12/status", "Name:\tended\nState:\tZ (zombie)\nUid:\t47133\t47133\t47133\t47133\nThreads:\t1\n")
	write("11/note", "")
	write("self/status", "Uid:\t47133\t47133\t47133\t47133\nVmRSS:\t 1 kB\n")
	got, err := processesOf(proc, User)
	slices.SortFunc(got, func(a, b process) int { return a.pid - b.pid })
	if want := []process{{7, 60000 << 10, 0}, {8, 30000 << 10, 12}, {10, 0, 0}}; err != nil || !slices.Equal(got, want) {
		t.Fatal(got, err)
	}
	write("7/status", "Uid:\t47133\t47133\t47133\t47133\nVmRSS:\t many kB\n")
	if _, err := processesOf(proc, User); err == nil {
		t.Fatal("memory that cannot be read is no memory")
	}
	if _, err := processesOf(filepath.Join(proc, "none"), User); err == nil {
		t.Fatal("a folder that is not there has no process")
	}

	write("7/status", "Uid:\t47133\t47133\t47133\t47133\nVmRSS:\t   60000 kB\n")

	root := t.TempDir()
	tmp, ask := filepath.Join(root, "tmp"), filepath.Join(root, "run/ask")
	if err := errors.Join(os.MkdirAll(filepath.Join(ask, "in"), 0o755), os.WriteFile(filepath.Join(ask, "in", "a"), make([]byte, 700), 0o644),
		os.WriteFile(filepath.Join(ask, "b"), make([]byte, 50), 0o644), os.Symlink("/etc", filepath.Join(ask, "link")),
		syscall.Mkfifo(filepath.Join(ask, "pipe"), 0o644)); err != nil {
		t.Fatal(err)
	}
	if n, err := folderSize(ask); n != 5*4096 || err != nil { // two files, a folder, a link and a pipe: 4 KB each at least
		t.Fatal(n, err)
	}
	if _, _, err := searchTool(root).tooMuch(proc); err == nil {
		t.Fatal("a folder that cannot be read is not an empty one")
	}
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	takes := func(want string) {
		t.Helper()
		if why, running, err := searchTool(root).tooMuch(proc); why != want || running != 3 || err != nil {
			t.Errorf("%q %d %v, wanted %q", why, running, err, want)
		}
	}
	takes("")
	write("10/status", "Name:\tnew\nState:\tR (running)\nUid:\t47133\t47133\t47133\t47133\nThreads:\t52\n")
	takes("")
	write("10/status", "Name:\tnew\nState:\tR (running)\nUid:\t47133\t47133\t47133\t47133\nThreads:\t53\n")
	takes("runs 65 threads, over its 64")
	write("10/status", "Name:\tnew\nState:\tR (running)\nUid:\t47133\t47133\t47133\t47133\n")
	for _, c := range []struct {
		file string
		size int64
		want string
	}{
		{filepath.Join(ask, "in", "a"), 1<<20 - 4*4096, ""},
		{filepath.Join(ask, "in", "a"), 1<<20 - 4*4096 + 1024, "wrote 1025 KB in /run/ask, over its 1024"},
		{filepath.Join(tmp, "a"), 16 << 20, ""},
		{filepath.Join(tmp, "a"), 16<<20 + 1024, "wrote 16385 KB in /tmp, over its 16384"},
	} {
		if err := errors.Join(os.WriteFile(c.file, nil, 0o644), os.Truncate(c.file, c.size)); err != nil {
			t.Fatal(err)
		}
		takes(c.want)
		if c.want != "" {
			_ = os.Truncate(c.file, 0)
		}
	}
	for i := range 4096 { // links take room too, and an empty one is not free
		if err := os.Symlink("x", filepath.Join(tmp, strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	takes("wrote 16388 KB in /tmp, over its 16384")
	if err := errors.Join(os.RemoveAll(tmp), os.Mkdir(tmp, 0o755)); err != nil {
		t.Fatal(err)
	}

	// A process of the list holds this test's own file open.
	f, err := os.Create(filepath.Join(proc, "held"))
	if err == nil {
		_, err = f.Write(make([]byte, 16<<20+1024))
	}
	fd := filepath.Join(proc, "8", "task", "8", "fd")
	if err := errors.Join(err, f.Sync(), os.MkdirAll(fd, 0o755), os.Symlink(fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd()), filepath.Join(fd, "3"))); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	takes("")
	if err := os.Remove(f.Name()); err != nil {
		t.Fatal(err)
	}
	if why, _, err := searchTool(root).tooMuch(proc); err != nil || !regexp.MustCompile(`^holds 16(38[5-9]|39\d) KB in files without a name, over its 16384$`).MatchString(why) {
		t.Error(why, err)
	}
	if err := errors.Join(os.Remove(filepath.Join(fd, "3")), os.Remove(fd), os.WriteFile(fd, nil, 0o644)); err != nil { // not a list
		t.Fatal(err)
	}
	takes("") // a thread without memory has ended
	write("8/task/8/status", "Uid:\t47133\t47133\t47133\t47133\nVmRSS:\t 0 kB\n")
	takes("hides the files that it holds open")
	if err := errors.Join(os.Remove(fd), os.Mkdir(fd, 0o755), os.Symlink(filepath.Join(proc, "7", "status", "none"), filepath.Join(fd, "3"))); err != nil {
		t.Fatal(err)
	}
	takes("hides the files that it holds open") // a list, and a file that nobody may see
	write("8/task/8/status", "Uid:\t47133\t47133\t47133\t47133\n")
	takes("") // the thread ended after its list was read
	if err := os.RemoveAll(fd); err != nil {
		t.Fatal(err)
	}

	write("7/status", "Uid:\t47133\t47133\t47133\t47133\nVmRSS:\t   232144 kB\n") // 256 MB with the 30000 kB of the other
	takes("")
	write("7/status", "Uid:\t47133\t47133\t47133\t47133\nVmRSS:\t   233168 kB\n")
	takes("used 257 MB of memory, over its 256")
}
