//go:build windows

package syncer

func availableDiskMB(string) float64 {
	return -1
}
