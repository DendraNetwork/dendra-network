//go:build linux

package hw

import "syscall"

// diskFreeMB is shutil.disk_usage(dir).free // 1048576: the blocks free to an unprivileged user, in MiB.
func DiskTotalMiB(dir string) *int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return nil
	}
	return ptr(int64(st.Blocks) * st.Frsize / 1048576)
}

func diskFreeMB(dir string) *int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return nil
	}
	return ptr(int64(st.Bavail) * st.Frsize / 1048576)
}
