//go:build windows

package sandbox

import (
	"errors"

	hcsshim "github.com/Microsoft/hcsshim"
)

// The windows-side error classification. It runs the TYPED HCS sentinel
// check FIRST, with the shared string fallbacks (classify.go) behind it.
// The typed path is the locale-independent one: the English text the
// string match recognizes is the host-localized FormatMessage of these
// same codes — on a non-English Windows host it renders in the host
// language and the string match misses. The codes travel through
// hcsshim's error chain as syscall.Errno (the zsyscall returns
// syscall.Errno(hr), wrapped in HcsError, which implements Unwrap), so
// errors.Is reaches them.

// notFound reports whether HCS says the compute system (or the element)
// does not exist — the caller's reattach/destroy step treats it as a
// clean miss, not a failure.
func notFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, hcsshim.ErrComputeSystemDoesNotExist) {
		return true // 0xC037010E — "A virtual machine or container with the specified identifier does not exist."
	}
	if errors.Is(err, hcsshim.ErrElementNotFound) {
		return true // 0x490 — the referenced element is gone
	}
	return isNotFound(err) // string fallback (other wraps / older hcsshim phrasings)
}

// alreadyStopped reports whether a shutdown/terminate failed because the
// system was already down — a no-op success.
func alreadyStopped(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, hcsshim.ErrVmcomputeAlreadyStopped) {
		return true // 0xC0370110 — shutdown/terminate on a stopped system
	}
	return isAlreadyStopped(err) // string fallback
}

// operationPending reports whether HCS accepted a shutdown/terminate and is
// performing it in the background — hcsshim's public API surfaces the
// operation-pending result as an error (ErrVmcomputeOperationPending), but
// it is a success: the operation was ACCEPTED. The caller's subsequent
// WaitTimeout then collects the completion. Treating it as a failure
// aborts the remove mid-teardown (the on-host mounts stay attached and
// the per-user dir survives). NOTE: hcsshim wraps this in a ContainerError
// that does NOT implement Unwrap, so the typed check misses the wrapped
// form — the string fallback (the observed English phrasing) is what
// catches it.
func operationPending(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, hcsshim.ErrVmcomputeOperationPending) {
		return true // 0xC0370103 — the bare/unwrapped form
	}
	return isOperationPending(err) // string fallback (the ContainerError wrap)
}

// alreadyRunning reports whether a Start failed because the system is
// already up — a no-op success. The typed check matches INVALID_STATE
// (0xC0370105): for an OPENABLE WCOW system, Start's only "invalid state"
// is RUNNING (a destroyed system cannot be opened at all — OpenContainer
// misses first), so the code means "already running". hcsshim wraps it in
// a SystemError that does NOT implement Unwrap, so the string fallback is
// what catches the live shape (see isAlreadyRunning for the phrasing).
func alreadyRunning(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, hcsshim.ErrVmcomputeOperationInvalidState) {
		return true // 0xC0370105 — the bare/unwrapped form
	}
	return isAlreadyRunning(err) // string fallback (the SystemError wrap)
}
