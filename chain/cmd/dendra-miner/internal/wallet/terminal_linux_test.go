package wallet

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// promptProbe is the output of a test terminal. When the prompt of a word is written, it reads whether the terminal
// still echoes, at that very moment, and only then types the word on the master, as an owner who types right after the
// prompt (or a paste) does: a terminal echoes a key when it arrives, so a word that arrives while the echo is on is
// shown, whatever the reader does afterwards.
type promptProbe struct {
	fd      int
	master  *os.File
	word    string
	echoOn  []bool
	readErr error
}

func (p *promptProbe) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(" of 24: ")) {
		tio, err := unix.IoctlGetTermios(p.fd, unix.TCGETS)
		if err != nil {
			p.readErr = err
		} else {
			p.echoOn = append(p.echoOn, tio.Lflag&unix.ECHO != 0)
		}
		if _, err := p.master.Write([]byte(p.word + "\n")); err != nil {
			p.readErr = err
		}
	}
	return len(b), nil
}

// A word typed right after its prompt is never shown: the echo is off before the prompt is written, not only once
// term.ReadPassword starts to read (sign2 of dendra_wallet_owner_disposable_test.sh showed `word 6 of 24: agent` on a
// loaded machine). After the word, the terminal echoes again.
func TestHiddenTurnsTheEchoOffBeforeItsPrompt(t *testing.T) {
	master, slave := openPty(t)
	probe := &promptProbe{fd: int(slave.Fd()), master: master, word: "agent"}
	tt := &tty{in: slave, out: probe, r: bufio.NewReader(slave)}
	w, err := tt.Hidden("  word 6 of 24: ")
	if err != nil || probe.readErr != nil {
		t.Fatalf("the hidden read failed: %v, the probe: %v", err, probe.readErr)
	}
	if w != "agent" {
		t.Fatalf("the word read is %q, not the word typed", w)
	}
	if len(probe.echoOn) != 1 || probe.echoOn[0] {
		t.Fatalf("the terminal echoed when the prompt was written (echo at each prompt: %v): the word typed after it is shown", probe.echoOn)
	}
	tio, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil || tio.Lflag&unix.ECHO == 0 {
		t.Fatalf("the terminal does not echo again after the word (err %v)", err)
	}
}

// openPty is a pseudo-terminal from /dev/ptmx: its master, and its slave, which term.IsTerminal and term.GetState take
// for a real terminal. The slave comes from TIOCGPTPEER, so no path under /dev/pts is opened by name.
func openPty(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("no pseudo-terminal on this host: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		m.Close()
		t.Fatalf("the pseudo-terminal cannot be unlocked: %v", err)
	}
	fd, err := unix.IoctlRetInt(int(m.Fd()), unix.TIOCGPTPEER)
	if err != nil {
		m.Close()
		t.Fatalf("the pseudo-terminal's slave cannot be opened: %v", err)
	}
	s := os.NewFile(uintptr(fd), "pty-slave")
	t.Cleanup(func() { s.Close(); m.Close() })
	return m, s
}

// The case a pipe test does not reach: the input is a terminal, the output is redirected to a file or a pipe
// (`dendra-miner wallet create > log`, a `docker exec` whose output is captured). term.GetState accepts the input, so
// only the check of the output keeps the 24 words out of that file. OpenTerminal must refuse; on the same terminal for
// both, it opens, which shows the input is taken for a terminal.
func TestOpenTerminalRefusesARedirectedOutput(t *testing.T) {
	_, slave := openPty(t)
	if !term.IsTerminal(int(slave.Fd())) {
		t.Fatal("the pseudo-terminal is not taken for a terminal: the test proves nothing")
	}
	savedIn, savedOut := os.Stdin, os.Stdout
	defer func() { os.Stdin, os.Stdout = savedIn, savedOut }()
	os.Stdin = slave

	os.Stdout = slave
	_, done, err := OpenTerminal()
	if err != nil {
		t.Fatalf("a terminal on both sides was refused: %v", err)
	}
	done()

	file, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	os.Stdout = file
	if _, _, err := OpenTerminal(); !errors.Is(err, ErrNoTerminal) {
		t.Fatalf("a terminal input with its output in a file was taken for a terminal: %v", err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	os.Stdout = w
	if _, _, err := OpenTerminal(); !errors.Is(err, ErrNoTerminal) {
		t.Fatalf("a terminal input with its output in a pipe was taken for a terminal: %v", err)
	}
}
