//go:build windows

package sandbox

import (
	"fmt"
	"syscall"
	"testing"
)

// hcsWrap mimics hcsshim's HcsError chain (a message wrapper whose
// Unwrap yields the inner syscall.Errno — the exact shape
// OpenComputeSystem produces) so the sentinel classification is
// testable without a live HCS.
type hcsWrap struct{ err error }

func (w hcsWrap) Error() string { return "hcs::OpenComputeSystem bevin-xin: " + w.err.Error() }
func (w hcsWrap) Unwrap() error { return w.err }

// TestNotFoundTyped — the typed path is locale-independent: it matches
// the HRESULT code, not the host-localized message text.
func TestNotFoundTyped(t *testing.T) {
	// The live failure (2026-11-28): a wrapped 0xC037010E.
	if !notFound(hcsWrap{syscall.Errno(0xC037010E)}) {
		t.Fatal("wrapped compute-system-does-not-exist (0xC037010E): notFound = false, want true")
	}
	if !notFound(syscall.Errno(0xC037010E)) {
		t.Fatal("bare compute-system-does-not-exist (0xC037010E): notFound = false, want true")
	}
	if !notFound(hcsWrap{syscall.Errno(0x490)}) {
		t.Fatal("wrapped element-not-found (0x490): notFound = false, want true")
	}
	// Access denied is a real failure — it must never classify as a miss.
	if notFound(hcsWrap{syscall.Errno(0x5)}) {
		t.Fatal("access denied (0x5): notFound = true, want false")
	}
	if notFound(nil) {
		t.Fatal("nil: notFound = true, want false")
	}
}

// TestAlreadyStoppedTyped — 0xC0370110 (shutdown/terminate on a stopped
// system) is a no-op success, and nothing else is.
func TestAlreadyStoppedTyped(t *testing.T) {
	if !alreadyStopped(hcsWrap{syscall.Errno(0xC0370110)}) {
		t.Fatal("wrapped already-stopped (0xC0370110): alreadyStopped = false, want true (no-op success)")
	}
	if !alreadyStopped(nil) {
		t.Fatal("nil: alreadyStopped = false, want true")
	}
	if alreadyStopped(hcsWrap{syscall.Errno(0x5)}) {
		t.Fatal("access denied (0x5): alreadyStopped = true, want false (a real failure must surface)")
	}
}

// TestOperationPending — 0xC0370103 (shutdown/terminate ACCEPTED, running
// in the background) is a success, and nothing else is. The bare Errno
// hits the typed path; the live shape (hcsshim's ContainerError — which
// does NOT implement Unwrap, so the sentinel is unreachable) is caught by
// the string fallback.
func TestOperationPending(t *testing.T) {
	if operationPending(nil) {
		t.Fatal("nil: operationPending = true, want false")
	}
	if !operationPending(syscall.Errno(0xC0370103)) {
		t.Fatal("bare operation-pending (0xC0370103): operationPending = false, want true (the operation was ACCEPTED)")
	}
	// The live failure (2026-11-30, the admin-environment remove):
	// hcsshim's ContainerError wrap — no Unwrap to the sentinel, only the
	// English phrasing survives.
	opaque := fmt.Errorf("hcsshim::ComputeSystem::Terminate: failure in a Windows system call: The call to start an asynchronous operation succeeded and the operation is performed in the background. (0xc0370103)")
	if !operationPending(opaque) {
		t.Fatal("ContainerError-shaped pending: operationPending = false, want true (string fallback)")
	}
	if operationPending(syscall.Errno(0x5)) {
		t.Fatal("access denied (0x5): operationPending = true, want false (a real failure must surface)")
	}
}

// TestAlreadyRunningTyped — 0xC0370105 (Start on a running system) is a
// no-op success via the typed path; the live shape (hcsshim's SystemError
// wrap — no Unwrap to the sentinel) is caught by the string fallback;
// nothing else is.
func TestAlreadyRunningTyped(t *testing.T) {
	if !alreadyRunning(nil) {
		t.Fatal("nil: alreadyRunning = false, want true")
	}
	if !alreadyRunning(syscall.Errno(0xC0370105)) {
		t.Fatal("bare invalid-state (0xC0370105): alreadyRunning = false, want true")
	}
	// The live failure (2026-11-30, exec #2 of the meal-tracking chat):
	// the SystemError wrap — only the English phrasing survives.
	wrapped := fmt.Errorf("hcs::System::Start bevin-xin: failure in a Windows system call: The requested virtual machine or container operation is not valid in the current state. (0xc0370105)")
	if !alreadyRunning(wrapped) {
		t.Fatal("SystemError-shaped invalid-state: alreadyRunning = false, want true (string fallback)")
	}
	if alreadyRunning(syscall.Errno(0x5)) {
		t.Fatal("access denied (0x5): alreadyRunning = true, want false (a real failure must surface)")
	}
}
