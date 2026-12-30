package identity

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Read the previous filename for existing volumes. Only the current name receives new dm1 identities.
const ResolvedIdentityName = "resolved-identity"

var resolvedIdentityBefore = string([]byte{0x69, 0x64, 0x65, 0x6e, 0x74, 0x69, 0x74, 0x65, 0x2d, 0x72, 0x65, 0x73, 0x6f, 0x6c, 0x75, 0x65})

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ResolvedIdentityFile is the file that holds the resolved identity: the current name, else the earlier one
// when only it exists, else the current name.
func ResolvedIdentityFile(keydir string) string {
	cur, old := filepath.Join(keydir, ResolvedIdentityName), filepath.Join(keydir, resolvedIdentityBefore)
	if !exists(cur) && exists(old) {
		return old
	}
	return cur
}

// MigrateResolvedIdentity preserves the identity saved under the former filename.
func MigrateResolvedIdentity(keydir string) string {
	cur, old := filepath.Join(keydir, ResolvedIdentityName), filepath.Join(keydir, resolvedIdentityBefore)
	if exists(old) && !exists(cur) {
		if err := os.Rename(old, cur); err != nil {
			return old
		}
	}
	return cur
}

// ResolvedIdentity is the dm1 identity recorded in keydir, or "".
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
// holds if it starts with dm1. Otherwise use the given name.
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

// PersistIdentity replaces a changed identity atomically so a crash cannot leave a partial name.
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
