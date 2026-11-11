//go:build linux

package execution

import "os"

func readOSProcessMemoryBytes() (rssBytes uint64, peakRSSBytes uint64, source string) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0, "proc_status_unavailable"
	}
	rss, hwm := parseProcSelfStatusMemory(string(raw))
	if rss == 0 && hwm == 0 {
		return 0, 0, "proc_status_empty"
	}
	return rss, hwm, "proc_self_status(VmRSS/VmHWM)"
}
