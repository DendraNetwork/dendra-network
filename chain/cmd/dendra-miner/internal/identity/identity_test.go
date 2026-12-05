package identity

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// fake puts a `dendrad` shell script first on PATH; every call is appended to calls.log in its directory.
func fake(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$*\" >> " + filepath.Join(dir, "calls.log") + "\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	chaincli.Use(nil)
	return dir
}

func calls(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	return string(b)
}

func testKeyring(t *testing.T, infos ...string) *Keyring {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "keyring-test"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, n := range infos {
		if err := os.WriteFile(filepath.Join(dir, "keyring-test", n+".info"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &Keyring{Backend: BackendTest, Dir: dir}
}

const absentWords = `echo "Error: m-x is not a valid name or address: key not found" >&2; exit 1`
const passphraseWords = `echo "Error: m-x is not a valid name or address: too many failed passphrase attempts" >&2; exit 1`
const address = "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2"

func TestKeyStateThreeValues(t *testing.T) {
	cases := []struct {
		name, body string
		infos      []string
		want       KeyState
	}{
		{"present", "echo " + address, nil, KeyPresent},
		{"absent", absentWords, nil, KeyAbsent},
		{"absent-words-with-file", absentWords, []string{"m-x"}, KeyUnreadable},
		{"wrong-passphrase", passphraseWords, nil, KeyUnreadable},
		{"exit-zero-no-address", "echo nothing", nil, KeyUnreadable},
		{"other-failure", `echo "Error: rpc down" >&2; exit 1`, nil, KeyUnreadable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake(t, c.body)
			k := testKeyring(t, c.infos...)
			if got, why := k.ReadKey("m-x"); got != c.want {
				t.Fatalf("%s: %s (%s)", c.name, got, why)
			}
		})
	}
}

func TestKeyStateNotRunIsUnreadable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	chaincli.Use(nil)
	if got, _ := testKeyring(t).ReadKey("m-x"); got != KeyUnreadable {
		t.Fatal(got)
	}
}

func TestListKeysEmptyOnWrongPassphrase(t *testing.T) {
	fake(t, `echo "[]"`)
	k := testKeyring(t, "dm1a")
	if _, err := k.ListKeys(); CauseOf(err) != CauseUnreadable {
		t.Fatalf("an empty list over a keyring that holds a key was read as no key: %v", err)
	}
	fake(t, `echo '[{"name":"dm1a","address":"`+address+`"}]'`)
	if keys, err := k.ListKeys(); err != nil || len(keys) != 1 {
		t.Fatal(keys, err)
	}
	fake(t, passphraseWords)
	if _, err := k.ListKeys(); CauseOf(err) != CausePassphraseRejected {
		t.Fatal(err)
	}
}

func TestObtainKeyCreatesOnlyAbsent(t *testing.T) {
	dir := fake(t, passphraseWords)
	k := testKeyring(t)
	if _, err := k.ObtainKey("m-x", ObtainOptions{KeyDir: t.TempDir()}); CauseOf(err) != CauseUnreadable {
		t.Fatal(err)
	}
	if strings.Contains(calls(t, dir), "keys add") {
		t.Fatal("a key was created over an unreadable one")
	}
}

func TestObtainKeyRefusesAnotherKey(t *testing.T) {
	dir := fake(t, absentWords)
	k := testKeyring(t, "dm1a")
	keydir := t.TempDir()
	_, err := k.ObtainKey("m-x", ObtainOptions{KeyDir: keydir})
	if CauseOf(err) != CauseAnotherKey {
		t.Fatalf("a second key was not refused: %v", err)
	}
	if strings.Contains(calls(t, dir), "keys add") {
		t.Fatal("a second key was created in silence")
	}
	// R3: the way out is a complete command, no value left to replace.
	var ke *KeyringError
	if !errors.As(err, &ke) || !strings.Contains(ke.Hint(), "`dendra-miner keys add-second --keydir "+keydir+" --name m-x --yes`") ||
		strings.ContainsAny(ke.Hint(), "{<") {
		t.Fatal("hint:", err)
	}
	// add-second opts in: the creation is attempted.
	_, _ = k.ObtainKey("m-x", ObtainOptions{KeyDir: t.TempDir(), AllowSecond: true})
	if !strings.Contains(calls(t, dir), "keys add m-x") {
		t.Fatal("add-second did not create")
	}
}

func TestRecoveryPendingBlocksCreation(t *testing.T) {
	dir := fake(t, absentWords)
	keydir := t.TempDir()
	if err := os.WriteFile(filepath.Join(keydir, RecoveryName), []byte(`{"address": "`+address+`", "name": "m-0", "mnemonic": "a b c"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := testKeyring(t).ObtainKey("m-x", ObtainOptions{KeyDir: keydir}); CauseOf(err) != CauseRecoveryPending {
		t.Fatal(err)
	}
	if strings.Contains(calls(t, dir), "keys add") {
		t.Fatal("created while a recovery phrase is kept")
	}
}

func TestCreationNeverReadsTheWordsOnStdout(t *testing.T) {
	words := "abandon ability able about above absent absorb abstract absurd abuse access accident"
	fake(t, `case "$*" in
  "keys add"*) echo '{"name":"m-x","address":"`+address+`","mnemonic":"`+words+`"}'; echo "Error: disk full" >&2; exit 1 ;;
  *) `+absentWords+` ;;
esac`)
	keydir := t.TempDir()
	_, err := testKeyring(t).ObtainKey("m-x", ObtainOptions{KeyDir: keydir})
	if err == nil || strings.Contains(err.Error(), "abandon") || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("the reason did not come from stderr alone: %v", err)
	}
	// The phrase of the output was kept, private, before the read-back failed.
	st, err := os.Stat(filepath.Join(keydir, RecoveryName))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	head := RecoveryHead(filepath.Join(keydir, RecoveryName), "")
	if !head.Present || head.Words != 12 || head.Address != address {
		t.Fatal(head)
	}
}

func TestKeepRecoveryNeverReplaces(t *testing.T) {
	keydir := t.TempDir()
	path := filepath.Join(keydir, RecoveryName)
	if err := os.WriteFile(path, []byte("earlier"), 0600); err != nil {
		t.Fatal(err)
	}
	out := `{"name":"m-x","address":"a","mnemonic":"` + strings.Repeat("w ", 24) + `"}`
	if KeepRecoveryPhrase(keydir, out, "", nil) == nil {
		t.Fatal("replaced the kept phrase")
	}
	if b, _ := os.ReadFile(path); string(b) != "earlier" {
		t.Fatal("kept phrase changed")
	}
	if KeepRecoveryPhrase(t.TempDir(), `{"mnemonic":"too few words"}`, "", nil) == nil {
		t.Fatal("kept a phrase that is not 12 or 24 words")
	}
}

// R2 of the step 2 review: a phrase that cannot be written is an error, never a silence, and the error holds
// no word of it.
func TestKeepRecoveryReportsAFailedWrite(t *testing.T) {
	out := `{"name":"m-x","address":"a","mnemonic":"` + strings.TrimSpace(strings.Repeat("abandon ", 12)) + `"}`
	err := KeepRecoveryPhrase(filepath.Join(t.TempDir(), "missing"), out, "", nil)
	if err == nil {
		t.Fatal("a phrase written nowhere was reported kept")
	}
	if strings.Contains(err.Error(), "abandon") {
		t.Fatal("the words are in the error")
	}
}

// R2: before a creation, a keys directory that cannot hold the phrase creates nothing; after one, a phrase that
// could not be kept makes the new key a refusal of its own, said in the log without a word of the phrase.
func TestObtainKeyRefusesWhenThePhraseCannotBeKept(t *testing.T) {
	readonly := t.TempDir()
	if err := os.Chmod(readonly, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readonly, 0700) })
	for _, keydir := range []string{filepath.Join(t.TempDir(), "missing"), readonly} {
		if keydir == readonly && os.Geteuid() == 0 {
			continue // root writes a read-only directory
		}
		dir := fake(t, absentWords)
		if _, err := testKeyring(t).ObtainKey("m-x", ObtainOptions{KeyDir: keydir}); CauseOf(err) != CauseKeyDirUnwritable {
			t.Fatalf("%s: %v", keydir, err)
		}
		if strings.Contains(calls(t, dir), "keys add") {
			t.Fatalf("%s: a key was created whose phrase could not be kept", keydir)
		}
	}
	words := strings.TrimSpace(strings.Repeat("abandon ", 11))
	created := filepath.Join(t.TempDir(), "created")
	fake(t, `case "$*" in
  "keys add"*) touch `+created+`; echo '{"name":"m-x","address":"`+address+`","mnemonic":"`+words+`"}' ;;
  *) if [ -f `+created+` ]; then echo `+address+`; exit 0; fi; `+absentWords+` ;;
