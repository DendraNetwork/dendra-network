//go:build linux

package main

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// aclEntry is one entry of a POSIX access ACL as the kernel stores it (linux/posix_acl_xattr.h).
type aclEntry struct {
	tag, perm uint16
	id        uint32
}

// setACL writes the access ACL of p, entries in the kernel's order (by tag, then id). The kernel checks the list and
// rewrites the group bits of the mode from the mask, which the caller reads back with stat.
// idMapped tells whether id falls in one range of a uid_map or gid_map (inside, outside, count). A map that
// cannot be read counts as mapped, so the bench fails rather than skips.
func idMapped(path string, id uint32) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	f := strings.Fields(string(b))
	for i := 0; i+2 < len(f); i += 3 {
		var in, n uint64
		if _, err := fmt.Sscan(f[i], &in); err != nil {
			return true
		}
		if _, err := fmt.Sscan(f[i+2], &n); err != nil {
			return true
		}
		if uint64(id) >= in && uint64(id) < in+n {
			return true
		}
	}
	return false
}

func setACL(t *testing.T, p string, entries ...aclEntry) {
	t.Helper()
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	if err := unix.Setxattr(p, "system.posix_acl_access", b, 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skipf("not tested: this file system holds no ACL (%v)", err)
		}
		if errors.Is(err, unix.EINVAL) {
			for _, e := range entries {
				if (e.tag == aclUser && !idMapped("/proc/self/uid_map", e.id)) ||
					(e.tag == aclGroup && !idMapped("/proc/self/gid_map", e.id)) {
					t.Skipf("not tested here: id %d is not mapped in this user namespace (a battery worker);"+
						" go test outside a namespace runs these cases (%v)", e.id, err)
				}
			}
		}
		t.Fatalf("setxattr %s: %v", p, err)
	}
}

// The key as systemd hands it to a service that runs as another user (LoadCredential with DynamicUser or User=):
// the copy stays owned by root, mode 0400, and the service's uid gets read through a POSIX ACL
// (systemd src/core/exec-credential.c, write_credential: fd_add_uid_acl_permission before any fchown). The ACL
// mask then shows as the group bits, so stat reads 0440. That file is read; every other ACL that lets someone else
// read or write the key is still refused, and so is a plain 0440 with no ACL.
func TestReadKey_CredentialACL(t *testing.T) {
	dir := t.TempDir()
	k, addr := testKey(t)
	good := hex.EncodeToString(k.Key) + "\n"
	me := uint32(os.Getuid())
	other := uint32(65534)
	if me == other {
		other = 65533
	}
	const r, rw = 4, 6
	userObj := aclEntry{aclUserObj, r, 0}
	groupObj := aclEntry{aclGroupObj, 0, 0}
	others := aclEntry{aclOther, 0, 0}
	n := 0
	mk := func(mode os.FileMode, entries ...aclEntry) string {
		n++
		p := filepath.Join(dir, fmt.Sprintf("k%d.key", n))
		if err := os.WriteFile(p, []byte(good), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if len(entries) > 0 {
			setACL(t, p, entries...)
		}
		return p
	}
	user := func(id uint32, perm uint16) aclEntry { return aclEntry{aclUser, perm, id} }
	mask := func(perm uint16) aclEntry { return aclEntry{aclMask, perm, 0} }

	// What systemd leaves: user::r, user:<service>:r, group::-, mask::r, other::-.
	cred := mk(0o400, userObj, user(me, r), groupObj, mask(r), others)
	if fi, err := os.Stat(cred); err != nil || fi.Mode().Perm() != 0o440 {
		t.Fatalf("the credential's shape is not the one systemd leaves (mode %v, %v)", fi.Mode().Perm(), err)
	}
	got, err := readKey(cred)
	if err != nil {
		t.Fatalf("the key as systemd hands it is refused: %v", err)
	}
	if a, _ := addressOf(got); a != addr {
		t.Fatalf("read the key of %s, want %s", a, addr)
	}
	for _, c := range []struct {
		name, path string
	}{
		{"0440 without an ACL: the group reads it", mk(0o440)},
		{"read by another user", mk(0o400, userObj, user(other, r), groupObj, mask(r), others)},
		{"read by this user and another", mk(0o400, userObj, user(me, r), user(other, r), groupObj, mask(r), others)},
		{"written by this user", mk(0o400, userObj, user(me, rw), groupObj, mask(rw), others)},
		{"read by the owning group", mk(0o400, userObj, user(me, r), aclEntry{aclGroupObj, r, 0}, mask(r), others)},
		{"read by a named group", mk(0o400, userObj, user(me, r), groupObj, aclEntry{aclGroup, r, other}, mask(r), others)},
		{"a mask and no named user: not the credential's shape", mk(0o400, userObj, groupObj, mask(r), others)},
		{"read by the others", mk(0o400, userObj, user(me, r), groupObj, mask(r), aclEntry{aclOther, r, 0})},
	} {
		if _, err := readKey(c.path); err == nil || !strings.Contains(err.Error(), "readable by others") {
			t.Fatalf("%s: %v, want a refusal", c.name, err)
		}
	}
}
