package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestCronPeriod pins the v1 schedule parsing: interval kind, single-unit
// values, and the rejections (unknown kind, empty, unparsable, non-positive).
func TestCronPeriod(t *testing.T) {
	for _, tc := range []struct {
		kind, value string
		want        time.Duration
		wantErr     bool
	}{
		{"interval", "1m", time.Minute, false},
		{"interval", "30s", 30 * time.Second, false},
		{"interval", "2h", 2 * time.Hour, false},
		{"interval", "1d", 24 * time.Hour, false},
		{"interval", "2d", 48 * time.Hour, false},
		{"interval", "1.5d", 0, true}, // fractional days: no
		{"interval", "", 0, true},
		{"interval", "5", 0, true}, // a bare number is not a duration (Go's ParseDuration)
		{"interval", "1x", 0, true},
		{"interval", "-1m", 0, true},
		{"cron", "0 9 * * *", 0, true}, // v2 kind
	} {
		d, err := CronPeriod(tc.kind, tc.value)
		if tc.wantErr {
			if err == nil {
				t.Errorf("CronPeriod(%q, %q): expected error, got %v", tc.kind, tc.value, d)
			}
			continue
		}
		if err != nil || d != tc.want {
			t.Errorf("CronPeriod(%q, %q) = %v, %v; want %v", tc.kind, tc.value, d, err, tc.want)
		}
	}
}

// TestCronAt pins the one-shot schedule parsing: RFC3339 (with and
// without an offset — the same instant), a bare unix-seconds integer
// (verbatim), and the rejections (unparsable, empty, non-positive).
func TestCronAt(t *testing.T) {
	want := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC).Unix()
	if got, err := CronAt("2026-11-29T12:00:00Z"); err != nil || got != want {
		t.Fatalf("CronAt(RFC3339 Z) = %d (err %v), want %d", got, err, want)
	}
	// The same instant, offset form.
	if got, err := CronAt("2026-11-29T17:30:00+05:30"); err != nil || got != want {
		t.Fatalf("CronAt(RFC3339 offset) = %d (err %v), want the same instant %d", got, err, want)
	}
	// A unix-seconds integer passes through verbatim.
	if got, err := CronAt("1795951448"); err != nil || got != 1795951448 {
		t.Fatalf("CronAt(unix) = %d (err %v), want 1795951448", got, err)
	}
	for _, bad := range []string{"", "tomorrow", "12:00", "2026-13-01T00:00:00Z", "0", "-5"} {
		if _, err := CronAt(bad); err == nil {
			t.Fatalf("CronAt(%q) succeeded, want an error", bad)
		}
	}
}