esac`)
	var log bytes.Buffer
	keydir := t.TempDir()
	_, err := testKeyring(t).ObtainKey("m-x", ObtainOptions{KeyDir: keydir, Log: &log})
	if CauseOf(err) != CausePhraseNotKept {
		t.Fatalf("a key created without its phrase was not refused: %v", err)
	}
	if !strings.Contains(log.String(), "WARNING: the recovery phrase of the new key "+address+" could not be kept") {
		t.Fatal("not said in the log:", log.String())
	}
	var ke *KeyringError
	if !errors.As(err, &ke) || !strings.Contains(ke.Hint(), address) || strings.Contains(ke.Hint(), "{") {
		t.Fatal("hint:", err)
	}
	if strings.Contains(log.String()+err.Error()+ke.Hint(), "abandon") {
		t.Fatal("the words were printed")
	}
}

// R1 of the step 2 review: a key absent under an identity that existed before this start (a dm1 name, resumed
// from resolved-identity or given, or its key files) is a keyring lost, never a key to create; only add-second
// creates it. The hint gives the add-second command complete (R3).
func TestObtainKeyRefusesLostKey(t *testing.T) {
	for _, c := range []struct{ name, file string }{{"dm1oldidentity", ""}, {"m-x", "m-x.sk"}, {"m-x", "m-x.vrf"}} {
		t.Run(c.name+c.file, func(t *testing.T) {
			dir := fake(t, absentWords)
			keydir := t.TempDir()
			if c.file != "" {
				if err := os.WriteFile(filepath.Join(keydir, c.file), []byte("old key file"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := testKeyring(t).ObtainKey(c.name, ObtainOptions{KeyDir: keydir})
			if CauseOf(err) != CauseKeyLost {
				t.Fatalf("a key absent under an earlier identity was not refused: %v", err)
			}
			if strings.Contains(calls(t, dir), "keys add") {
				t.Fatal("a key was created under an identity that existed before")
			}
			var ke *KeyringError
			if !errors.As(err, &ke) || !strings.Contains(ke.Hint(), "`dendra-miner keys add-second --keydir "+keydir+" --name "+c.name+" --yes`") ||
				strings.ContainsAny(ke.Hint(), "{<") {
				t.Fatal("hint:", ke.Hint())
			}
		})
	}
	dir := fake(t, absentWords)
	_, _ = testKeyring(t).ObtainKey("m-x", ObtainOptions{KeyDir: t.TempDir()})
	if !strings.Contains(calls(t, dir), "keys add m-x") {
		t.Fatal("a first install did not create its key")
	}
	dir = fake(t, absentWords)
	_, _ = testKeyring(t).ObtainKey("dm1oldidentity", ObtainOptions{KeyDir: t.TempDir(), AllowSecond: true})
	if !strings.Contains(calls(t, dir), "keys add dm1oldidentity") {
		t.Fatal("add-second did not create")
	}
}

// The R1 path of Open, end to end on a dendrad double: resolved-identity names a registered identity, its key
// files are there, the keyring is empty. Nothing is created, renamed or rewritten (the review's replay).
func TestOpenRefusesALostKeyring(t *testing.T) {
	keydir, krdir := t.TempDir(), t.TempDir()
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	old := "dm1oldidentityregisteredwithstake"
	if err := os.WriteFile(filepath.Join(keydir, ResolvedIdentityName), []byte(old+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{old + ".sk", old + ".vrf"} {
		if err := os.WriteFile(filepath.Join(keydir, f), []byte("old key file"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dir := fake(t, `case "$*" in
  "keys add"*|"keys rename"*) exit 0 ;;
  *) `+absentWords+` ;;
