//go:build !windows

package syncer

import "golang.org/x/sys/unix"

func availableDiskMB(dirPath string) float64 {
	var stat unix.Statfs_t
	if err := unix.Statfs(dirPath, &stat); err != nil {
		return -1
	}
	bytes := float64(stat.Bavail) * float64(stat.Bsize)
	return bytes / (1024 * 1024)
}
