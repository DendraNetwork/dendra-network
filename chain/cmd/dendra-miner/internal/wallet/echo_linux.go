//go:build linux

package wallet

import "golang.org/x/sys/unix"

// echoOff turns off the echo of the terminal fd and returns what puts its settings back as they were. Only the echo
// changes: the line discipline still reads a whole line, as term.ReadPassword expects.
func echoOff(fd int) (func(), error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	quiet := *old
	quiet.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &quiet); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, old) }, nil
}