esac`)
	_, err := Open(Options{KeyDir: keydir, KeyringDir: krdir, Given: "m-x"})
	var r *Refusal
	if !errors.As(err, &r) || r.Kind != "keyring" || CauseOf(err) != CauseKeyLost {
		t.Fatalf("a lost keyring under a resumed identity was not refused: %v", err)
	}
	if c := calls(t, dir); strings.Contains(c, "keys add") || strings.Contains(c, "keys rename") {
		t.Fatal("a key was created or renamed:", c)
	}
	if b, _ := os.ReadFile(filepath.Join(keydir, ResolvedIdentityName)); string(b) != old+"\n" {
		t.Fatal("resolved-identity rewritten:", string(b))
	}
}

func TestSealedRecoveryOpensOnlyWithThePassphrase(t *testing.T) {
	keydir := t.TempDir()
	out := `{"name":"m-x","address":"a","mnemonic":"` + strings.TrimSpace(strings.Repeat("w ", 12)) + `"}`
	if err := KeepRecoveryPhrase(keydir, out, "passphrase-1", nil); err != nil {
		t.Fatal("not kept", err)
	}
	path := filepath.Join(keydir, RecoveryName)
	if h := RecoveryHead(path, "passphrase-1"); !h.Present || !h.Sealed {
		t.Fatal(h)
	}
	if h := RecoveryHead(path, "wrong-pass"); h.Opened {
		t.Fatal("opened with a wrong passphrase")
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "w w") {
		t.Fatal("the words are in plaintext")
	}
}

func inode(t *testing.T, path string) uint64 {
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino
}

func TestPersistIdentityAtomicOnlyOnChange(t *testing.T) {
	keydir := t.TempDir()
	memory := filepath.Join(keydir, ResolvedIdentityName)
	if wrote, err := PersistIdentity(memory, "m-x"); wrote || err != nil {
		t.Fatal("a name that is not dm1 was written")
	}
	if wrote, err := PersistIdentity(memory, "dm1abc"); !wrote || err != nil {
		t.Fatal(wrote, err)
	}
	first := inode(t, memory)
	if wrote, _ := PersistIdentity(memory, "dm1abc"); wrote || inode(t, memory) != first {
		t.Fatal("an unchanged identity was written again")
	}
	if wrote, _ := PersistIdentity(memory, "dm1def"); !wrote || inode(t, memory) == first {
		t.Fatal("a changed identity was not replaced by a rename")
	}
	if b, _ := os.ReadFile(memory); string(b) != "dm1def\n" {
		t.Fatal(string(b))
	}
	if st, _ := os.Stat(memory); st.Mode().Perm() != 0644 {
		t.Fatal(st.Mode())
	}
	left, _ := filepath.Glob(filepath.Join(keydir, ".*"))
	if len(left) != 0 {
		t.Fatal("temporary files left", left)
	}
}

func TestResumeAndMigrate(t *testing.T) {
	keydir := t.TempDir()
	old := filepath.Join(keydir, resolvedIdentityBefore)
	if err := os.WriteFile(old, []byte("dm1old\n"), 0644); err != nil {
		t.Fatal(err)
	}
	memory := MigrateResolvedIdentity(keydir)
	if memory != filepath.Join(keydir, ResolvedIdentityName) || exists(old) {
		t.Fatal("not migrated")
	}
	if id, resumed := Resume(memory, "m-x"); id != "dm1old" || !resumed {
		t.Fatal(id)
	}
	if id, _ := Resume(memory, "dm1given"); id != "dm1given" {
		t.Fatal("a dm1 given did not win")
	}
}

func TestStakeCap(t *testing.T) {
	if _, why := Stake(0, 100); why != "stake_zero" {
		t.Fatal(why)
	}
	if _, why := Stake(101, 100); why != "stake_above_cap" {
		t.Fatal(why)
	}
	if s, why := Stake(100, 100); s != 100 || why != "" {
		t.Fatal(s, why)
	}
}

func TestKeyringCauses(t *testing.T) {
	pass := filepath.Join(t.TempDir(), "pass")
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", pass)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	dir := t.TempDir()
	if k, err := OpenKeyring(dir); err != nil || k.Backend != BackendTest {
		t.Fatal(k, err)
	}
	if err := os.WriteFile(pass, []byte("short\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenKeyring(dir); CauseOf(err) != CausePassphraseUnreadable {
		t.Fatal(err)
	}
	if err := os.WriteFile(pass, []byte("long enough passphrase\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if k, err := OpenKeyring(dir); err != nil || k.Backend != BackendFile || k.SealWith() == "" {
		t.Fatal(k, err)
	}
	t.Setenv("DENDRA_MINER_PASSPHRASE", "another passphrase")
	if _, err := OpenKeyring(dir); CauseOf(err) != CausePassphraseConflict {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	if err := os.Remove(pass); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"keyring-file", "keyring-test"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "keyring-file", "x.info"), []byte("f"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenKeyring(dir); CauseOf(err) != CausePassphraseMissing {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keyring-test", "y.info"), []byte("f"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenKeyring(dir); CauseOf(err) != CauseAmbiguous {
		t.Fatal(err)
	}
}

func TestDecideOwner(t *testing.T) {
	own, err := MinerID(address)
	if err != nil {
		t.Fatal(err)
	}
	other := "dendra1z5tpwxqergd3c8g7ruszzg3rysjjvfegjqrucu"
	otherID, _ := MinerID(other)
	read := func(st string, rec Registration) RegistryReader {
		return func(string) Registration { rec.State = st; return rec }
	}
	if o, err := DecideOwner(own, address, "", read(RegistryUnread, Registration{}), nil); o != "" || err != nil {
		t.Fatal("own identity:", o, err)
	}
	if _, err := DecideOwner(otherID, address, "", read(RegistryAbsent, Registration{}), nil); err == nil {
		t.Fatal("an identity of another key, unregistered, was taken over")
	}
	if _, err := DecideOwner(otherID, address, "", read(RegistryUnread, Registration{}), nil); err == nil {
		t.Fatal("an unread registry decided")
	}
	if o, err := DecideOwner(otherID, address, "", read(RegistryPresent, Registration{Creator: other, Operator: address}), nil); o != other || err != nil {
		t.Fatal("an owner-mode miner whose setting was lost was not kept:", o, err)
	}
	if o, err := DecideOwner("m-x", address, other, read(RegistryUnread, Registration{}), nil); o != other || err != nil {
		t.Fatal(o, err)
	}
	if _, err := DecideOwner(own, address, other, read(RegistryPresent, Registration{Creator: address, Operator: address}), nil); err == nil {
		t.Fatal("an owner over a registered identity of this machine was accepted")
	}
	if _, err := DecideOwner("m-x", address, "dendra1notanaddress", nil, nil); err == nil {
		t.Fatal("a malformed owner was accepted")
	}
}

func TestDecideOwnerRefusesTheOperatorAsOwner(t *testing.T) {
	otherID, err := MinerID(wallet)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m-x", otherID} {
		t.Run(id, func(t *testing.T) {
			owner, err := DecideOwner(id, address, strings.ToUpper(address), func(string) Registration {
				return Registration{State: RegistryPresent, Creator: wallet, Operator: address}
			}, nil)
			if owner != "" || err == nil || !strings.Contains(err.Error(), "operator key") {
				t.Fatalf("the operator address was accepted as owner: owner=%q, err=%v", owner, err)
			}
		})
	}
}

func TestPayableAddressRefusesModules(t *testing.T) {
	if why := PayableAddress(address); why != "" {
		t.Fatal(why)
	}
	// The fee collector's address (sha256("fee_collector")[:20]).
	if why := PayableAddress("dendra17xpfvakm2amg962yls6f84z3kell8c5l27cvat"); why == "" {
		t.Fatal("a module account was accepted")
	}
}

func TestEncKeyAndVRFNotice(t *testing.T) {
	r := Registration{State: RegistryPresent, EncPubkey: "AB"}
	if st, _ := CheckEncKey(r, "dm1", "ab", "", "", nil); st != EncOK {
		t.Fatal(st)
	}
	if st, _ := CheckEncKey(r, "dm1", "cd", "", "", nil); st != EncMismatch {
		t.Fatal(st)
	}
	if st, d := CheckEncKey(Registration{State: RegistryUnread}, "dm1", "cd", "ok", "", nil); st != "ok" || d != nil {
		t.Fatal("an unread record decided", st)
	}
	if VRFKeyNotice("dm1", "aa", nil) != "" {
		t.Fatal("an unread anchor was announced")
	}
	empty, other := "", "bb"
	if !strings.Contains(VRFKeyNotice("dm1", "aa", &empty), "NO VRF KEY anchored") || !strings.Contains(VRFKeyNotice("dm1", "aa", &other), "mismatch") {
		t.Fatal("notices")
	}
}

func TestKeyFilesAreCreatedPrivateAndNeverReplaced(t *testing.T) {
	keydir := t.TempDir()
	k := &Keyring{Backend: BackendFile, Pass: "passphrase-1"}
	enc, err := OpenEncryptionKey(keydir, "dm1x", k)
	if err != nil || !enc.Sealed || len(enc.SK) != 32 {
		t.Fatal(enc, err)
	}
	v, err := OpenVRFKey(keydir, "dm1x", k)
	if err != nil || !v.Created || len(v.Pub) != 64 {
		t.Fatal(v, err)
	}
	for _, n := range []string{"dm1x.sk", "dm1x.vrf"} {
		if st, _ := os.Stat(filepath.Join(keydir, n)); st.Mode().Perm() != 0600 {
			t.Fatal(n, st.Mode())
		}
	}
	again, err := OpenVRFKey(keydir, "dm1x", k)
	if err != nil || again.Pub != v.Pub || again.Created {
		t.Fatal("the VRF key did not reopen as it was", err)
	}
	wrong := &Keyring{Backend: BackendFile, Pass: "passphrase-2"}
	before, _ := os.ReadFile(filepath.Join(keydir, "dm1x.sk"))
	if _, err := OpenEncryptionKey(keydir, "dm1x", wrong); CauseOf(err) != CauseUnreadable {
		t.Fatal("a key that does not open was not refused", err)
	}
	if _, err := OpenVRFKey(keydir, "dm1x", wrong); CauseOf(err) != CauseUnreadable {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(keydir, "dm1x.sk"))
	if string(before) != string(after) {
		t.Fatal("a key file that does not open was replaced")
	}
	if err := os.WriteFile(filepath.Join(keydir, "dm1y.vrf"), []byte("not hex"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVRFKey(keydir, "dm1y", &Keyring{Backend: BackendTest}); !errors.Is(err, ErrVRFUnavailable) {
		t.Fatal(err)
	}
}

func TestOwnerTxChecks(t *testing.T) {
	tx := `{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateMiner","creator":"` + address + `","miner_id":"dm1x"}]},"signatures":[]}`
	if why := CheckOwnerTx(tx, "create-miner", address, "dm1x", false); why != "" {
		t.Fatal(why)
	}
	if CheckOwnerTx(tx, "update-miner", address, "dm1x", false) == "" || CheckOwnerTx(tx, "create-miner", "dendra1other", "dm1x", false) == "" ||
		CheckOwnerTx(tx, "create-miner", address, "dm1y", false) == "" || CheckOwnerTx(tx, "create-miner", address, "dm1x", true) == "" {
		t.Fatal("a wrong transaction passed")
	}
	if g, ok := GasFromSimulation(`{"gas_info":{"gas_used":"1000"}}`); !ok || g != 1601 {
		t.Fatal(g)
	}
	if Shell([]string{"dendrad", "a b", "it's"}) != `dendrad 'a b' 'it'"'"'s'` {
		t.Fatal(Shell([]string{"dendrad", "a b", "it's"}))
	}
}

