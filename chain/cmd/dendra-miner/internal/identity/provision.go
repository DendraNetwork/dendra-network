package identity

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// RecoveryName is the file that keeps the recovery phrase of a key this miner created
// (miner.py::RECOVERY_FILE, modea/keyring.py::RECOVERY_NAME).
const RecoveryName = "recovery-phrase.json"

// The associated data of each sealed key file (modea/crypto.py::AAD_*).
const (
	AADEncryption = "dendra-sk"
	AADVRF        = "dendra-vrf"
	AADAttest     = "dendra-attestkey"
	AADRecovery   = "dendra-recovery"
)

// ObtainOptions are the choices of one key reading.
type ObtainOptions struct {
	// KeyDir is the identity keys directory, where the recovery phrase is kept ("" keeps none).
	KeyDir string
	// AllowSecond lets a key be created while the keyring holds another one: only `keys add-second` sets it.
	AllowSecond bool
	// Log receives the human lines; nil discards them.
	Log io.Writer
}

func logf(w io.Writer, format string, a ...any) {
	if w != nil {
		fmt.Fprintf(w, format+"\n", a...)
	}
}

// ObtainKey is the address of the key `name`, creating the key only when it is absent
// (miner.py::keys_addr). Three states, never two: present returns its address; unreadable is a
// refusal and nothing is created; absent creates the key, unless
//   - the recovery phrase of an earlier key is still kept, never confirmed as written down (the file has
//     one name, and a creation would replace the only copy of words whose key may hold the stake), or
//   - AllowSecond is not set (only `keys add-second` sets it) and this is not a first install: the M3 guard
//     of the kit security audit, which the Python does not have. Either the identity existed before this
//     start (IdentityEvidence: a dm1 name, resumed from resolved-identity or given, or its key files), so
//     its keyring was lost; or the keyring holds another key, so resolved-identity was lost. Both make the
//     Python create a key in silence, a new identity while the stake stays with the first (M3 of the kit
//     security audit of 2026-11-07; G73 section 5.2; R1 of the step 2 review), or
//   - the keys directory cannot hold the recovery phrase of the new key (keepable).
//
// The phrase of a created key is kept in the keys directory (KeepRecoveryPhrase); a key created whose phrase
// could not be kept is a refusal of its own, CausePhraseNotKept (miner.py::keep_recovery_phrase lets
// the OSError stop the daemon). The phrase is never read from the standard output for a message, and the
// reason of a failed creation is read on stderr only.
func (k *Keyring) ObtainKey(name string, o ObtainOptions) (string, error) {
	state, val := k.ReadKey(name)
	if state == KeyPresent {
		return val, nil
	}
	if state != KeyAbsent {
		return "", Unreadable(fmt.Sprintf("the key '%s' cannot be read (%s). No new key was created.", name, val))
	}
	fill := map[string]string{"name": name, "keydir": o.KeyDir, "keyring": k.Dir, "backend": k.Backend}
	if o.KeyDir != "" {
		kept := filepath.Join(o.KeyDir, RecoveryName)
		if _, err := os.Lstat(kept); err == nil {
			whose := RecoveryHead(kept, k.OpenWith()).Address
			if whose != "" {
				fill["address"] = whose
			} else {
				whose = "a key this process cannot name"
			}
			return "", &KeyringError{Cause: CauseRecoveryPending, Fill: fill, Why: fmt.Sprintf("the key '%s' is absent, and %s still holds the recovery phrase of %s, never confirmed as written down. No new key was created.", name, kept, whose)}
		}
	}
	if !o.AllowSecond {
		if why := IdentityEvidence(name, o.KeyDir); why != "" {
			return "", &KeyringError{Cause: CauseKeyLost, Why: fmt.Sprintf("the key '%s' is absent from %s, and %s: the identity existed before this start. No new key was created.", name, k.Dir, why), Fill: fill}
		}
		names, err := KeyNames(k.Dir, k.Backend)
		if err != nil {
			return "", err
		}
		if len(names) > 0 {
			return "", &KeyringError{Cause: CauseAnotherKey, Why: fmt.Sprintf("the key '%s' is absent and %s already holds %s. No new key was created.", name, filepath.Join(k.Dir, backendDir(k.Backend)), strings.Join(names, ", ")), Fill: fill}
		}
	}
	if err := keepable(o.KeyDir); err != nil {
		return "", &KeyringError{Cause: CauseKeyDirUnwritable, Why: fmt.Sprintf("the key '%s' is absent, and the recovery phrase of a new key could not be kept (%v). No new key was created.", name, err), Fill: fill}
	}
	rc, out, stderr := k.run("", append(append([]string{"keys", "add", name}, k.Flags()...), "--output", "json")...)
	kept := KeepRecoveryPhrase(o.KeyDir, out, k.SealWith(), o.Log)
	state, val = k.ReadKey(name)
	if state == KeyPresent {
		logf(o.Log, "[daemon] new key '%s' created in the %s keyring (%s).", name, k.Backend, k.Dir)
		if kept != nil {
			logf(o.Log, "[daemon] WARNING: the recovery phrase of the new key %s could not be kept: %v", val, kept)
			fill["address"] = val
			return "", &KeyringError{Cause: CausePhraseNotKept, Why: fmt.Sprintf("the key '%s' (%s) was created, and its recovery phrase could not be kept (%v)", name, val, kept), Fill: fill}
		}
		return val, nil
	}
	why := Explain(stderr)
	if why == "" {
		why = LastLine(stderr)
	}
	if why == "" {
		why = "no message on stderr"
	}
	return "", Unreadable(fmt.Sprintf("the key '%s' could not be created and read back (dendrad exited %d: %s; then: %s)", name, rc, why, val))
}

