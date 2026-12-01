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

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// addressPattern is what `keys show -a` prints on success; its checksum is dendrad's (modea/keyring.py::_ADDRESS).
var addressPattern = regexp.MustCompile(`dendra1[0-9a-z]+`)

// run is one `dendrad` call that reads the keyring: its exit code, or -1 when it could not be run (the
// Python rc None: an executable not found, a timeout, an output over its bound), and both streams
// (modea/keyring.py::run). The passphrase goes on stdin only.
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

// Explain is the keyring refusal a dendrad output carries, in words; "" when it carries none
// (modea/keyring.py::explain).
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

// LastLine is the last meaningful line of a dendrad output, at most 300 bytes (modea/keyring.py::last_line).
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

// ReadKey reads the key `name`: (KeyPresent, address), (KeyAbsent, why) or (KeyUnreadable, why). Absent
// needs two readings that agree: dendrad's "not a valid name or address" (or "key not found") without a
// passphrase refusal, and no `<name>.info` on the disk (modea/keyring.py::key_state). dendrad answers a
// missing or wrong passphrase with the words of an absent key; taking it at its word would create a key in
// place of the one it could not open.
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

// ListKeys is every key, read by dendrad and compared with the disk. dendrad answers a wrong passphrase on
// `keys list` with exit 0 and an empty list (measured): an answer that misses a key the disk holds is a
// failed read, never "no key" (modea/keyring.py::list_keys).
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
	var raw []any
	if err := json.Unmarshal([]byte(out), &raw); err != nil || raw == nil && strings.TrimSpace(out) != "[]" {
		return nil, Unreadable("dendrad keys list did not answer a JSON list")
	}
	read := map[string]bool{}
	for _, v := range raw {
		d, ok := v.(map[string]any)
		if !ok {
			return nil, Unreadable("dendrad keys list did not answer a JSON list")
		}
		keys = append(keys, d)
		read[pyStr(d["name"])] = true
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
	if keys == nil {
		keys = []map[string]any{}
	}
	return keys, nil
}
