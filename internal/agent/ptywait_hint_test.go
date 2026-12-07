// The stall signal the pty wait result carries (the dead-end-hang fix):
// a long no-output streak on a running state tells the model to send
// input or leave — on platforms that cannot report the wait reason
// (windows v1), that hint is the "you can send input now" signal.
package agent

import (
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/sandbox"
)

func TestPtyWaitStallHint(t *testing.T) {
	// A long idle on a running state: the hint is present (both exits —
	// send the answer, or close + report when nothing can answer).
	s := renderPtyWait(sandbox.PtyWaitResult{State: sandbox.PtyStateRunning, TotalBytes: 12, IdleSeconds: ptyIdleHintSec + 25})
	if !strings.Contains(s, "no output for ~40s") {
		t.Fatalf("renderPtyWait = %q, want the stall hint (no output for ~40s)", s)
	}
	if !strings.Contains(s, "env_pty_input") || !strings.Contains(s, "close the session") {
		t.Fatalf("stall hint = %q, want the two exits (send input / close + report)", s)
	}
	// The grace period: an early silence stays quiet.
	s = renderPtyWait(sandbox.PtyWaitResult{State: sandbox.PtyStateRunning, TotalBytes: 12, IdleSeconds: ptyIdleHintSec - 5})
	if strings.Contains(s, "no output for ~") {
		t.Fatalf("renderPtyWait = %q, want no hint under the grace period", s)
	}
	// Fresh output: no hint regardless of the streak.
	s = renderPtyWait(sandbox.PtyWaitResult{State: sandbox.PtyStateRunning, TotalBytes: 12, NewOutput: "press any key\n", IdleSeconds: 60})
	if strings.Contains(s, "no output for ~") {
		t.Fatalf("renderPtyWait = %q, want no hint with fresh output", s)
	}
	// The waiting_input state already carries the prompt contract.
	s = renderPtyWait(sandbox.PtyWaitResult{State: sandbox.PtyStateWaitingInput, Prompt: "Password: ", TotalBytes: 12, IdleSeconds: 90})
	if !strings.Contains(s, "waiting_input") {
		t.Fatalf("renderPtyWait = %q, want the waiting_input state", s)
	}
}
