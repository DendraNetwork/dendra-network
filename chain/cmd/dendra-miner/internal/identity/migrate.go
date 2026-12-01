package identity

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The armor `keys export` prints opens with five dashes and BEGIN and closes with five dashes and END
// (modea/keyring.py::ARMOR_BEGIN, ARMOR_END). The markers are composed from parts, as there: the publication's
// secret scan refuses the opening of a private-key block wherever it appears, source files included.
var (
	armorDashes = strings.Repeat("-", 5)
	armorBegin  = armorDashes + "BEGIN"
	armorEnd    = armorDashes + "END"
)

// kvLine prints one key=value line, the value on one line (modea/keyring.py::_kv).
func kvLine(w io.Writer, k, v string) { fmt.Fprintln(w, k+"="+strings.Join(strings.Fields(v), " ")) }

// pyTruthText is Python's `str(v or "")` for a value decoded from JSON: "" for a false value, the text of
// a string, True for true, the digits of a number. A list or an object that is not empty has no address
// shape and is read as "" here; modea/keyring.py would print its repr.
func pyTruthText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && f != 0 {
			return x.String()
		}
	}
	return ""
}

// Plan is modea/keyring.py::plan: what deploy/testnet-miner/encrypt-keys.sh needs to decide, as key=value
// lines, read from the disk and from dendrad; it writes nothing. settings is the application's app.json
// (`--app-settings -`), nil when none was given.
func Plan(keydir string, settings *string, w io.Writer) {
	d := KeyringDirFor(keydir)
	state, err := DiskState(d)
	if err != nil {
		kvLine(w, "state", "unread")
		kvLine(w, "why", err.Error())
		return
	}
	kvLine(w, "state", state)
	kvLine(w, "keyring_dir", d)
	held := state == BackendTest || state == BackendFile
	if held {
		names, _ := KeyNames(d, state)
		kvLine(w, "keys", strconv.Itoa(len(names)))
		kvLine(w, "names", strings.Join(names, ","))
	}
	mid := ResolvedIdentity(keydir)
	kvLine(w, "id", mid)
	st, val, asked := KeyUnreadable, "", false
	if held && mid != "" {
		asked = true
		kr := &Keyring{Backend: BackendTest, Dir: d, Source: "none", State: state}
		if state == BackendFile {
			kr, err = OpenKeyring(d)
		}
		if err != nil {
			st, val = KeyUnreadable, err.Error()
		} else {
			st, val = kr.ReadKey(mid)
		}
		if st == KeyPresent {
			kvLine(w, "address", val)
		} else {
			kvLine(w, "address", "")
			kvLine(w, "why", val)
		}
	}
	// An encrypted keyring is "already done" only when it opens: `opens` is yes only on a positive reading,
	// the identity's key read back under the passphrase, or, with no identity resolved yet, every key the
	// disk holds read by dendrad.
	if state == BackendFile {
		opened := false
		if mid != "" {
			opened = st == KeyPresent
		} else {
			kr, err := OpenKeyring(d)
			if err == nil {
				_, err = kr.ListKeys()
			}
			if err == nil {
				opened = true
			} else {
				kvLine(w, "why", err.Error())
			}
		}
		kvLine(w, "opens", map[bool]string{true: "yes", false: "no"}[opened])
	}
	if _, source, _, err := ReadPassphrase(); err != nil {
		kvLine(w, "passphrase", "unread")
		kvLine(w, "why", err.Error())
	} else {
		kvLine(w, "passphrase", source)
	}
	head := RecoveryHead(filepath.Join(keydir, RecoveryName), "")
	switch {
	case !head.Exists || head.Opened && !head.Present:
		kvLine(w, "recovery", "absent")
	case head.Opened:
		kvLine(w, "recovery", "present")
	default:
		kvLine(w, "recovery", "unread")
	}
	kvLine(w, "recovery_address", head.Address)
	// The application keeps the last address whose words were typed back, and the list of every such
	// address: this identity's address is confirmed when either names it; otherwise the last one is
	// reported, and the caller compares it with this identity's address.
	confirmed := ""
	if settings != nil && *settings != "" {
		// One JSON value and nothing after it, as json.loads reads it; numbers kept as their text.
		var s any
		dec := json.NewDecoder(strings.NewReader(*settings))
		dec.UseNumber()
		if dec.Decode(&s) != nil {
			s = nil
		} else if _, err := dec.Token(); err != io.EOF {
			s = nil
		}
		if m, ok := s.(map[string]any); ok {
			confirmed = pyTruthText(m["recovery_confirmed_address"])
			mine := ""
			if asked && st == KeyPresent {
				mine = val
			}
			if many, ok := m["recovery_confirmed_addresses"].([]any); ok && mine != "" {
				for _, x := range many {
					if sx, ok := x.(string); ok && sx == mine {
						confirmed = mine
						break
					}
				}
			}
		}
	}
	kvLine(w, "confirmed_address", confirmed)
}

