package podtool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// program is one program of the search. A child of this process reads the fields with a capital from its argument, which every user
// of the pod can see, gives up its rights, and becomes it.
type program struct {
	Name      string
	User      int
	Root      string // the folder that it takes for root, or "" for the pod's
	Folder    string // where it starts, seen from there
	UnixOnly  bool   // every other socket is refused to it
	Addresses uint64 // the most that one of its processes may reserve, or 0
	Command   []string

	environment func() []string // all of it: nothing of the pod's is added
	folders     []folder
	heard       bool // the last line it prints is kept, for the sentence that says that it ended
}

// folder is one that a program can write in.
type folder struct {
	path  string
	group int
	mode  os.FileMode
	most  int64 // bytes
	kept  bool  // from one start to the next. The others are emptied
}

func (p program) keep(ctx context.Context, say io.Writer) error {
	// The kernel ends a child with the thread that started it, not with the process.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return again(ctx, p.Name, say, func() (string, error) {
		if err := p.prepare(); err != nil {
			return "", err
		}
		why, err := p.once(ctx)
		return why, errors.Join(err, stopAll(p.User))
	})
}

// prepare leaves nothing of the program that ran before: no process, such as those of a watcher that was killed, and nothing in
// its folders but in the one it keeps.
func (p program) prepare() error {
	if err := stopAll(p.User); err != nil {
		return err
	}
	for _, f := range p.folders {
		if f.kept {
			if err := f.own(p.User); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(f.path, 0o755); err != nil {
			return err
		}
		entries, err := os.ReadDir(f.path)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(f.path, e.Name())); err != nil {
				return err
			}
		}
		if err := f.give(p.User); err != nil {
			return err
		}
	}
	return nil
}

func (f folder) give(user int) error {
	return errors.Join(os.Lchown(f.path, user, f.group), os.Chmod(f.path, f.mode))
}

// own makes a folder that is kept, once. Later it is only looked at: it is on the miner's volume, and root changes nothing
// where another program could have put a link.
func (f folder) own(user int) error {
	if err := os.Mkdir(f.path, 0o700); err == nil {
		return f.give(user)
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(f.path)
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || !info.IsDir() || int(st.Uid) != user {
		return fmt.Errorf("%s is not a folder of user %d: move it away, then restart the pod", f.path, user)
	}
	return nil
}

// once runs the program until it ends, takes too much or ctx ends, and says which. The error is for a pod where it cannot run, or
// where it cannot be watched.
func (p program) once(ctx context.Context) (string, error) {
	argument, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer r.Close()
	cmd := exec.Command("/proc/self/exe", Verb, "--inside", string(argument))
	cmd.Env = p.environment()
	cmd.ExtraFiles = []*os.File{w}
	cmd.WaitDelay = time.Second // a process that it left behind can hold its output
	said := &lastLine{}
	if p.heard {
		cmd.Stdout, cmd.Stderr = said, said
	}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return "", err
	}
	// It ends without a word when the process becomes the program.
	refusal, _ := io.ReadAll(io.LimitReader(r, 4096))
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	if len(refusal) > 0 {
		<-ended
		return "", errors.New(string(refusal))
	}
	end := func() string { return "ended, " + cmd.ProcessState.String() + said.quoted() }
	look := time.NewTicker(between)
	defer look.Stop()
	for {
		select {
		case <-ctx.Done():
			return "was told to stop", nil
		case <-ended:
			return end(), nil
		case <-look.C:
		}
		why, running, err := p.tooMuch("/proc")
		if err != nil || why != "" {
			return why, err
		}
		if running == 0 {
			select {
			case <-ended:
				return end(), nil
			case <-time.After(2 * time.Second):
				return "", fmt.Errorf("no process of user %d is seen while the %s runs, so it is not used", p.User, p.Name)
			}
		}
	}
}

// lastLine keeps the end of what a program prints. The log of a pod is read by the tools that manage it, so no line of a
// program that reads strangers' pages goes there as it is.
type lastLine struct {
	mu   sync.Mutex
	text []byte
}

const lineMax = 300

func (l *lastLine) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text = append(l.text, b[max(0, len(b)-2*lineMax):]...)
	l.text = append([]byte(nil), l.text[max(0, len(l.text)-2*lineMax):]...)
	return len(b), nil
}

func (l *lastLine) quoted() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := strings.TrimSpace(string(l.text))
	line = line[strings.LastIndexByte(line, '\n')+1:]
	if line == "" {
		return ""
	}
	return fmt.Sprintf(", after %q", line[:min(len(line), lineMax)])
}

