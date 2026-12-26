// Package identity holds what one miner identity is made of: the keyring it signs with, its sealed secret
// keys, and the identity the tasks receive (Opened). Step 0 of G73 moved the existing readers here; step 2
// adds the key states, the identity resolution, registration, the owner mode and the `keys` verb (G73
// section 2, section 5.1, section 5.2).
package identity

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

// PassphraseFile is where the passphrase is mounted (modea/keyring.py::PASSPHRASE_FILE).
const PassphraseFile = "/run/dendra-secrets/keyring-passphrase"

// MinPassphrase is dendrad's own floor (modea/keyring.py::MIN_LENGTH, client/input: "password must be at
// least 8 characters").
const MinPassphrase = 8

// The backends and their directories (modea/keyring.py::`DIRS`).
const (
	BackendTest = "test"
	BackendFile = "file"
)

// Keyring is the keyring this process uses, decided from the disk (modea/keyring.py::Keyring).
type Keyring struct {
	Backend string // test or file
	Dir     string // the keyring directory dendrad is pointed at
	Pass    string // the passphrase, "" when none was found
	Source  string // file, env or none
	State   string // the disk state: test, file or none
	// PassFile is the passphrase file looked at, for the messages.
	PassFile string
	Warnings []string
}

// Flags are the keyring flags every call that reads a key carries: the directory is always named, since
// the backend was chosen by looking at it (modea/keyring.py::Keyring.flags).
func (k *Keyring) Flags() []string {
	return []string{"--keyring-backend", k.Backend, "--keyring-dir", k.Dir}
}

// Input is what a call is handed on stdin: the passphrase once per prompt for `file`, nothing for `test`
// (modea/keyring.py::Keyring.stdin, STDIN_COPIES = 2).
func (k *Keyring) Input() string {
	if k.Backend != BackendFile || k.Pass == "" {
		return ""
	}
	return k.Pass + "\n" + k.Pass + "\n"
}

// SealWith is the passphrase the key files are written under: the keyring's in `file` mode; under `test`,
// only one given explicitly by DENDRA_MINER_PASSPHRASE (modea/keyring.py::Keyring.seal_with).
func (k *Keyring) SealWith() string {
	if k.Backend == BackendFile || k.Source == "env" {
		return k.Pass
	}
	return ""
}

// OpenWith is the passphrase a key file is opened with: whatever passphrase is available
// (modea/keyring.py::Keyring.open_with).
func (k *Keyring) OpenWith() string { return k.Pass }

// DefaultDir is the keyring directory dendrad would use: DENDRA_KEYRING_DIR, else DENDRA_HOME, else
// ~/.dendra (modea/keyring.py::default_dir).
func DefaultDir() string {
	if d := strings.TrimSpace(os.Getenv("DENDRA_KEYRING_DIR")); d != "" {
		return d
	}
	if d := strings.TrimSpace(os.Getenv("DENDRA_HOME")); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dendra")
}

// KeyringDirFor is the keyring directory of a keys directory: DENDRA_KEYRING_DIR, else <keydir>/cosmos
// (modea/keyring.py::_keyring_dir_for).
func KeyringDirFor(keydir string) string {
	if d := strings.TrimSpace(os.Getenv("DENDRA_KEYRING_DIR")); d != "" {
		return d
	}
	return filepath.Join(keydir, "cosmos")
}

func backendDir(backend string) string { return "keyring-" + backend }

