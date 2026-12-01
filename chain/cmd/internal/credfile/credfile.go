// Package credfile reads a secret (an API key, a shared token) from the file a <NAME>_FILE variable names.
//
// On the mainnet host a secret is a file mounted read-only into its container, never an environment variable:
// `docker inspect` shows an environment, and a child process inherits it. The reader is strict. One secret, on one
// line, printable ASCII, at most one line break at the end, at most MaxBytes read; whatever is wrong refuses, and a
// refusal names the variable, never the path it holds nor a byte of the file.
package credfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// file is what Read needs of an open file; a test puts its own in place of the operating system's.
type file interface {
	io.Reader
	io.Closer
	Stat() (os.FileInfo, error)
}

// open opens without waiting: a FIFO has no writer and a plain open of it would block the start for ever. The kind of
// the file is judged after, by Stat.
var open = func(path string) (file, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// MaxBytes bounds what a secret file may hold: a key or a token is a line of `openssl rand -hex 24`, and a file
// larger than this is a mistaken path (a log, a keyring), not a secret.
const MaxBytes = 4096

// Read returns the secret that <name>_FILE names. set is false, with no error, when that variable is empty: the
// caller keeps the environment's value of <name>. Both <name> and <name>_FILE set is a refusal, so the secret is
// named once.
func Read(env func(string) string, name string) (value string, set bool, err error) {
	fileVar := name + "_FILE"
	path := env(fileVar)
	if path == "" {
		return "", false, nil
	}
	if env(name) != "" {
		return "", false, fmt.Errorf("%s and %s are both set: name the secret once, by its file", name, fileVar)
	}
	f, err := open(path)
	if err != nil {
		return "", false, fmt.Errorf("the file %s names cannot be read (%s)", fileVar, kind(err))
	}
	defer f.Close()
	// A secret is a regular file: a directory, a FIFO, a device (/dev/zero never ends) is a mistaken path.
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("the file %s names is not a regular file", fileVar)
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("the file %s names cannot be read (%s)", fileVar, kind(err))
	}
	if len(raw) > MaxBytes {
		return "", false, fmt.Errorf("the file %s names is larger than %d bytes: it holds more than a secret", fileVar, MaxBytes)
	}
	secret := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if secret == "" {
		return "", false, fmt.Errorf("the file %s names is empty: write the secret in it (openssl rand -hex 24)", fileVar)
	}
	// Byte by byte: a secret is what a client sends back in a header, so a byte order mark, a no-break space or any
	// byte outside printable ASCII is a value nobody types, and a client would be refused with no word as to why.
	for i := 0; i < len(secret); i++ {
		if c := secret[i]; c < '!' || c > '~' {
			return "", false, fmt.Errorf("the file %s names holds more than one line, or a byte outside printable ASCII (a "+
				"space, a line break, a control character, a byte order mark): write one secret on one line", fileVar)
		}
	}
	return secret, true, nil
}

// kind names the class of a read failure without the path an os error carries.
func kind(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "does not exist"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, syscall.ENOTDIR):
		return "not a directory"
	case errors.Is(err, syscall.EISDIR):
		return "is a directory"
	}
	return "unreadable"
}