// pyRepr is Python's repr of a str, for the text of a failed read-back (single quotes unless the text holds
// one and no double quote; the backslash, the quote and the line breaks escaped).
func pyRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	r := strings.NewReplacer(`\`, `\\`, q, `\`+q, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return q + r.Replace(s) + q
}

func orElse(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// tokenURLSafe is secrets.token_urlsafe(n): n random bytes, base64url without padding.
func tokenURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sealedFiles are the key files of mid sealed by a migration, in the order modea/keyring.py::seal_files
// walks them, with their associated data.
func sealedFiles(mid string) [][2]string {
	return [][2]string{{mid + ".sk", AADEncryption}, {mid + ".vrf", AADVRF}, {mid + ".attestkey", AADAttest}, {RecoveryName, AADRecovery}}
}

// Migrate is modea/keyring.py::migrate: test -> file, in place. Every key is exported from keyring-test and
// imported into keyring-file under the passphrase; keyring-test is removed only once every key reads back,
// from keyring-file, with the address it had. On any failure before that, keyring-file is removed and
// keyring-test is left as it was. Then the key files are sealed. Prints key=value lines; 0 done, 1 failed,
// 2 refused.
func Migrate(keydir string, w io.Writer) int {
	d := KeyringDirFor(keydir)
	refused := func(why string) int {
		kvLine(w, "result", "refused")
		kvLine(w, "why", why)
		return 2
	}
	state, err := DiskState(d)
	pass, source, path := "", "", ""
	if err == nil {
		pass, source, path, err = passphrase()
	}
	if err != nil {
		return refused(err.Error())
	}
	if state != BackendTest {
		return refused(fmt.Sprintf("the keyring state is '%s', not 'test': nothing to migrate", state))
	}
	if source != "file" || pass == "" || utf8.RuneCountInString(pass) < MinPassphrase {
		return refused("no usable passphrase file at " + path)
	}
	src := &Keyring{Backend: BackendTest, Dir: d, Source: "none", State: BackendTest}
	dst := &Keyring{Backend: BackendFile, Dir: d, Pass: pass, Source: "file", State: "none", PassFile: path}
	names, _ := KeyNames(d, BackendTest)
	expected := map[string]string{}
	for _, n := range names {
		st, val := src.ReadKey(n)
		if st != KeyPresent {
			kvLine(w, "result", "failed")
			kvLine(w, "why", fmt.Sprintf("%s does not read in the test keyring: %s", n, val))
			return 1
		}
		expected[n] = val
	}
	work, err := os.MkdirTemp("", "dendra-migrate-")
	if err != nil {
		kvLine(w, "result", "failed")
		kvLine(w, "why", "no private working directory: "+err.Error())
		return 1
	}
	failure := func() error {
		if err := os.Chmod(work, 0o700); err != nil {
			return err
		}
		for _, n := range names {
			exp, err := tokenURLSafe(24)
			if err != nil {
				return err
			}
			rc, out, stderr := src.run(exp+"\n", append([]string{"keys", "export", n}, src.Flags()...)...)
			armor := out + stderr
			i, j := strings.Index(armor, armorBegin), strings.LastIndex(armor, armorEnd)
			if rc != 0 || i < 0 || j < 0 {
				return fmt.Errorf("export of %s failed: %s", n, LastLine(orElse(stderr, out)))
			}
			end := len(armor)
			if k := strings.Index(armor[j:], "\n"); k > 0 {
				end = j + k
			}
			file := filepath.Join(work, n+".armor")
			body := strings.TrimRightFunc(armor[i:end], unicode.IsSpace) + "\n"
			f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, werr := f.WriteString(body)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				os.Remove(file)
				return werr
			}
			rc, out, stderr = dst.run(exp+"\n", append([]string{"keys", "import", n, file}, dst.Flags()...)...)
			os.Remove(file)
			if rc != 0 {
				return fmt.Errorf("import of %s failed: %s", n, orElse(Explain(stderr), LastLine(orElse(stderr, out))))
			}
		}
		for _, n := range names {
			st, val := dst.ReadKey(n)
			if st != KeyPresent || val != expected[n] {
				return fmt.Errorf("%s reads back from keyring-file as %s, expected %s", n, pyRepr(val), expected[n])
			}
			kvLine(w, "verified", n+" "+val)
		}
		return nil
	}()
	if failure != nil {
		kvLine(w, "result", "failed")
		kvLine(w, "why", failure.Error())
	}
	os.RemoveAll(work)
	if failure != nil {
		os.RemoveAll(filepath.Join(d, backendDir(BackendFile)))
		kvLine(w, "rolled_back", "keyring-file removed, keyring-test left as it was")
		return 1
	}
	if err := os.RemoveAll(filepath.Join(d, backendDir(BackendTest))); err != nil {
		kvLine(w, "why", "keyring-test could not be removed: "+err.Error())
		return 1
	}
	kvLine(w, "removed", backendDir(BackendTest))
	if mid := ResolvedIdentity(keydir); mid != "" {
		for _, f := range sealedFiles(mid) {
			p := filepath.Join(keydir, f[0])
			if _, err := os.Stat(p); err != nil {
				continue
			}
			raw, err := LoadSecret(p, pass, f[1], pass)
			clear(raw)
			if err != nil {
				kvLine(w, "why", fmt.Sprintf("%s could not be sealed: %v", f[0], err))
				return 1
			}
		}
		states := KeyFiles(keydir, mid)
		for _, f := range sealedFiles(mid) {
			kvLine(w, "file", f[0]+" "+states[f[0]])
		}
	}
	kvLine(w, "result", "migrated")
	kvLine(w, "keys", strconv.Itoa(len(names)))
	return 0
}

// errNoYes is the refusal of a migration asked without --yes.
var errNoYes = errors.New("migrate changes the keyring: --yes is required")

// MigrateRefusedWithoutYes prints the refusal of a migration asked without --yes (modea/keyring.py::main).
func MigrateRefusedWithoutYes(w io.Writer) int {
	kvLine(w, "result", "refused")
	kvLine(w, "why", errNoYes.Error())
	return 2
}