func stopAll(user int) error {
	for range 50 {
		all, err := processesOf("/proc", user)
		if err != nil {
			return err
		}
		left := 0
		for _, p := range all {
			if err := syscall.Kill(p.pid, syscall.SIGKILL); err == nil {
				left++
			}
		}
		if left == 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("processes of user %d do not stop", user)
}

// become makes this process a program. It returns only when it could not, and then says why on the pipe that its parent reads.
func become(argument string) error {
	syscall.CloseOnExec(3)
	var p program
	err := json.Unmarshal([]byte(argument), &p)
	if err == nil && len(p.Command) == 0 {
		err = errors.New("no program is named")
	}
	if err == nil {
		err = p.confine()
	}
	_, _ = io.WriteString(os.NewFile(3, "parent"), err.Error())
	return err
}

func (p program) confine() error {
	runtime.LockOSThread() // the filter holds for one thread: the one that becomes the program
	type step struct {
		what string
		do   func() error
	}
	steps := []step{
		// The most there is. With less, an engine that fills the pod would go before these small programs. A pod can have this number
		// from its host, and may not go below it.
		{"to be the first to go when memory runs out", func() error { return os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0) }},
		{"to let the miner go first", func() error { return unix.Setpriority(unix.PRIO_PROCESS, 0, 10) }},
	}
	if p.Root != "" {
		steps = append(steps, step{"to take its folder for root", func() error { return syscall.Chroot(p.Root) }})
	}
	steps = append(steps,
		step{"to enter the folder of the program", func() error { return os.Chdir(p.Folder) }},
		step{"to leave its groups", func() error { return syscall.Setgroups([]int{}) }},
		step{"to change its group", func() error { return syscall.Setgid(p.User) }},
		step{"to change its user", func() error { return syscall.Setuid(p.User) }},
		// After the change of user, which makes the kernel forget it.
		step{"to end with the program that watches it", func() error {
			return unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0)
		}},
		step{"to give up every right it could gain", func() error { return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) }},
	)
	if p.UnixOnly {
		steps = append(steps, step{"to give up every socket but the Unix ones", giveUpSockets})
	}
	steps = append(steps, step{"to limit its files and its threads", p.limits})
	for _, s := range steps {
		if err := s.do(); err != nil {
			return fmt.Errorf("this pod does not allow the %s %s: %w", p.Name, s.what, err)
		}
	}
	words, err := p.words()
	if err == nil {
		err = syscall.Exec(words[0], words, os.Environ())
	}
	if p.Root != "" {
		return fmt.Errorf("%s in %s: %w", p.Command[0], p.Root, err)
	}
	return fmt.Errorf("%s: %w", p.Command[0], err)
}

// Apply the memory limit in the smaller, single-threaded launcher.
func (p program) words() ([]string, error) {
	if p.Addresses == 0 {
		return p.Command, nil
	}
	if err := unix.Access(p.Command[0], unix.X_OK); err != nil { // the shell would keep it to itself
		return nil, err
	}
	var pod unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &pod); err != nil {
		return nil, err
	}
	most := strconv.FormatUint(min(p.Addresses, pod.Max)/1024, 10)
	added := []string{"PWD", "OLDPWD", "SHLVL"} // by the shell, to what the program is told
	start := `ulimit -v "$1" && shift && unset ` + strings.Join(added, " ") + ` && exec "$@"`
	return append([]string{"/bin/sh", "-c", start, "sh", most}, p.Command...), nil
}

func (p program) limits() error {
	all := []struct {
		what int
		most uint64
	}{{unix.RLIMIT_NPROC, threadsHost}, {unix.RLIMIT_NOFILE, openMax}, {unix.RLIMIT_FSIZE, fileMax}, {unix.RLIMIT_CORE, 0}}
	for _, l := range all {
		var pod unix.Rlimit
		if err := unix.Getrlimit(l.what, &pod); err != nil {
			return err
		}
		most := min(l.most, pod.Max) // a pod can allow less, and never lets it go up
		if err := unix.Setrlimit(l.what, &unix.Rlimit{Cur: most, Max: most}); err != nil {
			return err
		}
	}
	return nil
}

var refuseCall = unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EACCES)}

var machines = map[string]uint32{"amd64": unix.AUDIT_ARCH_X86_64, "arm64": unix.AUDIT_ARCH_AARCH64}

// socketFilter reads the call's number at 0, the kind of machine at 4 and the first argument at 16 (struct seccomp_data).
func socketFilter(machine uint32) []unix.SockFilter {
	return []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: machine, Jt: 1},
		refuseCall, // the calls of 32-bit programs have other numbers
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 0x40000000, Jf: 1},
		refuseCall, // so have those of the x32 kind
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_IO_URING_SETUP, Jf: 1},
		refuseCall, // it opens sockets without the call below
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_SOCKET, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 16},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.AF_UNIX, Jt: 1},
		refuseCall,
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
}

func giveUpSockets() error {
	machine, ok := machines[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("the filter does not know %s", runtime.GOARCH)
	}
	filter := socketFilter(machine)
	p := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// The address is taken in the system call itself: a function called in between could move what it points to.
	if _, _, errno := unix.Syscall6(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&p)), 0, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
