//go:build !linux && !darwin

package agent

// diskFreePct: this OS has no statfs surface in the stdlib syscall
// package (Windows uses GetDiskFreeSpaceExW, which lives in x/sys). The
// metric degrades to 0 = unknown rather than pulling a platform
// dependency; a hook treating 0 as "not above any threshold" stays safe.
func diskFreePct(dir string) int { return 0 }
