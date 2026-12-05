package telemetry

import "golang.org/x/sys/unix"

func diskAvailable(dir string) (uint64, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(dir, &stats); err != nil {
		return 0, err
	}
	if stats.Bavail <= 0 {
		return 0, nil
	}
	blockSize := stats.Frsize
	if blockSize == 0 {
		blockSize = stats.Bsize
	}
	return uint64(stats.Bavail) * uint64(blockSize), nil
}
