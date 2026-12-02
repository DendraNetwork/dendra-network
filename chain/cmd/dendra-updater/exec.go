package main

// The commands this tool runs: git (it moves the clone), docker (the heartbeat, the stage's node image),
// and bash for the two texts that are shell by nature (the recorded re-run and the kit's slot library).
// Each is given its arguments as argv, never through a shell, except those two texts.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// runWaitDelay: once a command has exited, or its timeout has killed it, its output is read this much longer,
// then closed. A child it left that keeps the output open does not hold the pass (third review, R1).
var runWaitDelay = 10 * time.Second

// boundTree runs the command in a session of its own (and so a process group of its own, with no controlling
// terminal: a child that would read one fails at once instead of stopping), and bounds the wait for its
// output. A command made by exec.CommandContext is killed at its timeout with its whole group.
func boundTree(c *exec.Cmd, withTimeout bool) {
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if withTimeout {
		c.Cancel = func() error {
			syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			return c.Process.Kill()
		}
	}
	c.WaitDelay = runWaitDelay
}

// afterWait reads the end of a command run by boundTree: a command that exited with success while a child
// it left kept its output open answers its own success, and that child's group is killed.
func afterWait(c *exec.Cmd, err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		if c.Process != nil {
			syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	return err
}

type result struct {
	Out  []byte
	Err  []byte
	Code int // -1 when the command could not start
}

func (r result) ok() bool { return r.Code == 0 }

// text is stdout with carriage returns dropped and the trailing line feeds of a $(...) removed.
func (r result) text() string {
	return strings.TrimRight(strings.ReplaceAll(string(r.Out), "\r", ""), "\n")
}

// both is stdout then stderr, as a 2>&1 would read them.
func (r result) both() string { return strings.TrimRight(string(r.Out)+string(r.Err), "\n") }

func runCmd(dir string, stdin []byte, timeout time.Duration, name string, args ...string) result {
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	boundTree(c, true)
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := afterWait(c, c.Run())
	r := result{Out: out.Bytes(), Err: errb.Bytes()}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			r.Code = ee.ExitCode()
		} else {
			r.Code = -1
			r.Err = append(r.Err, []byte(err.Error())...)
		}
	}
	return r
}

// newCmd is a command with no timeout (the streamed re-run of the join, unbounded as in kit_update.sh): its
// wait for the output is bounded once it has exited (boundTree, afterWait).
func newCmd(dir, name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	boundTree(c, false)
	return c
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 127
}

func have(tool string) bool {
	_, err := exec.LookPath(tool)
	return err == nil
}

// gitIn runs git in a directory, as git -C <dir> does.
func gitIn(dir string, args ...string) result {
	return runCmd("", nil, 10*time.Minute, "git", append([]string{"-C", dir}, args...)...)
}

// firstLines joins the first n lines of a text with spaces, as | head -n | tr '\n' ' ' does.
func firstLines(s string, n int) string {
	ls := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(ls) > n {
		ls = ls[:n]
	}
	return strings.Join(ls, " ")
}
