package wallet

import (
	"bufio"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// Terminal is the interactive terminal of the machine: the only place a word of the wallet is shown or typed.
type Terminal interface {
	io.Writer
	// Line reads one line, shown as it is typed (an Enter, a menu choice, never a word of the phrase).
	Line(prompt string) (string, error)
	// Hidden reads one line that is not shown as it is typed: a word of the phrase.
	Hidden(prompt string) (string, error)
}

// RentedHostEnv and RentedHostFile are the flag of a host that is not the miner's own machine (decision 4): the pod
// image and the HiveOS package set it, and the kit, which cannot tell a rented host by itself, then refuses to show or
// read a word of the wallet. Either one sets it; a file that cannot be read sets it too (a security criterion has no
// default).
const RentedHostEnv = "DENDRA_RENTED_HOST"

// RentedHostFile is the file form of the flag (docker/Dockerfile.cloud writes it); a variable for the tests.
var RentedHostFile = "/etc/dendra/rented-host"

// RentedHost is "" on the miner's own machine, else why the words are refused here.
func RentedHost(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv(RentedHostEnv)); v != "" && v != "0" {
		return RentedHostEnv + " is set: this host is not the miner's own machine (a rented pod or a HiveOS rig)"
	}
	if _, err := os.Lstat(RentedHostFile); err == nil {
		return RentedHostFile + " exists: this host is not the miner's own machine (a rented pod or a HiveOS rig)"
	} else if !errors.Is(err, fs.ErrNotExist) {
		return RentedHostFile + " cannot be read (" + err.Error() + "), so a rented host cannot be ruled out"
	}
	return ""
}

// ErrNoTerminal is the refusal outside an interactive terminal: the words would reach a pipe, a file or a log.
var ErrNoTerminal = errors.New("this is not an interactive terminal: the 24 words are shown and typed on the miner's own terminal only, never through a pipe, a file or a log (run it from a terminal, as in " + hostcmd.Miner("wallet sign") + ")")

// IsTerminal is the check of the standard input and output; a variable so that a test can run the flows on a
// fabricated terminal, and the real check is held by TestWalletRefusesAPipe.
var IsTerminal = func(in, out *os.File) bool {
	return term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd()))
}

// tty is the process's own terminal: standard input and output, both terminals.
type tty struct {
	in  *os.File
	out io.Writer
	r   *bufio.Reader
}

// OpenTerminal is the process's terminal, or ErrNoTerminal. A signal while a hidden line is read puts the terminal
// back as it was (echo on) before the process ends.
func OpenTerminal() (Terminal, func(), error) {
	if !IsTerminal(os.Stdin, os.Stdout) {
		return nil, func() {}, ErrNoTerminal
	}
	t := &tty{in: os.Stdin, out: os.Stdout, r: bufio.NewReader(os.Stdin)}
	fd := int(t.in.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return nil, func() {}, ErrNoTerminal
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			_ = term.Restore(fd, state)
			fmt.Fprintln(t.out, "\nstopped: nothing was signed, and no word or key was written")
			os.Exit(130)
		case <-done:
		}
	}()
	return t, func() { signal.Stop(sig); close(done); _ = term.Restore(fd, state) }, nil
}

func (t *tty) Write(p []byte) (int, error) { return t.out.Write(p) }

func (t *tty) Line(prompt string) (string, error) {
	fmt.Fprint(t.out, prompt)
	s, err := t.r.ReadString('\n')
	if err != nil && s == "" {
		return "", errors.New("the terminal was closed")
	}
	return strings.TrimSpace(s), nil
}

// Hidden turns the echo off before it writes the prompt: a terminal echoes a key when it arrives, so a word typed
// right after the prompt, or pasted, would be shown if the echo went off only when term.ReadPassword starts to read.
// A terminal whose echo cannot be turned off reads no word.
func (t *tty) Hidden(prompt string) (string, error) {
	fd := int(t.in.Fd())
	restore, err := echoOff(fd)
	if err != nil {
		return "", errors.New("the terminal's echo cannot be turned off, so no word is read: " + err.Error())
	}
	defer restore()
	fmt.Fprint(t.out, prompt)
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(t.out)
	defer clear(b)
	if err != nil {
		return "", errors.New("the terminal was closed")
	}
	return strings.ToLower(strings.TrimSpace(string(b))), nil
}

// ClearScreen erases the screen and its scrollback, where the terminal allows it, once the words are written down.
const ClearScreen = "\x1b[2J\x1b[3J\x1b[H"
