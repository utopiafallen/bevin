package agent

import (
	"context"
	"sync"
	"testing"
	"time"
)

// submitGrant runs one job and reports the pool it was granted (the
// queueGrant stamp — the pool the work actually runs in).
func submitGrant(t *testing.T, s *Scheduler, info JobInfo) string {
	t.Helper()
	granted := make(chan string, 1)
	err := s.Submit(context.Background(), info, func(jobCtx context.Context) error {
		g, ok := queueGrantFromContext(jobCtx)
		if !ok {
			t.Errorf("no queueGrant stamp on the job context")
			return nil
		}
		granted <- g.model
		return nil
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return <-granted
}

// TestSubmitQueuesOnPreferredPool pins the KV-holder preference: a job
// submitted with a PreferredModelID is granted the holder's pool (not
// the pin's) when it has a free slot, and the dashboard reports the
// pool it runs in.
func TestSubmitQueuesOnPreferredPool(t *testing.T) {
	s := NewScheduler(func(string) int { return 1 })
	got := submitGrant(t, s, JobInfo{Handle: "u", ConvID: "c", ModelID: "pin", PreferredModelID: "holder"})
	if got != "holder" {
		t.Fatalf("grant = %q, want the holder pool", got)
	}
}

// TestSubmitPreferredDownFallsBackToPin pins the fallback: a holder
// pool that cannot serve (known-down) sends the job to its pin instead.
func TestSubmitPreferredDownFallsBackToPin(t *testing.T) {
	s := NewScheduler(func(string) int { return 1 })
	s.SetRouteInfo(func(id string) (bool, string) {
		if id == "holder" {
			return false, "u2"
		}
		return true, ""
	})
	got := submitGrant(t, s, JobInfo{Handle: "u", ConvID: "c", ModelID: "pin", PreferredModelID: "holder"})
	if got != "pin" {
		t.Fatalf("grant = %q, want the pin (the holder is down)", got)
	}
}

// TestSubmitPreferredBusyQueuesInPreferredPool pins the queued case:
// when the holder's slot is busy, the job waits IN the holder's queue
// (not the pin's) and runs on the holder once it frees.
func TestSubmitPreferredBusyQueuesInPreferredPool(t *testing.T) {
	s := NewScheduler(func(string) int { return 1 })
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = s.Submit(context.Background(), JobInfo{Handle: "u", ConvID: "occupant", ModelID: "holder"}, func(context.Context) error {
			<-release
			return nil
		})
	}()
	// Wait until the holder's slot is actually occupied.
	deadline := time.Now().Add(2 * time.Second)
	for s.Load()["holder"].Busy != 1 {
		if time.Now().After(deadline) {
			t.Fatal("occupant never took the holder's slot")
		}
		time.Sleep(5 * time.Millisecond)
	}
	done := make(chan string, 1)
	go func() {
		done <- submitGrant(t, s, JobInfo{Handle: "u", ConvID: "c", ModelID: "pin", PreferredModelID: "holder"})
	}()
	// The job must wait in the holder's queue, not the pin's.
	deadline = time.Now().Add(2 * time.Second)
	for len(s.Load()["holder"].Waiting) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("job not waiting in the holder's queue (load: %+v)", s.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(s.Load()["pin"].Waiting) != 0 {
		t.Fatalf("job queued in the pin's pool too (load: %+v)", s.Load())
	}
	if w := s.Load()["holder"].Waiting[0]; w.ModelID != "holder" {
		t.Fatalf("queued job reports ModelID %q, want the pool it waits in", w.ModelID)
	}
	close(release)
	wg.Wait()
	if got := <-done; got != "holder" {
		t.Fatalf("grant after release = %q, want the holder pool", got)
	}
}