// regularFiles lists the regular files of path, following links as os.path.isfile does; nil when path does
// not exist. A directory that exists and cannot be listed is unreadable: an unlisted keyring is not an empty
// one (modea/keyring.py::_files).
func regularFiles(path string) ([]string, error) {
	rows, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, Unreadable(fmt.Sprintf("%s cannot be listed (%v)", path, err))
	}
	var out []string
	for _, r := range rows {
		if st, err := os.Stat(filepath.Join(path, r.Name())); err == nil && st.Mode().IsRegular() {
			out = append(out, r.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// holds lists what a backend directory holds that makes it a keyring (modea/keyring.py::_holds).
func holds(dir, backend string) ([]string, error) {
	files, err := regularFiles(filepath.Join(dir, backendDir(backend)))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range files {
		if strings.HasSuffix(n, ".info") || strings.HasSuffix(n, ".address") || (backend == BackendFile && strings.HasSuffix(n, "keyhash")) {
			out = append(out, n)
		}
	}
	return out, nil
}

// DiskState is test, file, both or none: a directory that exists but is empty counts as absent, since
// `dendrad keys list` creates one on an empty keyring directory (modea/keyring.py::disk_state).
func DiskState(dir string) (string, error) {
	t, err := holds(dir, BackendTest)
	if err != nil {
		return "", err
	}
	f, err := holds(dir, BackendFile)
	if err != nil {
		return "", err
	}
	switch {
	case len(t) > 0 && len(f) > 0:
		return "both", nil
	case len(f) > 0:
		return BackendFile, nil
	case len(t) > 0:
		return BackendTest, nil
	}
	return "none", nil
}

// KeyNames are the names of the keys a backend directory holds, from its `<name>.info` files
// (modea/keyring.py::key_names).
func KeyNames(dir, backend string) ([]string, error) {
	files, err := holds(dir, backend)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range files {
		if strings.HasSuffix(n, ".info") {
			out = append(out, strings.TrimSuffix(n, ".info"))
		}
	}
	return out, nil
}

// passphrase reads the passphrase from its file, else from DENDRA_MINER_PASSPHRASE, else none. A file that
// exists and cannot be used is a refusal: it is a passphrase that was meant to be there, and reading it as
// none would choose the clear keyring for a new key (modea/keyring.py::read_passphrase).
func passphrase() (value, source, path string, err error) {
	path = config.Env("DENDRA_KEYRING_PASSPHRASE_FILE", PassphraseFile)
	fromEnv := os.Getenv("DENDRA_MINER_PASSPHRASE")
	b, rerr := os.ReadFile(path)
	if rerr != nil {
		if !os.IsNotExist(rerr) {
			return "", "", path, &KeyringError{Cause: CausePassphraseUnreadable, Why: fmt.Sprintf("%s exists but cannot be read (%v)", path, rerr)}
		}
		if fromEnv != "" {
			return fromEnv, "env", path, nil
		}
		return "", "none", path, nil
	}
	v := strings.TrimRight(string(b), "\r\n")
	if len(b) > 4096 || !utf8.Valid(b) || v == "" || strings.ContainsAny(v, "\r\n") {
		return "", "", path, &KeyringError{Cause: CausePassphraseUnreadable, Why: path + " is not a one-line UTF-8 passphrase of at most 4096 bytes"}
	}
	if fromEnv != "" && fromEnv != v {
		return "", "", path, &KeyringError{Cause: CausePassphraseConflict, Why: path + " and DENDRA_MINER_PASSPHRASE hold different passphrases"}
	}
	return v, "file", path, nil
}

// ReadPassphrase is the passphrase alone, its source (file, env or none) and the file looked at.
func ReadPassphrase() (string, string, string, error) { return passphrase() }

// OpenKeyring decides the keyring from the disk, never from a setting (modea/keyring.py::resolve):
//
//	keyring-test holds keys, keyring-file nothing   -> test
//	keyring-file holds anything                      -> file, and the passphrase is required
//	both hold something                              -> refused: two keyrings are two possible identities
//	neither holds anything                           -> file when the passphrase file is there, test otherwise
func OpenKeyring(dir string) (*Keyring, error) {
	state, err := DiskState(dir)
	if err != nil {
		return nil, err
	}
	if state == "both" {
		return nil, &KeyringError{Cause: CauseAmbiguous, Why: filepath.Join(dir, backendDir(BackendTest)) + " and " + filepath.Join(dir, backendDir(BackendFile)) + " both hold keys"}
	}
	pass, source, path, err := passphrase()
	if err != nil {
		return nil, err
	}
	k := &Keyring{Dir: dir, Pass: pass, Source: source, State: state, PassFile: path}
	if source == "env" {
		k.Warnings = append(k.Warnings, "the passphrase comes from DENDRA_MINER_PASSPHRASE: an environment variable is readable by 'docker inspect' and in /proc/<pid>/environ. The kit reads it from a file instead ("+path+").")
	}
	if state == BackendFile || (state == "none" && source == "file") {
		if pass == "" {
			why := filepath.Join(dir, backendDir(BackendFile)) + " is encrypted and " + path + " does not exist"
			if state == BackendFile {
				why += " (nor is DENDRA_MINER_PASSPHRASE set)"
			}
			return nil, &KeyringError{Cause: CausePassphraseMissing, Why: why}
		}
		if utf8.RuneCountInString(pass) < MinPassphrase {
			return nil, &KeyringError{Cause: CausePassphraseUnreadable, Why: fmt.Sprintf("the passphrase is shorter than the %d characters dendrad requires", MinPassphrase)}
		}
		k.Backend = BackendFile
		return k, nil
	}
	k.Backend = BackendTest
	clearNote := "the miner's keyring is the test keyring (" + filepath.Join(dir, backendDir(BackendTest)) + "): its key is stored unencrypted, in the miner-keys volume and in every backup of it."
	if state == BackendTest && source == "file" {
		clearNote += " A passphrase is available. Review the migration with " + hostcmd.Miner("keys plan "+dir) + "."
	} else if state == "none" {
		clearNote += " No passphrase file at " + path + ", so a new key is created unencrypted."
	}
	k.Warnings = append(k.Warnings, clearNote)
	return k, nil
}

// ResolveKeyring is OpenKeyring for the readers of step 0 (the daemon and the judge): the backend and the
// passphrase.
func ResolveKeyring(dir string) (string, string, error) {
	k, err := OpenKeyring(dir)
	if err != nil {
		return "", "", err
	}
	return k.Backend, k.Pass, nil
}

// KeyState is the state of one key in the keyring: present, absent or unreadable, never two states
// (miner.py::keys_addr, modea/keyring.py::key_state). Only Absent may lead to a creation
// (ObtainKey). The Python "not run" (dendrad could not be started) is Unreadable here, with its reason:
// the Python callers treat it as not absent, and so does every caller here.
type KeyState int

const (
	// KeyUnreadable is the state of a key that could not be read: a passphrase refused, absent or wrong.
	KeyUnreadable KeyState = iota
	// KeyAbsent is a key that two readings agree is not there.
	KeyAbsent
	// KeyPresent is a key that was read.
	KeyPresent
)

func (s KeyState) String() string {
	switch s {
	case KeyAbsent:
		return "absent"
	case KeyPresent:
		return "present"
	}
	return "unreadable"
}
