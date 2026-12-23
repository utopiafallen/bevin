//go:build windows

package nodedaemon

import (
	"context"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// spawnDetached starts the command line DETACHED (DETACHED_PROCESS +
// CREATE_NO_WINDOW): the launched app survives the node's restart or a WS
// drop, and the launch produces no console window on a session-0-style
// service install.
func spawnDetached(ctx context.Context, cmdline string) (int, error) {
	_ = ctx // a launch either starts or fails; the app outlives the command
	cmd, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		return 0, fmt.Errorf("bad command line: %w", err)
	}
	// CreateProcess requires a valid STARTUPINFO (a NULL pointer fails
	// with ERROR_INVALID_PARAMETER) — build one with its size field set.
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	err = windows.CreateProcess(
		nil, // application name = the command line itself
		cmd,
		nil, // process attributes
		nil, // thread attributes
		false,
		windows.DETACHED_PROCESS|windows.CREATE_NO_WINDOW,
		nil, // inherit the environment
		nil, // inherit the current directory
		&si,
		&pi,
	)
	if err != nil {
		return 0, fmt.Errorf("launch: %w", err)
	}
	pid := int(pi.ProcessId)
	windows.CloseHandle(pi.Process)
	windows.CloseHandle(pi.Thread)
	return pid, nil
}
