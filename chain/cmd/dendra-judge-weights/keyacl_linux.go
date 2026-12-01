//go:build linux

package main

import (
	"encoding/binary"
	"os"

	"golang.org/x/sys/unix"
)

// Tags of a POSIX ACL entry (linux/posix_acl.h).
const (
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20
	aclRead     = 0x04
)

// readableByOwnerAndMe reports whether the file at path, whose mode shows read for its group and nothing for the
// others, is readable only by its owner and by this process's user. That is the key as systemd hands it to a service
// that runs as another user (LoadCredential): owned by root, mode 0400, and read granted to the service's uid by an
// ACL whose mask shows as the group bits (systemd src/core/exec-credential.c, write_credential). It holds only when
// the access ACL has no right for the owning group, none for the others, no named group, and no named user but this
// process's, with read and nothing more. Any doubt (no ACL, an entry of another kind, a list that does not parse) is
// false: the key is refused.
func readableByOwnerAndMe(path string, perm os.FileMode) bool {
	if perm&^0o440 != 0 || perm&0o040 == 0 {
		return false
	}
	buf := make([]byte, 4+8*32)
	n, err := unix.Getxattr(path, "system.posix_acl_access", buf)
	if err != nil || n < 4 || (n-4)%8 != 0 || binary.LittleEndian.Uint32(buf) != 2 {
		return false
	}
	me := int64(os.Getuid()) // both sides widened to int64, where every uid and every uint32 fits
	named := 0
	for off := 4; off < n; off += 8 {
		tag := binary.LittleEndian.Uint16(buf[off:])
		p := binary.LittleEndian.Uint16(buf[off+2:])
		id := binary.LittleEndian.Uint32(buf[off+4:])
		switch tag {
		case aclUserObj, aclMask:
			if p&^aclRead != 0 {
				return false
			}
		case aclUser:
			if int64(id) != me || p != aclRead {
				return false
			}
			named++
		case aclGroupObj, aclOther:
			if p != 0 {
				return false
			}
		default:
			return false
		}
	}
	return named == 1
}
