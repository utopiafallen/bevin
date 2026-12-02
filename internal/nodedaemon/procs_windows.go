//go:build windows

package nodedaemon

import (
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

const th32csSnapProcess = 0x00000002

// procEntry32W is the Toolhelp32 snapshot entry (the fields bevin reads).
type procEntry32W struct {
	DwSize              uint32
	CntUsage            uint32
	Th32ProcessID       uint32
	Th32DefaultHeapID   uintptr
	Th32ModuleID        uint32
	CntThreads          uint32
	Th32ParentProcessID uint32
	PcPriorityClass     int32
	Flags               uint32
	SzExeFile           [windows.MAX_PATH]uint16
}

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procCreateSnapshot = kernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32First = kernel32.NewProc("Process32FirstW")
	procProcess32Next  = kernel32.NewProc("Process32NextW")
	procCloseHandle    = kernel32.NewProc("CloseHandle")
)

// listProcs returns the running processes (case-insensitive name filter;
// the caller caps the count). Pure syscall — no cgo.
func listProcs(filter string) []nodeproto.Proc {
	snap, _, _ := procCreateSnapshot.Call(th32csSnapProcess, 0)
	if snap == 0 {
		return nil
	}
	defer procCloseHandle.Call(snap)
	var pe procEntry32W
	pe.DwSize = uint32(unsafe.Sizeof(pe))
	ret, _, _ := procProcess32First.Call(snap, uintptr(unsafe.Pointer(&pe)))
	if ret == 0 {
		return nil
	}
	var out []nodeproto.Proc
	lf := strings.ToLower(filter)
	for {
		name := utf16name(pe.SzExeFile)
		if filter == "" || strings.Contains(strings.ToLower(name), lf) {
			out = append(out, nodeproto.Proc{PID: int(pe.Th32ProcessID), Name: name})
		}
		ret, _, _ = procProcess32Next.Call(snap, uintptr(unsafe.Pointer(&pe)))
		if ret == 0 {
			break
		}
	}
	return out
}

func utf16name(b [windows.MAX_PATH]uint16) string {
	i := 0
	for i < len(b) && b[i] != 0 {
		i++
	}
	return syscall.UTF16ToString(b[:i])
}
