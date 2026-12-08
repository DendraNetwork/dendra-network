//go:build unix

package identity

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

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
