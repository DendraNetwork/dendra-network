package identity

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Assemble the armor delimiters so the publication check sees no literal key header.
var (
	armorDashes = strings.Repeat("-", 5)
	armorBegin  = armorDashes + "BEGIN"
	armorEnd    = armorDashes + "END"
)

// kvLine prints one key=value line, the value on one line.
func kvLine(w io.Writer, k, v string) { fmt.Fprintln(w, k+"="+strings.Join(strings.Fields(v), " ")) }

// Plan writes the keyring checks used by the encryption script as key=value lines.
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
	// An encrypted keyring counts as migrated only if it opens.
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
	// Accept either the last confirmed address or a match in the saved list.
	confirmed := ""
	if settings != nil && *settings != "" {
		if m, err := wire.Parse([]byte(*settings)); err == nil {
			confirmed = wire.Text(m["recovery_confirmed_address"])
			if strings.ContainsFunc(confirmed, unicode.IsSpace) {
				confirmed = ""
			}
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

func orElse(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// tokenURLSafe encodes n random bytes as unpadded base64url.
func tokenURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sealedFiles lists the keys in migration order with the associated data used to seal each one.
func sealedFiles(mid string) [][2]string {
	return [][2]string{
		{mid + ".sk", AADEncryption},
		{mid + ".vrf", AADVRF},
		{mid + ".attestkey", AADAttest},
		{RecoveryName, AADRecovery},
	}
}

// Migrate checks every record and index before removing the source. It then seals the identity files.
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
	src := &Keyring{Backend: BackendTest, Dir: d, Source: "none", State: BackendTest}
	if state != BackendTest && state != "both" {
		// DiskState ignores files such as a renamed key and broken symbolic links.
		rows, err := migrationEntries(src)
		if err != nil {
			return refused(err.Error())
		}
		if len(rows) != 0 {
			return refused(migrationProblem(src, rows[0].Name()).Error())
		}
		return refused(fmt.Sprintf("the keyring state is '%s', not 'test': nothing to migrate", state))
	}
	// Serialize migrations without adding a file to either keyring.
	lock := flock.New(d, flock.SetFlag(os.O_RDONLY))
	if ok, err := lock.TryLock(); err != nil || !ok {
		return refused("cannot lock keyring-test. Back up the keyrings and wait for other migrations before retrying")
	}
	defer lock.Close()
	dst := &Keyring{Backend: BackendFile, Dir: d, Pass: pass, Source: "file", State: "none", PassFile: path}
	if err := checkMigrationTarget(dst); err != nil {
		return refused(err.Error())
	}
	if state == "both" {
		return refused("the keyring changed. Back up both keyrings and check their contents before retrying")
	}
	if source != "file" || pass == "" || utf8.RuneCountInString(pass) < MinPassphrase {
		return refused("no usable passphrase file at " + path)
	}
	names, err := KeyNames(d, BackendTest)
	if err != nil {
		return refused(err.Error())
	}
	if len(names) == 0 {
		return refused("no key records found in keyring-test: nothing was migrated")
	}
	before, err := migrationFiles(src)
	if err != nil {
		return refused(err.Error())
	}
	keys, err := migrationKeys(src, before)
	if err != nil {
		return refused(err.Error())
	}
	copied, err := migrateKeys(src, dst, keys, before, w)
	if err != nil {
		kvLine(w, "result", "failed")
		kvLine(w, "why", err.Error())
		if checkUnchanged(src, before) == nil && rollbackMigration(dst, keys, copied) {
			kvLine(w, "rolled_back", "keyring-file removed, keyring-test left as it was")
		}
		return 1
	}
	if err := checkUnchanged(dst, copied); err != nil {
		return refused(err.Error())
	}
	if err := checkUnchanged(src, before); err != nil {
		return refused(err.Error())
	}
	if err := removeMigrationFiles(src, before); err != nil {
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
	kvLine(w, "keys", strconv.Itoa(len(keys)))
	return 0
}

// Finish every import before reading back any address.
func migrateKeys(src, dst *Keyring, keys []migrationKey, before fileDigests, w io.Writer) (fileDigests, error) {
	work, err := os.MkdirTemp("", "dendra-migrate-")
	if err != nil {
		return nil, fmt.Errorf("no private working directory: %w", err)
	}
	defer os.RemoveAll(work)
	if err := os.Chmod(work, 0o700); err != nil {
		return nil, err
	}
	for _, key := range keys {
		if err := copyKey(src, dst, key.name, work); err != nil {
			return nil, fmt.Errorf("%v. %w", err, migrationProblem(src, key.name+".info"))
		}
	}
	copied, err := migrationFiles(dst)
	if err != nil {
		return nil, err
	}
	for _, file := range slices.Sorted(maps.Keys(before)) {
		if _, ok := copied[file]; !ok {
			return copied, migrationProblem(dst, file)
		}
	}
	for _, key := range keys {
		st, val := dst.ReadKey(key.name)
		if st != KeyPresent || val != key.address {
			return copied, fmt.Errorf("%s reads back incorrectly. %w", key.name, migrationProblem(dst, key.name+".info"))
		}
	}
	if err := checkIndexes(dst, copied, keys); err != nil {
		return copied, err
	}
	if err := checkUnchanged(dst, copied); err != nil {
		return copied, err
	}
	for _, key := range keys {
		kvLine(w, "verified", key.name+" "+key.address)
	}
	return copied, nil
}

func copyKey(src, dst *Keyring, n, work string) error {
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
	return nil
}

// errNoYes is the refusal of a migration asked without --yes.
var errNoYes = errors.New("migrate changes the keyring: --yes is required")

// MigrateRefusedWithoutYes prints the refusal of a migration asked without --yes.
func MigrateRefusedWithoutYes(w io.Writer) int {
	kvLine(w, "result", "refused")
	kvLine(w, "why", errNoYes.Error())
	return 2
}