// pyJSON is json.dumps of a flat object of strings, with Python's separators and ASCII escapes, so that the
// files read by either implementation are the same bytes.
func pyJSON(keys []string, values map[string]string) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyString(k))
		b.WriteString(": ")
		b.WriteString(pyString(values[k]))
	}
	b.WriteByte('}')
	return b.Bytes()
}

func pyString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r > 0x7e:
			if r > 0xffff {
				r -= 0x10000
				fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// writeNew writes data to a new file at path, mode 0600 from its creation, and never replaces an existing
// one: a temporary file created exclusively, synced, then linked to its name (a link refuses an existing
// name), then the directory synced. os.ErrExist when path exists.
func writeNew(path string, data []byte) error {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d.%s.new", filepath.Base(path), os.Getpid(), hex.EncodeToString(suffix)))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// storeNew writes a new key file: sealed under sealWith when it is not empty, unencrypted otherwise, 0600
// either way, and never over an existing file (modea/crypto.py::store_secret, which replaces).
func storeNew(path string, raw []byte, sealWith, aad string) error {
	body := raw
	if sealWith != "" {
		sealed, err := SealSecret(raw, sealWith, aad)
		if err != nil {
			return err
		}
		body = sealed
	}
	return writeNew(path, body)
}

// IdentityEvidence says what shows that the identity `name` existed before this start, or "" when nothing
// does (a first install): a dm1 name, which only resolved-identity or a dm1 given yields (Resume), or one of
// its key files, <keydir>/<name>.sk or <name>.vrf, there or not readable. A key absent under such a name
// is a keyring lost, never a key to create (R1 of the G73 step 2 review).
func IdentityEvidence(name, keydir string) string {
	if strings.HasPrefix(name, "dm1") {
		return fmt.Sprintf("'%s' is a dm1 identifier, resumed from %s or given", name, ResolvedIdentityName)
	}
	if keydir == "" {
		return ""
	}
	for _, f := range []string{name + ".sk", name + ".vrf"} {
		p := filepath.Join(keydir, f)
		if _, err := os.Lstat(p); err == nil {
			return p + " exists"
		} else if !os.IsNotExist(err) {
			return fmt.Sprintf("%s cannot be read (%v)", p, err)
		}
	}
	return ""
}

// keepable says, before a key is created, whether keydir can hold the recovery phrase of the new key: a
// file created there exclusively, then removed. A key whose words could not be kept is not created.
func keepable(keydir string) error {
	if keydir == "" {
		return errors.New("no keys directory to keep it in")
	}
	f, err := os.CreateTemp(keydir, "."+RecoveryName+".*.probe")
	if err != nil {
		return err
	}
	cerr := f.Close()
	if rerr := os.Remove(f.Name()); cerr == nil {
		cerr = rerr
	}
	return cerr
}

// KeepRecoveryPhrase keeps the recovery phrase of a key this process just created, for the owner to write
// down (miner.py::keep_recovery_phrase). `keys add` prints it once, into an output nobody reads. It
// is written next to the keyring it can rebuild, mode 0600 from its creation, sealed under the keyring's
// passphrase when there is one. An existing file is never replaced: it is the phrase of an earlier key, not
// yet confirmed, whose key may hold the stake. The error says why the phrase is not kept: no keys
// directory, an output that is not the JSON of a created key with 12 or 24 words, or a write that failed.
// It never holds the words, nor the output they were read from.
func KeepRecoveryPhrase(keydir, created, sealWith string, log io.Writer) error {
	if keydir == "" {
		return errors.New("no keys directory to keep it in")
	}
	d, err := wire.Parse([]byte(created))
	if err != nil {
		return errors.New("the output of keys add is not the JSON of a created key")
	}
	mnemonic, _ := d["mnemonic"].(string)
	words := strings.Fields(mnemonic)
	if len(words) != 12 && len(words) != 24 {
		return fmt.Errorf("the output of keys add holds %d recovery words, not 12 or 24", len(words))
	}
	text := func(k string) string {
		switch v := d[k].(type) {
		case nil:
			return ""
		case string:
			return v
		default:
			return fmt.Sprint(v)
		}
	}
	body := pyJSON([]string{"address", "name", "mnemonic"}, map[string]string{"address": text("address"), "name": text("name"), "mnemonic": strings.Join(words, " ")})
	defer clear(body)
	path := filepath.Join(keydir, RecoveryName)
	if err := storeNew(path, body, sealWith, AADRecovery); err != nil {
		if errors.Is(err, os.ErrExist) {
			logf(log, "[daemon] WARNING: %s already holds the recovery phrase of an earlier key; it is kept. The phrase of the new key %s is not kept: that key has no recovery phrase on this machine.", path, text("address"))
			return fmt.Errorf("%s already holds the recovery phrase of an earlier key", path)
		}
		return fmt.Errorf("%s not written (%v)", path, err)
	}
	how := "unencrypted, like the test keyring"
	if sealWith != "" {
		how = "encrypted with the keyring passphrase"
	}
	logf(log, "[daemon] recovery phrase of the new key kept in %s (mode 0600, %s): the Dendra application shows it once, then removes it once three of its words are typed back. Write it down; it is the only way to recover this account.", path, how)
	return nil
}

// Recovery is the head of a kept recovery phrase, without the words (modea/keyring.py::recovery_head).
type Recovery struct {
	Exists  bool // the file is there
	Opened  bool // and it was opened
	Present bool // with 12 or 24 words
	Address string
	Words   int
	Sealed  bool
	Error   string
}

// Doc is the head as modea/keyring.py::recovery_head prints it: {"present": false} for no file,
// {"present": null, "error"} for a file that does not open, else present, address, words and sealed.
func (r Recovery) Doc() map[string]any {
	if !r.Exists {
		return map[string]any{"present": false}
	}
	if !r.Opened {
		return map[string]any{"present": nil, "error": r.Error}
	}
	return map[string]any{"present": r.Present, "address": r.Address, "words": r.Words, "sealed": r.Sealed}
}

// ReadRecovery opens a kept recovery phrase (modea/keyring.py::read_recovery).
func ReadRecovery(path, pass string) (map[string]any, error) {
	raw, err := LoadSecret(path, pass, AADRecovery, "")
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil || d == nil {
		return nil, errors.New("not a JSON object")
	}
	return d, nil
}

// RecoveryHead says whose phrase is kept: present, address, word count and whether the file is sealed; or,
// when the file exists and cannot be opened, present null and the error.
func RecoveryHead(path, pass string) Recovery {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Recovery{}
	}
	if err != nil {
		return Recovery{Exists: true, Error: err.Error()}
	}
	sealed := bytes.HasPrefix(b, []byte(EnvelopeMagic))
	clear(b)
	d, err := ReadRecovery(path, pass)
	if err != nil {
		return Recovery{Exists: true, Error: err.Error()}
	}
	mnemonic, _ := d["mnemonic"].(string)
	n := len(strings.Fields(mnemonic))
	address, _ := d["address"].(string)
	return Recovery{Exists: true, Opened: true, Present: n == 12 || n == 24, Address: address, Words: n, Sealed: sealed}
}

// KeyFiles is the state of each key file of mid: sealed, clear, absent or unread (modea/keyring.py::key_files).
func KeyFiles(keydir, mid string) map[string]string {
	out := map[string]string{}
	for _, n := range []string{mid + ".sk", mid + ".vrf", mid + ".attestkey", RecoveryName} {
		f, err := os.Open(filepath.Join(keydir, n))
		if os.IsNotExist(err) {
			out[n] = "absent"
			continue
		}
		if err != nil {
			out[n] = "unread"
			continue
		}
		head := make([]byte, len(EnvelopeMagic))
		m, _ := io.ReadFull(f, head)
		f.Close()
		if bytes.Equal(head[:m], []byte(EnvelopeMagic)) {
			out[n] = "sealed"
		} else {
			out[n] = "clear"
		}
	}
	return out
}