func TestRegistrarNeverSendsOutsideTheRules(t *testing.T) {
	cases := []struct {
		name, minStake, registry string
		draining                 bool
		state, reason            string
	}{
		{"stake-unread", "down", "absent", false, Unread, "params_unread"},
		{"above-cap", "5000", "absent", false, Refused, "stake_above_cap"},
		{"draining", "1000", "absent", true, Deferred, "draining"},
		{"unread", "1000", "down", false, Unread, "registry_unread"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			miner := `echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1`
			if c.registry == "down" {
				miner = `echo "Error: rpc error: code = Unavailable desc = down" >&2; exit 1`
			}
			dir := fake(t, `case "$*" in
  "query jobs get-miner"*) `+miner+` ;;
  "query jobs params"*) echo '{"params":{"min_stake":"`+c.minStake+`"}}' ;;
  "status"*) echo '{"sync_info":{"latest_block_height":"6","latest_block_time":"1970-01-01T00:01:40Z","catching_up":false}}' ;;
  *) echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":0}' ;;
esac`)
			r := &Registrar{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, ID: "dm1x", Addr: address,
				EncPub: "aa", StakeMax: 1000, Sleep: func(time.Duration) {}}
			d := r.Step(time.Unix(100, 0), c.draining)
			if d.State != c.state || d.Reason != c.reason {
				t.Fatal(d)
			}
			if strings.Contains(calls(t, dir), "tx jobs") {
				t.Fatal("a transaction was sent")
			}
			if (d.RetryAt == 0) != (c.reason == "draining") {
				t.Fatal("retry", d.RetryAt)
			}
		})
	}
}
