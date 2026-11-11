//go:build !linux && !windows

package execution

func readOSProcessMemoryBytes() (rssBytes uint64, peakRSSBytes uint64, source string) {
	return 0, 0, "os_rss_unavailable"
}