// TestCronJobRoundTrip pins the job row lifecycle: upsert-insert, the
// system-owner sync (a drifted SYSTEM row is overwritten but its clock
// state survives), the user-owner protection (an existing USER row's
// definition is never clobbered), the due query, and the advance/fire
// bookkeeping.
func TestCronJobRoundTrip(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().Unix()
	base := CronJob{
		ID: "j1", Name: "memory curation", Owner: "system", Enabled: true,
		ScheduleKind: "interval", ScheduleValue: "1m",
		HookSource:   "def main(state):\n    return {\"fire\": False, \"reason\": \"x\"}",
		ActionKind:   "task",
		ActionConfig: `{"title": "memory curation"}`,
		NextDueAt:    now, CreatedAt: now,
	}
	if err := s.UpsertCronJob(base); err != nil {
		t.Fatalf("UpsertCronJob: %v", err)
	}
	got, err := s.GetCronJob("j1")
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if got.Name != "memory curation" || !got.Enabled || got.NextDueAt != now {
		t.Errorf("round trip: %+v", got)
	}
	if _, err := s.GetCronJob("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing job: %v (want ErrNotFound)", err)
	}

	// A drifted system row: the boot sync overwrites the definition but
	// the clock state survives — advance the clock first (as a previous
	// tick would have), then resync, then check the clock is intact.
	if err := s.AdvanceCronJob("j1", now, "fired", "a previous tick", now+60); err != nil {
		t.Fatalf("advance for resync test: %v", err)
	}
	base.Name = "memory curation (synced)"
	base.HookSource = "def main(state):\n    return {\"fire\": True}"
	if err := s.UpsertCronJob(base); err != nil {
		t.Fatalf("resync: %v", err)
	}
	got, _ = s.GetCronJob("j1")
	if got.Name != "memory curation (synced)" || got.HookSource != "def main(state):\n    return {\"fire\": True}" {
		t.Errorf("system resync did not overwrite the definition: %+v", got)
	}
	if got.NextDueAt != now+60 {
		t.Errorf("system resync lost the clock state: next_due_at = %d", got.NextDueAt)
	}

	// A USER row: the definition of an existing user job is never
	// clobbered by a same-id upsert (v1 has no user creation path; the
	// rule guards the follow-up).
	user := CronJob{ID: "j2", Name: "user job", Owner: "user", Enabled: true,
		ScheduleKind: "interval", ScheduleValue: "1h", ActionKind: "log", NextDueAt: now, CreatedAt: now}
	if err := s.UpsertCronJob(user); err != nil {
		t.Fatalf("user upsert: %v", err)
	}
	user.Name = "clobber attempt"
	user.ActionKind = "task"
	if err := s.UpsertCronJob(user); err != nil {
		t.Fatalf("user re-upsert: %v", err)
	}
	got, _ = s.GetCronJob("j2")
	if got.Name != "user job" || got.ActionKind != "log" {
		t.Errorf("user row was clobbered: %+v", got)
	}

	// The due query: only enabled + due jobs. The resync test advanced j1
	// to now+60, so at `now` only j2 is due; advancing j2 empties the set,
	// and j1 comes due a minute later.
	if jobs, err := s.ListDueCronJobs(now); err != nil || len(jobs) != 1 || jobs[0].ID != "j2" {
		t.Fatalf("ListDueCronJobs(now) = %d jobs, %v", len(jobs), err)
	}
	if err := s.AdvanceCronJob("j2", now, "fired", "hook said fire", now+3600); err != nil {
		t.Fatalf("AdvanceCronJob: %v", err)
	}
	if jobs, _ := s.ListDueCronJobs(now); len(jobs) != 0 {
		t.Errorf("after advancing j2: %+v", jobs)
	}
	got, _ = s.GetCronJob("j2")
	if got.LastStatus != "fired" || got.LastRunAt == nil || *got.LastRunAt != now || got.NextDueAt != now+3600 {
		t.Errorf("advance bookkeeping: %+v", got)
	}
	if got.LastFiredAt != nil {
		t.Errorf("AdvanceCronJob must not stamp last_fired_at: %+v", got)
	}

	// Paused jobs are never due (j1 comes due at now+60).
	if err := s.SetCronJobEnabled("j1", false); err != nil {
		t.Fatalf("SetCronJobEnabled: %v", err)
	}
	if jobs, _ := s.ListDueCronJobs(now + 60); len(jobs) != 0 {
		t.Errorf("disabled job still due: %+v", jobs)
	}
	if err := s.SetCronJobEnabled("j1", true); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	if jobs, _ := s.ListDueCronJobs(now + 60); len(jobs) != 1 || jobs[0].ID != "j1" {
		t.Errorf("re-enabled job not due: %+v", jobs)
	}

	// Fire stamp + delete (with its run history).
	if err := s.RecordCronFire("j1", now+5); err != nil {
		t.Fatalf("RecordCronFire: %v", err)
	}
	if got, _ = s.GetCronJob("j1"); got.LastFiredAt == nil || *got.LastFiredAt != now+5 {
		t.Errorf("fire stamp: %+v", got)
	}
	if err := s.DeleteCronJob("j1"); err != nil {
		t.Fatalf("DeleteCronJob: %v", err)
	}
	if _, err := s.GetCronJob("j1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted job still found: %v", err)
	}
	if err := s.DeleteCronJob("j1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("double delete: %v", err)
	}
}

// TestCronRunAudit pins the append-only audit: rows land newest-first,
// the task_id/context columns round-trip (nil when empty), and the prune
// keeps the most recent N per job without touching other jobs.
func TestCronRunAudit(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().Unix()
	for _, id := range []string{"a", "b"} {
		_ = s.UpsertCronJob(CronJob{ID: id, Name: id, Owner: "system", Enabled: true,
			ScheduleKind: "interval", ScheduleValue: "1m", ActionKind: "log", NextDueAt: now, CreatedAt: now})
	}
	for i := 0; i < 5; i++ {
		r := CronRun{JobID: "a", TickAt: now + int64(i), Status: "fired", Reason: "r",
			Context: `{"bugs": ` + string(rune('0'+i)) + `}`}
		if i%2 == 0 {
			r.Fired = true
			tid := "task-" + string(rune('0'+i))
			r.TaskID = tid
		}
		if err := s.AppendCronRun(r); err != nil {
			t.Fatalf("AppendCronRun: %v", err)
		}
	}
	_ = s.AppendCronRun(CronRun{JobID: "b", TickAt: now, Status: "skipped-running", Reason: "busy"})

	runs, err := s.ListCronRuns("a", 0)
	if err != nil || len(runs) != 5 {
		t.Fatalf("ListCronRuns(a) = %d, %v", len(runs), err)
	}
	if runs[0].TickAt != now+4 || !runs[0].Fired || runs[0].TaskID != "task-4" {
		t.Errorf("newest-first: %+v", runs[0])
	}
	if runs[1].TaskID != "" {
		t.Errorf("odd run had a task_id: %+v", runs[1])
	}

	// Prune keeps the most recent per job only.
	if err := s.PruneCronRuns("a", 2); err != nil {
		t.Fatalf("PruneCronRuns: %v", err)
	}
	runs, _ = s.ListCronRuns("a", 0)
	if len(runs) != 2 || runs[0].TickAt != now+4 || runs[1].TickAt != now+3 {
		t.Errorf("prune kept the wrong rows: %+v", runs)
	}
	if runs, _ := s.ListCronRuns("b", 0); len(runs) != 1 {
		t.Errorf("prune touched another job: %+v", runs)
	}
}

