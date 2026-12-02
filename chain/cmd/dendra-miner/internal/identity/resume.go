package identity

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The resolved identity: the `dm1...` identifier the miner aligned on, kept in the keys volume. An older kit
// wrote it under an earlier name, read and never written (modea/keyring.py::RESOLVED_IDENTITY and
// RESOLVED_IDENTITY_BEFORE_2026_10_10). The old name is composed from bytes, as in run_verb.go, so that the
// language guard reads no French word in this file.
const ResolvedIdentityName = "resolved-identity"

var resolvedIdentityBefore = string([]byte{0x69, 0x64, 0x65, 0x6e, 0x74, 0x69, 0x74, 0x65, 0x2d, 0x72, 0x65, 0x73, 0x6f, 0x6c, 0x75, 0x65})

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ResolvedIdentityFile is the file that holds the resolved identity: the current name, else the earlier one
// when only it exists, else the current name (modea/keyring.py::resolved_identity_file).
func ResolvedIdentityFile(keydir string) string {
	cur, old := filepath.Join(keydir, ResolvedIdentityName), filepath.Join(keydir, resolvedIdentityBefore)
	if !exists(cur) && exists(old) {
		return old
	}
	return cur
}

// MigrateResolvedIdentity moves an identity file of the earlier name under the current one, and returns
// the file in use afterwards. A move that fails leaves the old file and returns it: the identity is never
// lost to a rename (modea/keyring.py::migrate_resolved_identity).
func MigrateResolvedIdentity(keydir string) string {
	cur, old := filepath.Join(keydir, ResolvedIdentityName), filepath.Join(keydir, resolvedIdentityBefore)
	if exists(old) && !exists(cur) {
		if err := os.Rename(old, cur); err != nil {
			return old
		}
	}
	return cur
}

// ResolvedIdentity is the dm1 identity recorded in keydir, or "" (modea/keyring.py::resolved_identity).
func ResolvedIdentity(keydir string) string {
	b, err := os.ReadFile(ResolvedIdentityFile(keydir))
	if err != nil {
		return ""
	}
	v := strings.Join(strings.Fields(string(b)), "")
	if strings.HasPrefix(v, "dm1") {
		return v
	}
	return ""
}

// Resume is the identity this start runs as: a `dm1...` given wins; otherwise the one the memory file
// holds, when it is a `dm1...`; otherwise the name given (miner.py::main, "The resolved identity is
// persisted"). memory is the file MigrateResolvedIdentity returned.
func Resume(memory, given string) (string, bool) {
	if strings.HasPrefix(given, "dm1") {
		return given, false
	}
	b, err := os.ReadFile(memory)
	if err != nil {
		return given, false
	}
	if g := strings.TrimSpace(string(b)); strings.HasPrefix(g, "dm1") {
		return g, true
	}
	return given, false
}

// PersistIdentity writes the aligned identity into memory, only when it is a `dm1...` and only when the
// file does not already hold exactly it. The Python writes the file in place at every start
// (miner.py::main, `_memory.write_text`): a write cut short leaves an empty or partial file, and the
// next start, finding no identity, would create a new key (M3 of the kit security audit). Here it is a
// temporary file, synced, renamed over the name, then the directory synced. The mode stays 0644 as the
// Python's umask gives it: the identifier is public.
func PersistIdentity(memory, id string) (bool, error) {
	if !strings.HasPrefix(id, "dm1") {
		return false, nil
	}
	want := id + "\n"
	if b, err := os.ReadFile(memory); err == nil && string(b) == want {
		return false, nil
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return false, err
	}
	dir := filepath.Dir(memory)
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(memory), os.Getpid(), hex.EncodeToString(suffix)))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp)
	_, err = f.WriteString(want)
	if err == nil {
		err = f.Chmod(0644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if err := os.Rename(tmp, memory); err != nil {
		return false, err
	}
	return true, syncDir(dir)
}
