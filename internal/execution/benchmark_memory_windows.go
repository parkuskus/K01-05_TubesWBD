//go:build windows

package execution

import (
	"syscall"
	"unsafe"
)

var (
	kernel32DLL                 = syscall.NewLazyDLL("kernel32.dll")
	procGetCurrentProcess       = kernel32DLL.NewProc("GetCurrentProcess")
	procK32GetProcessMemoryInfo = kernel32DLL.NewProc("K32GetProcessMemoryInfo")
)

type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

func readOSProcessMemoryBytes() (rssBytes uint64, peakRSSBytes uint64, source string) {
	handle, _, _ := procGetCurrentProcess.Call()
	if handle == 0 {
		return 0, 0, "win32_handle_unavailable"
	}
	var counters processMemoryCounters
	counters.cb = uint32(unsafe.Sizeof(counters))
	r1, _, _ := procK32GetProcessMemoryInfo.Call(
		handle,
		uintptr(unsafe.Pointer(&counters)),
		uintptr(counters.cb),
	)
	if r1 == 0 {
		return 0, 0, "win32_memory_info_unavailable"
	}
	return uint64(counters.workingSetSize), uint64(counters.peakWorkingSetSize), "win32(WorkingSetSize/PeakWorkingSetSize)"
}
