package execution

import (
	"runtime"
	"strconv"
	"strings"
)

// ProcessMemorySnapshot captures Go runtime heap counters separately from
// OS-level resident set size (RSS / Working Set) so heap/sys counters are
// never mislabeled as process RSS.
type ProcessMemorySnapshot struct {
	HeapAllocBytes  uint64
	HeapInuseBytes  uint64
	TotalAllocBytes uint64
	SysBytes        uint64
	ProcessRSSBytes uint64
	PeakRSSBytes    uint64
	RSSSource       string
}

func sampleBenchmarkMemory() ProcessMemorySnapshot {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	rss, peakRSS, source := readOSProcessMemoryBytes()
	if peakRSS < rss {
		peakRSS = rss
	}
	return ProcessMemorySnapshot{
		HeapAllocBytes:  ms.HeapAlloc,
		HeapInuseBytes:  ms.HeapInuse,
		TotalAllocBytes: ms.TotalAlloc,
		SysBytes:        ms.Sys,
		ProcessRSSBytes: rss,
		PeakRSSBytes:    peakRSS,
		RSSSource:       source,
	}
}

func parseProcSelfStatusMemory(raw string) (rssBytes uint64, peakRSSBytes uint64) {
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		if key != "VmRSS" && key != "VmHWM" {
			continue
		}
		valKB, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		valBytes := valKB * 1024
		if key == "VmRSS" {
			rssBytes = valBytes
		} else {
			peakRSSBytes = valBytes
		}
	}
	return rssBytes, peakRSSBytes
}
