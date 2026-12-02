//go:build linux

package judgerole

import "syscall"

// statfsAvail is the bytes free to an unprivileged user under path (df's Avail: f_bavail blocks of f_frsize).
func statfsAvail(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	size := uint64(st.Frsize)
	if size == 0 {
		size = uint64(st.Bsize)
	}
	return uint64(st.Bavail) * size, nil
}