// TestCronRunClose pins the command action's close path: the job's
// newest OPEN row gets the final status + reason + captured output +
// the task link; closed rows are untouched; a close with no open row
// is a no-op (the run's goroutine always finds the row it opened).
func TestCronRunClose(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().Unix()
	_ = s.UpsertCronJob(CronJob{ID: "c", Name: "c", Owner: "user", Enabled: true,
		ScheduleKind: "interval", ScheduleValue: "1m", ActionKind: "command", NextDueAt: now, CreatedAt: now})
	oldStart, oldFinish := now-60, now-59
	_ = s.AppendCronRun(CronRun{JobID: "c", TickAt: now - 60, Fired: true, Status: "fired", Reason: "old",
		StartedAt: &oldStart, FinishedAt: &oldFinish})
	start := now
	_ = s.AppendCronRun(CronRun{JobID: "c", TickAt: now, Fired: true, Status: "fired", Reason: "firing", StartedAt: &start})

	if err := s.CloseCronRun("c", now+1, "fired", "spawned task t9", "3 new messages", "t9"); err != nil {
		t.Fatalf("CloseCronRun: %v", err)
	}
	run, err := s.LastFiredCronRun("c")
	if err != nil {
		t.Fatalf("LastFiredCronRun: %v", err)
	}
	if run.FinishedAt == nil || *run.FinishedAt != now+1 {
		t.Fatalf("finished_at = %v, want %d", run.FinishedAt, now+1)
	}
	if run.Status != "fired" || run.Reason != "spawned task t9" {
		t.Fatalf("final = {%q %q}, want the close's status + reason", run.Status, run.Reason)
	}
	if run.Output != "3 new messages" {
		t.Fatalf("output = %q, want the captured output", run.Output)
	}
	if run.TaskID != "t9" {
		t.Fatalf("task_id = %q, want t9 (the conditional task link)", run.TaskID)
	}
	// The older closed row is untouched (the close touches only the
	// newest open row).
	runs, _ := s.ListCronRuns("c", 0)
	if len(runs) != 2 || runs[1].Reason != "old" || runs[1].Output != "" || runs[1].TaskID != "" {
		t.Fatalf("older row was touched: %+v", runs[1])
	}
	// A second close is a no-op (no open row — no error, no change).
	if err := s.CloseCronRun("c", now+2, "fired", "again", "again", ""); err != nil {
		t.Fatalf("no-op close: %v", err)
	}
	if run, _ := s.LastFiredCronRun("c"); run.Reason != "spawned task t9" || *run.FinishedAt != now+1 {
		t.Fatalf("the no-op close changed the row: %+v", run)
	}
}

// TestEncodeCronContext pins the audit/prompt cap: under the cap the JSON
// is verbatim; over it, head + marker (a runaway hook can neither bloat
// the store row nor the task prompt).
func TestEncodeCronContext(t *testing.T) {
	if got := EncodeCronContext(nil, 100); got != "" {
		t.Errorf("nil: %q", got)
	}
	if got := EncodeCronContext(map[string]any{"k": 1}, 100); got != `{"k":1}` {
		t.Errorf("small: %q", got)
	}
	big := map[string]any{"k": strings.Repeat("x", 300)}
	got := EncodeCronContext(big, 100)
	// 100 head bytes + the 14-byte "...(truncated)" marker.
	if len(got) != 114 || !strings.HasSuffix(got, "...(truncated)") {
		t.Errorf("cap: %d bytes, %q", len(got), got[len(got)-20:])
	}
}
