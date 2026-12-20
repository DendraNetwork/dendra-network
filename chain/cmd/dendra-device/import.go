package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
)

func recoveryWords(e *env) (string, error) {
	const limit = 4096
	var phrase string
	if e.stdinTerminal == nil {
		return "", errors.New("cannot identify the recovery input")
	}
	if e.stdinTerminal() {
		line, err := e.readSecret("Recovery words: ")
		if err != nil {
			return "", errors.New("could not read the recovery words")
		}
		phrase = line
	} else {
		raw, err := io.ReadAll(io.LimitReader(e.stdin, limit+1))
		defer clear(raw)
		if err != nil {
			return "", errors.New("could not read the recovery words")
		}
		phrase = string(raw)
	}
	words := strings.Fields(phrase)
	if len(phrase) > limit || len(words) != 24 {
		return "", errors.New("enter a 24-word recovery phrase")
	}
	return strings.Join(words, " "), nil
}

var errKeyInUse = errors.New("the device key is in use")

// Keep the signer lock for copies of the key in separate device homes. Lock
// the journal as well, even when the processes use different config dirs.
func (e *env) lockAccount(addr, journalPath string) (func(), error) {
	base, err := e.configDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(base, "dendra-device", "locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	unlockAccount, err := lockFile(filepath.Join(dir, addr+".lock"))
	if err != nil {
		return nil, err
	}
	unlockJournal, err := lockJournal(journalPath)
	if err != nil {
		unlockAccount()
		return nil, err
	}
	return func() {
		unlockJournal()
		unlockAccount()
	}, nil
}

func lockFile(path string) (func(), error) {
	lock := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_RDWR))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errKeyInUse
	}
	return func() { _ = lock.Close() }, nil
}
