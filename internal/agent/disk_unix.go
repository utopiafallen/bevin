//go:build linux || darwin

package agent

import "syscall"

// diskFreePct: free space on the volume holding dir (percent), 0 =
// unknown. Statfs from the stdlib syscall package (no cgo, no x/sys).
func diskFreePct(dir string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	if st.Blocks == 0 {
		return 0
	}
	return int(100 * st.Bavail / st.Blocks)
}
