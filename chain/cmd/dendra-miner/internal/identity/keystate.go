package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// addressPattern is what `keys show -a` prints on success; its checksum is dendrad's.
var addressPattern = regexp.MustCompile(`dendra1[0-9a-z]+`)

// run passes the passphrase only on stdin. It returns both streams and the exit code,
// or -1 on launch failure, timeout or excessive output.
func (k *Keyring) run(before string, args ...string) (int, string, string) {
	out, stderr, err := chaincli.Command(before+k.Input(), args...)
	if err == nil {
		return 0, out, stderr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 && !errors.Is(err, chaincli.ErrOutputBound) {
		return exit.ExitCode(), out, stderr
	}
	return -1, out, stderr + "\n" + err.Error()
}

// Explain returns the keyring refusal in dendrad output, or an empty string.
func Explain(text string) string {
	if strings.Contains(text, "password must be at least") {
		return fmt.Sprintf("the keyring passphrase is shorter than the %d characters dendrad requires", MinPassphrase)
	}
	if strings.Contains(text, "too many failed passphrase attempts") || strings.Contains(text, "incorrect passphrase") {
		return "the keyring passphrase is missing or wrong (dendrad says 'too many failed passphrase " +
			"attempts', and prints it as 'not a valid name or address': the key is there, the " +
			"passphrase does not open it)"
	}
	return ""
}

// LastLine is the last meaningful line of a dendrad output, at most 300 bytes.
func LastLine(text string) string {
	var lines, keep []string
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		lines = append(lines, ln)
		skip := false
		for _, p := range []string{"Usage:", "Flags:", "Global Flags:", "-", "dendrad "} {
			if strings.HasPrefix(ln, p) {
				skip = true
			}
		}
		if !skip {
			keep = append(keep, ln)
		}
	}
	if len(keep) == 0 {
		keep = lines
	}
	if len(keep) == 0 {
		return ""
	}
	s := keep[len(keep)-1]
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// ReadKey requires evidence from disk before declaring a key absent.
// The CLI can report a missing key when the passphrase is wrong.
func (k *Keyring) ReadKey(name string) (KeyState, string) {
	rc, out, stderr := k.run("", append([]string{"keys", "show", name, "-a"}, k.Flags()...)...)
	if m := addressPattern.FindString(out); rc == 0 && m != "" {
		return KeyPresent, m
	}
	if rc < 0 {
		return KeyUnreadable, "dendrad could not be run: " + strings.TrimSpace(stderr)
	}
	text := out + "\n" + stderr
	if cause := Explain(text); cause != "" {
		return KeyUnreadable, cause
	}
	names, err := KeyNames(k.Dir, k.Backend)
	if err != nil {
		return KeyUnreadable, err.Error()
	}
	where := filepath.Join(k.Dir, backendDir(k.Backend))
	for _, n := range names {
		if n == name {
			return KeyUnreadable, fmt.Sprintf("%s.info is in %s and dendrad does not read it: %s", name, where, LastLine(text))
		}
	}
	// SDK v0.54.4 client/keys/show.go::runShowCmd wraps errors with "%s is not a valid name or address: %w";
	// types/errors::ErrKeyNotFound says "key not found". Exit 1 also covers an unread keyring.
	if rc != 0 && (strings.Contains(text, "not a valid name or address") || strings.Contains(text, "key not found")) {
		return KeyAbsent, fmt.Sprintf("no key named %s in %s", name, where)
	}
	return KeyUnreadable, fmt.Sprintf("dendrad keys show %s exited %d: %s", name, rc, LastLine(text))
}

// ListKeys compares the CLI result with disk because a wrong passphrase can produce a successful empty listing.
func (k *Keyring) ListKeys() ([]map[string]any, error) {
	onDisk, err := KeyNames(k.Dir, k.Backend)
	if err != nil {
		return nil, err
	}
	rc, out, stderr := k.run("", append(append([]string{"keys", "list"}, k.Flags()...), "--output", "json")...)
	if cause := Explain(out + "\n" + stderr); cause != "" {
		return nil, &KeyringError{Cause: CausePassphraseRejected, Why: cause}
	}
	if rc != 0 {
		return nil, Unreadable(fmt.Sprintf("dendrad keys list exited %d: %s", rc, LastLine(out+"\n"+stderr)))
	}
	var keys []map[string]any
	if !utf8.ValidString(out) || json.Unmarshal([]byte(out), &keys) != nil || keys == nil {
		return nil, Unreadable("dendrad keys list did not answer a JSON list")
	}
	read := map[string]bool{}
	for _, d := range keys {
		name, ok := d["name"].(string)
		if !ok || strings.TrimSpace(name) == "" || read[name] {
			return nil, Unreadable("key list contains an invalid name")
		}
		read[name] = true
	}
	var missing []string
	for _, n := range onDisk {
		if !read[n] {
			missing = append(missing, n)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		return nil, Unreadable(fmt.Sprintf("the keyring holds %d key(s) and dendrad read %d: %s not read", len(onDisk), len(keys), strings.Join(missing, ", ")))
	}
	return keys, nil
}
