package agent

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
)

// captureLog swaps the standard logger's output for a buffer and
// returns a restore func. Perf lines go through log.Print, so this
// captures them without a serverlog file open.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(old); log.SetFlags(oldFlags) })
	return &buf
}

func TestTurnTimingAccumulatesAndLogsDone(t *testing.T) {
	buf := captureLog(t)
	tt := newTurnTiming()
	tt.markSetup()
	tt.addBuild(11 * time.Millisecond)
	tt.addCompact(22 * time.Millisecond)
	tt.storeMS, tt.queueMS, tt.persistMS, tt.skillMS = 7*time.Millisecond, 3*time.Millisecond, 9*time.Millisecond, 5*time.Millisecond
	tt.recordModelCall("u1", "c1", 0, "m1", 40*time.Millisecond, 40*time.Millisecond, 90*time.Millisecond,
		&provider.Result{Usage: &provider.Usage{PromptTokens: 10, CompletionTokens: 5, PromptMS: 30, PredictedMS: 50, PromptN: 10, PredictedN: 5}}, nil)
	tt.recordTool("u1", "c1", "exec", 6*time.Second, true) // slow: own line
	tt.recordTool("u1", "c1", "remember", 3*time.Millisecond, true)
	tt.logDone("u1", "c1", "pin-model", "ok", nil, 42)

	got := buf.String()
	if !strings.Contains(got, "perf event=model.call handle=u1 conv=c1 iter=0 model=m1 first_delta_ms=40 prefill_ms=40 total_ms=90 decode_ms=50 status=ok prompt_tokens=10 completion_tokens=5 tok_per_sec=100 prompt_ms=30 predicted_ms=50 prompt_n=10 predicted_n=5") {
		t.Fatalf("missing model.call line:\n%s", got)
	}
	if !strings.Contains(got, "perf event=tool.slow handle=u1 conv=c1 name=exec total_ms=6000 ok=true") {
		t.Fatalf("missing slow tool line:\n%s", got)
	}
	// The fast tool gets no line of its own; the summary carries it.
	if strings.Count(got, "perf event=tool.slow") != 1 {
		t.Fatalf("fast tool logged a slow line:\n%s", got)
	}
	done := ""
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		if strings.Contains(line, "event=turn.done") {
			done = line
		}
	}
	for _, want := range []string{
		"event=turn.done", "model=m1", "build_ms=11", "compact_ms=22",
		"store_ms=7", "queue_ms=3", "persist_ms=9", "skill_ms=5",
		"tool_ms=6003", "first_delta_ms=40", "iterations=1", "model_calls=1",
		"tool_calls=2", "reply_chars=42", "status=ok",
	} {
		if !strings.Contains(done, want) {
			t.Fatalf("turn.done missing %q:\n%s", want, done)
		}
	}
	if strings.Contains(done, "err=") {
		t.Fatalf("ok turn.done carries an err field: %s", done)
	}
}

// TestTurnEmitsPerfLines runs a real turn through the fake provider
// and asserts the scheduled + model + done perf lines land in the log
// — the end-to-end proof that a stuck message leaves a phase
// breakdown behind.
func TestTurnEmitsPerfLines(t *testing.T) {
	buf := captureLog(t)
	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{{
			ID: "m1", Provider: "openai", BaseURL: "http://u", ModelID: "m1",
			DisplayName: "M", MaxContext: 1000, Slots: 1, Enabled: true,
		}},
	}
	a, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()
	a.providers["m1"] = &fakeProvider{}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	if _, _, err := a.Turn(context.Background(), "u1", convID, "hi", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	got := buf.String()
	for _, want := range []string{
		"perf event=turn.scheduled handle=u1 conv=" + convID + " model=m1",
		"lock_wait_ms=", "queue_wait_ms=", "run_ms=", "status=ok",
		"perf event=model.call handle=u1 conv=" + convID + " iter=0 model=m1",
		"first_delta_ms=", "total_ms=",
		"perf event=turn.done handle=u1 conv=" + convID + " model=m1",
		"setup_ms=", "store_ms=", "queue_ms=", "persist_ms=", "skill_ms=",
		"build_ms=", "model_ms=", "tool_ms=", "compact_ms=",
		"iterations=1", "model_calls=1", "status=ok",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("log missing %q:\n%s", want, got)
		}
	}
}
