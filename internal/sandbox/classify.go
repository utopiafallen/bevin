package sandbox

import (
	"strings"
)

// The HCS error classifiers (shared, not windows-tagged, so the string
// matching is unit-testable on every platform — the windows.go backend is
// the only caller). They classify errors from the Host Compute Service
// WITHOUT depending on a specific win32 error text: HCS wraps its native
// errors in a few English phrasings, and the native ERROR_* strings vary
// by locale on the host, so the match is on the message shapes that have
// actually been observed.
//
// ON WINDOWS THESE ARE THE FALLBACK: classify_windows.go runs the typed
// sentinel check first (errors.Is against hcsshim's ErrComputeSystemDoesNotExist
// & co — numeric, locale-independent), then these string matches, because
// the English text below is the host-localized FormatMessage of the same
// codes and renders in the host language elsewhere.

// isNotFound reports whether an HCS error means "no such compute system"
// (the caller's reattach/destroy step must treat it as a clean miss, not
// a failure). The phrasings:
//
//   - "cannot find the process" / "The system cannot find the file" — the
//     native win32 ERROR_FILE_NOT_FOUND family (the hcsshim plumbing)
//   - "not found" — the generic hcsshim wrap
//   - "identifier does not exist" — HCS's OWN message for a missing
//     compute system: "A virtual machine or container with the specified
//     identifier does not exist." (observed live: hcs::OpenComputeSystem
//     bevin-<handle>). The match is on "identifier" (not a bare
//     "does not exist" — that would also swallow unrelated phrasings,
//     e.g. a service lookup failure). Missing this one (2026-11-28,
//     user's live instance) made Ensure's reattach lookup report
//     "looking up the container failed" for a container that simply was
//     never created — so the create path was unreachable and the
//     container stayed absent forever.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "cannot find the process") ||
		strings.Contains(s, "The system cannot find the file") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "identifier does not exist")
}

// isAlreadyRunning reports whether a Start failed because the system is
// already up (a no-op success — the caller proceeds).
func isAlreadyRunning(err error) bool {
	if err == nil {
		return true // Start on a running system is a no-op success
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "already") || strings.Contains(s, "running") ||
		// The observed HCS message for Start on a RUNNING system (live,
		// 2026-11-30, the meal-tracking chat): INVALID_STATE 0xC0370105
		// — "The requested virtual machine or container operation is not
		// valid in the current state." — which contains neither
		// "already" nor "running". Missing it made the SECOND sandbox
		// operation in a row always fail (the first Ensure starts the
		// container; every later Ensure's Start is then "invalid").
		strings.Contains(s, "not valid in the current state")
}

// isAlreadyStopped reports whether a Shutdown/Terminate failed because the
// system was already down (a no-op success).
func isAlreadyStopped(err error) bool {
	if err == nil {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "not running") || strings.Contains(s, "stopped") || strings.Contains(s, "terminated")
}

// isOperationPending reports whether a Shutdown/Terminate was ACCEPTED and
// is running in the background (a success — the caller's subsequent
// wait collects the completion). The observed HCS phrasing (live,
// 2026-11-30, the admin-environment remove): "The call to start an
// asynchronous operation succeeded and the operation is performed in the
// background." The match is on "asynchronous operation succeeded" — the
// distinctive part; "operation" alone is too generic.
func isOperationPending(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "asynchronous operation succeeded")
}
