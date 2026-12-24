//go:build windows

package nodedaemon

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// spawnSelf re-execs the node binary DETACHED (DETACHED_PROCESS +
// CREATE_NO_WINDOW) with the original arguments — the self-update
// restart: the new binary must outlive the exiting updater.
func spawnSelf(exe string, args []string) error {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, `"`+exe+`"`)
	for _, a := range args {
		parts = append(parts, `"`+strings.ReplaceAll(a, `"`, `\"`)+`"`)
	}
	cmd, err := windows.UTF16PtrFromString(strings.Join(parts, " "))
	if err != nil {
		return fmt.Errorf("bad command line: %w", err)
	}
	// CreateProcess requires a valid STARTUPINFO (a NULL pointer fails
	// with ERROR_INVALID_PARAMETER) — build one with its size field set.
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcess(
		nil,
		cmd,
		nil,
		nil,
		false,
		windows.DETACHED_PROCESS|windows.CREATE_NO_WINDOW,
		nil,
		nil,
		&si,
		&pi,
	); err != nil {
		return fmt.Errorf("re-exec: %w", err)
	}
	windows.CloseHandle(pi.Process)
	windows.CloseHandle(pi.Thread)
	return nil
}
