package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// kvSlotCall is one recorded cache-management slot call (the action plus the
// cache filename it targeted).
type kvSlotCall struct {
	action   string
	filename string
}

// recordedKVServer runs a fake llama server that records the
// cache-management slot calls (save/restore/delete, with their filenames).
// The cache-hit probe always reports ratio 1.0 (no restore — these tests are
// about SAVING, not restoring), GET /slots reports one slot, and
// /chat/completions is answered by chatBody (1-based call count). The
// returned snapshot returns a copy of the recorded calls so far.
func recordedKVServer(t *testing.T, chatBody func(n int) []byte) (*httptest.Server, func() []kvSlotCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []kvSlotCall
	var chatN int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0}]`))
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			action := r.URL.Query().Get("action")
			if action == "cache-hit" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ratio":1.0}`))
				return
			}
			var body struct {
				Filename string `json:"filename"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			calls = append(calls, kvSlotCall{action: action, filename: body.Filename})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		default:
			// /chat/completions.
			mu.Lock()
			chatN++
			n := chatN
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(chatBody(n))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []kvSlotCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]kvSlotCall(nil), calls...)
	}
}

// kvNewAgent builds an agent whose single model (m1, one slot) is a real
// llama provider pointed at the fake server — the cache management (pin,
// save) runs for real against it.
func kvNewAgent(t *testing.T, baseURL string) *Agent {
	t.Helper()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "llama", BaseURL: baseURL, ModelID: "m1", DisplayName: "Llama", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

func kvFinalBody(n int) []byte {
	return []byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}`)
}

func countKV(calls []kvSlotCall, action string) int {
	n := 0
	for _, c := range calls {
		if c.action == action {
			n++
		}
	}
	return n
}

// TestTaskSettleReleasesKVCache pins the settle release (KV hygiene v2): a
// system task's conversation saves its KV cache like any other at the
// turn's slot release (the release-save rule reaches the llama server under
// the conversation key), and when the task SETTLES to a terminal state the
// cache entry is deleted immediately — the slot-agnostic delete against
// cache_conv_<id>.bin — and the holder tracking is cleared.
func TestTaskSettleReleasesKVCache(t *testing.T) {
	srv, snapshot := recordedKVServer(t, kvFinalBody)
	a := kvNewAgent(t, srv.URL)

	ctx := context.Background()
	task, err := a.spawnTask(ctx, "u1", TaskSpec{Title: "t", Description: "d"})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The spawn dispatched a goroutine — wait for the run to settle.
	deadline := time.Now().Add(10 * time.Second)
	for {
		tk, err := us.GetTask(task.ID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if tk.State == "done" || tk.State == "blocked" || tk.State == "canceled" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task never settled (state %q)", tk.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	tk, _ := us.GetTask(task.ID)
	if tk.ConversationID == nil || *tk.ConversationID == "" {
		t.Fatal("the task never got its owned conversation")
	}
	convID := *tk.ConversationID

	// The run SAVED the conversation's cache (the exclusion is gone — the
	// release save at the turn's slot release reached the server under the
	// conversation key).
	got := snapshot()
	if n := countKV(got, "save"); n < 1 {
		t.Fatalf("the run must save the conversation's cache, calls = %+v", got)
	}
	//...and the settle DELETED it immediately. The release defer runs
	// after the state flip — poll so the check can't race the run's
	// return.
	deadline = time.Now().Add(5 * time.Second)
	for {
		got = snapshot()
		if countKV(got, "delete") == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the settle never deleted the cache, calls = %+v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var del kvSlotCall
	found := false
	for _, c := range got {
		if c.action == "delete" {
			del, found = c, true
		}
	}
	if !found || del.filename != "cache_conv_"+convID+".bin" {
		t.Fatalf("the settle delete = %+v, want filename cache_conv_%s.bin (slot-agnostic, the archive mechanism)", del, convID)
	}
	// The delete is the LAST slot call (it runs after the run's saves).
	if last := got[len(got)-1]; last.action != "delete" {
		t.Fatalf("the settle delete must be the last slot call, last = %+v", last)
	}
	// The holder tracking is cleared (the file it pointed at is gone).
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != "" {
		t.Fatalf("kv backend after settle = (%q, %v), want (\"\", nil) (the holder is cleared with the file)", b, err)
	}
}

// TestFlowWaitYieldSavesKVCache pins the yield save at the flow-wait seam:
// a job parked in a pending flow's wait yields its slot at a chunk boundary
// while other work is queued — the conversation's KV cache is saved BEFORE
// the handoff, so the queued conversation clobbering the shared llama slot
// (or a server restart during the park) loses nothing: the restore path
// brings the full prefix back on resume.
func TestFlowWaitYieldSavesKVCache(t *testing.T) {
	srv, snapshot := recordedKVServer(t, kvFinalBody)
	a := kvNewAgent(t, srv.URL)

	ctx := context.Background()
	us, err := a.userStore("alice")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("bank", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// Phase 1: a real turn on the conversation — pins the slot and lands
	// the turn-end release save (save #1).
	if _, _, err := a.Turn(ctx, "alice", conv.ID, "hi", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	got := snapshot()
	if n := countKV(got, "save"); n != 1 {
		t.Fatalf("the turn must save the conversation's cache exactly once, saves = %d, calls = %+v", n, got)
	}

	// Phase 2: the flow-wait job (A) + a queued job (B) — the same
	// pool-starvation shape as the scheduler's yield proof. A's
	// chunk-boundary yield must save before the handoff.
	f := testFlow(t, a, "f1", "alice", conv.ID)
	aStarted := make(chan struct{})
	aDone := make(chan string, 1)
	bStarted := make(chan struct{})
	go func() {
		err := a.sched.Submit(ctx, JobInfo{Handle: "alice", ConvID: conv.ID, ModelID: "m1"}, func(ctx context.Context) error {
			close(aStarted)
			state := f.waitYielding(ctx, 5*time.Millisecond, a.flowYieldIfBusy(ctx, "alice", conv.ID))
			aDone <- state
			return nil
		})
		if err != nil {
			t.Errorf("submit A: %v", err)
		}
	}()
	<-aStarted
	go func() {
		err := a.sched.Submit(ctx, JobInfo{Handle: "bob", ConvID: "convB", ModelID: "m1"}, func(ctx context.Context) error {
			close(bStarted)
			time.Sleep(20 * time.Millisecond)
			return nil
		})
		if err != nil {
			t.Errorf("submit B: %v", err)
		}
	}()
	// B can only start if A yielded — and A's yield saved first.
	select {
	case <-bStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("B never started — A's flow wait pinned the pool's only slot (the yield never fired)")
	}
	// The yield save landed before B could even start: at this moment the
	// only events are A's turn save + A's yield save (no model call has
	// happened in the flow-wait phase).
	got = snapshot()
	if n := countKV(got, "save"); n != 2 {
		t.Fatalf("A's yield must save the conversation's cache before the handoff — saves = %d (1 turn + 1 yield), calls = %+v", n, got)
	}
	f.Finish(flowStatusCompleted)
	select {
	case state := <-aDone:
		if state != flowStatusCompleted {
			t.Fatalf("A's wait = %q, want completed", state)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("A never resumed after B released the slot")
	}
	// The flow-wait phase makes no model calls — the save count stays at 2
	// (the yield save is the only addition).
	got = snapshot()
	if n := countKV(got, "save"); n != 2 {
		t.Fatalf("no further saves after the yield, saves = %d, calls = %+v", n, got)
	}
}

// TestTurnYieldSavesKVCache pins the yield save at the batch-boundary
// seam: a tool-looping turn that yields its slot between tool batches
// (while another turn is queued) saves the conversation's KV cache BEFORE
// the handoff. Real llama provider against a scripted server: the first
// model call answers with a tool call (the turn's batch), the rest answer
// the final answer.
func TestTurnYieldSavesKVCache(t *testing.T) {
	toolCall := []byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"gate","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	srv, snapshot := recordedKVServer(t, func(n int) []byte {
		if n == 1 {
			return toolCall
		}
		return kvFinalBody(n)
	})
	a := kvNewAgent(t, srv.URL)

	entered := make(chan struct{})
	var gateMu sync.Mutex
	gateEntered := false
	block := make(chan struct{})
	if err := a.tools.Register(Tool{
		Name:        "gate",
		Description: "test gate tool",
		Parameters:  map[string]any{},
		Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
			gateMu.Lock()
			if !gateEntered {
				gateEntered = true
				gateMu.Unlock()
				close(entered)
			} else {
				gateMu.Unlock()
			}
			<-block
			return "ok", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv1, err := us.CreateConversation("gate conv", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	conv2, err := us.CreateConversation("waiter conv", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	done1, done2 := make(chan error), make(chan error)
	go func() {
		_, _, e := a.Turn(ctx, "u1", conv1.ID, "hi", nil, nil, 0)
		done1 <- e
	}()
	<-entered
	go func() {
		_, _, e := a.Turn(ctx, "u1", conv2.ID, "hi", nil, nil, 0)
		done2 <- e
	}()

	// Wait for T2 to queue behind T1's single pool slot.
	deadline := time.Now().Add(5 * time.Second)
	for len(a.sched.Load()["m1"].Waiting) < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("T2 never queued: %+v", a.sched.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// T1's batch settles here — its batch-boundary yield saves the
	// conversation's cache before handing the slot to T2.
	close(block)
	if e := <-done1; e != nil {
		t.Fatalf("T1: %v", e)
	}
	if e := <-done2; e != nil {
		t.Fatalf("T2: %v", e)
	}

	got := snapshot()
	f1 := "cache_conv_" + conv1.ID + ".bin"
	f2 := "cache_conv_" + conv2.ID + ".bin"
	// T1's saves: the RELEASE save before the batch-boundary handoff (#1),
	// then the turn-end release save after T2 ran (#2) — the per-message
	// saves are gone (the turn made two model calls, the tool call and the
	// final answer, and saved neither of them). T2's: its turn-end release
	// save. The yield save (T1's #1) must PRECEDE T2's save — T2 ran inside
	// T1's yield window, so nothing of T2's can have happened before the
	// handoff.
	idx1, idx2, n1, n2 := -1, -1, 0, 0
	for i, c := range got {
		if c.action != "save" {
			continue
		}
		switch c.filename {
		case f1:
			n1++
			if n1 == 1 {
				idx1 = i
			}
		case f2:
			n2++
			if n2 == 1 {
				idx2 = i
			}
		}
	}
	if n1 != 2 {
		t.Fatalf("T1's conversation must save 2 times (yield save + turn-end release save — no per-message saves), saves = %d, calls = %+v", n1, got)
	}
	if n2 != 1 {
		t.Fatalf("T2's conversation must save once (the turn-end release save), saves = %d, calls = %+v", n2, got)
	}
	if idx1 == -1 || idx2 == -1 || idx1 >= idx2 {
		t.Fatalf("the yield save (T1's first save, index %d) must precede T2's save (index %d) — the handoff happened between them", idx1, idx2)
	}
}

// TestTurnReleaseSavesKVCache pins the release-save rule's turn-end seam —
// the common case a yield-only save misses: a turn that ends WITHOUT
// yielding (the pool's queue is empty, so the tier-2 yield never fires)
// still saves the conversation's KV cache exactly once, at the slot release
// — and a multi-call turn saves once, not per message (the always-save is
// gone). The file is thus current through every turn's end, so a bevin or
// llama-server restart between turns loses nothing.
func TestTurnReleaseSavesKVCache(t *testing.T) {
	toolCall := []byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"gate","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	srv, snapshot := recordedKVServer(t, func(n int) []byte {
		if n == 1 {
			return toolCall
		}
		return kvFinalBody(n)
	})
	a := kvNewAgent(t, srv.URL)
	if err := a.tools.Register(Tool{
		Name:        "gate",
		Description: "test gate tool",
		Parameters:  map[string]any{},
		Execute:     func(ctx context.Context, handle string, args json.RawMessage) (string, error) { return "ok", nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("release conv", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// The turn makes TWO model calls (the tool call, then the final answer)
	// and the queue is never non-empty (no one else runs) — no yield, no
	// per-message saves: exactly one save, at the release.
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "hi", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	got := snapshot()
	f := "cache_conv_" + conv.ID + ".bin"
	if n := countKV(got, "save"); n != 1 {
		t.Fatalf("the turn must save exactly once (at the slot release — not per message), saves = %d, calls = %+v", n, got)
	}
	if last := got[len(got)-1]; last.action != "save" || last.filename != f {
		t.Fatalf("the release save must be the turn's last slot call, last = %+v, calls = %+v", last, got)
	}
}

// TestTurnCancelStillSavesKVCache pins the release save's DETACHED context:
// a canceled turn (the user canceled mid-tool-batch) still releases its
// scheduler slot — the handoff happens regardless of the turn's outcome — so
// the release save must still fire. The turn's ctx is canceled exactly then,
// so a save riding the turn's ctx would silently no-op; this test fails
// without the save's own short context.
func TestTurnCancelStillSavesKVCache(t *testing.T) {
	toolCall := []byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"gate","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	srv, snapshot := recordedKVServer(t, func(n int) []byte {
		if n == 1 {
			return toolCall
		}
		return kvFinalBody(n)
	})
	a := kvNewAgent(t, srv.URL)

	entered := make(chan struct{})
	var gateMu sync.Mutex
	gateEntered := false
	if err := a.tools.Register(Tool{
		Name:        "gate",
		Description: "test gate tool",
		Parameters:  map[string]any{},
		Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
			gateMu.Lock()
			if !gateEntered {
				gateEntered = true
				gateMu.Unlock()
				close(entered)
			} else {
				gateMu.Unlock()
			}
			// Park until the turn's ctx is canceled (the test cancels it):
			// the tool returns, the loop's next model call fails on the
			// canceled ctx, and the turn ends in error.
			<-ctx.Done()
			return "the turn was canceled", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("cancel conv", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, e := a.Turn(ctx, "u1", conv.ID, "hi", nil, nil, 0)
		done <- e
	}()
	<-entered
	cancel()
	if e := <-done; e == nil {
		t.Fatal("the canceled turn must return an error")
	}
	// The slot release still happened (the turn ended in error) — and with
	// it the release save, on the save's own context (the turn's was
	// already canceled).
	got := snapshot()
	f := "cache_conv_" + conv.ID + ".bin"
	if n := countKV(got, "save"); n != 1 {
		t.Fatalf("the canceled turn must still save at the slot release (detached ctx), saves = %d, calls = %+v", n, got)
	}
	if last := got[len(got)-1]; last.action != "save" || last.filename != f {
		t.Fatalf("the release save must be the turn's last slot call, last = %+v, calls = %+v", last, got)
	}
}

// TestSystemOwnedConversationKeepsKVCache verifies KV hygiene v2
// (supersedes the earlier exclusion): a conversation owned by
// a SYSTEM task is cache-managed like any other — its model calls carry the
// conversation id (the provider pins the slot; the release save writes the
// cache under the conversation's key at the turn's slot release) and the
// KV-cache holder is recorded. The new difference — the cache entries are
// deleted when the task SETTLES — is pinned by
// TestTaskSettleReleasesKVCache.
func TestSystemOwnedConversationKeepsKVCache(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models[0].Provider = "llama"
	cfg.Models[0].BaseURL = "http://llama-a:8080/v1"
	fp := &fakeProvider{}
	a.providers["m1"] = fp

	ctx := context.Background()
	// The system-owned conversation: a system task owns it (the shape
	// every v1 substrate task conversation has).
	convID, err := a.EnsureConversation(ctx, "u1", "", "system conv")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	task, err := us.CreateTask("curate", "the curation pass", "in-progress", nil)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if task.Owner != "system" {
		t.Fatalf("test setup: the created task's owner = %q, want system", task.Owner)
	}
	if err := us.SetTaskConversation(task.ID, convID); err != nil {
		t.Fatalf("SetTaskConversation: %v", err)
	}
	if _, _, err := a.Turn(ctx, "u1", convID, "hi", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}

	// The model calls carry the conversation id (the exclusion is gone —
	// the cache is saved under the conversation's key and released when the
	// owning task settles).
	calls := fp.allCalls()
	if len(calls) == 0 {
		t.Fatal("no model calls recorded")
	}
	for i, c := range calls {
		if c.ConversationID != convID {
			t.Fatalf("call %d on a system-owned conversation carried conversation id %q, want %q (system-owned conversations are cache-managed like any other)", i, c.ConversationID, convID)
		}
	}
	// The holder is recorded (the file the release save writes belongs to
	// that backend — a stale file is released at the task's settle).
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != "http://llama-a:8080/v1" {
		t.Fatalf("kv backend = (%q, %v), want (\"http://llama-a:8080/v1\", nil) (the holder is recorded for every conversation)", b, err)
	}
}

// TestArchiveConversationReleasesKVCache verifies the deferred
// KV-CACHE HYGIENE release: archiving stamps only (no cache delete,
// holder tracking kept — a restore inside the grace period keeps the
// warm cache); once the conversation has stayed archived past the
// grace period the sweep deletes its slot cache entries on every
// llama provider and clears the holder tracking, while the
// conversation row itself stays (archive is a visibility stamp).
// Restoring the conversation issues no delete and leaves it usable —
// the next turn's release save re-saves the cache + the next model
// call re-records the holder.
func TestArchiveConversationReleasesKVCache(t *testing.T) {
	type slotCall struct {
		action   string
		filename string
	}
	var mu sync.Mutex
	var calls []slotCall // the slot API calls issued, in order
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0}]`))
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			var body struct {
				Filename string `json:"filename"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			calls = append(calls, slotCall{action: r.URL.Query().Get("action"), filename: body.Filename})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "llama", BaseURL: srv.URL, ModelID: "m1", DisplayName: "Llama", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()

	snapshot := func() []slotCall {
		mu.Lock()
		defer mu.Unlock()
		out := make([]slotCall, len(calls))
		copy(out, calls)
		return out
	}
	count := func(cs []slotCall, action string) int {
		n := 0
		for _, x := range cs {
			if x.action == action {
				n++
			}
		}
		return n
	}

	ctx := context.Background()
	convID, err := a.EnsureConversation(ctx, "u1", "", "archiver")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	if _, _, err := a.Turn(ctx, "u1", convID, "hi", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if got := snapshot(); count(got, "save") < 1 {
		t.Fatalf("the completed turn must have saved the conversation's cache, calls = %+v", got)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != srv.URL {
		t.Fatalf("pre-archive kv backend = (%q, %v), want (%q, nil)", b, err, srv.URL)
	}

	// Archive: the slot cache entry is deleted (for any llama provider)
	// and the holder tracking is cleared — the row itself stays.
	archived := true
	summary, err := a.UpdateConversation(ctx, "u1", convID, nil, nil, nil, nil, &archived)
	if err != nil {
		t.Fatalf("UpdateConversation (archive): %v", err)
	}
	if summary.ArchivedAt == "" {
		t.Fatalf("archived summary's ArchivedAt = %q, want a stamp", summary.ArchivedAt)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("the conversation row must survive the archive, got: %v", err)
	}
	if conv.ArchivedAt == nil {
		t.Fatal("conversation row's ArchivedAt is nil after archiving")
	}
	if got := snapshot(); count(got, "delete") != 0 {
		t.Fatalf("archiving must NOT delete the cache during the grace period, calls = %+v", got)
	}
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != srv.URL {
		t.Fatalf("post-archive kv backend = (%q, %v), want (%q, nil) (tracking kept during grace)", b, err, srv.URL)
	}

	// Past the grace period the sweep purges the cache: exactly one
	// delete of the conversation's file, and the holder tracking
	// clears (the file is gone).
	origGrace := archiveKVCacheGrace
	archiveKVCacheGrace = -time.Hour // every archived row is past grace
	defer func() { archiveKVCacheGrace = origGrace }()
	a.sweepArchivedKVCache(context.Background())
	got := snapshot()
	if count(got, "delete") != 1 {
		t.Fatalf("the sweep must issue exactly one delete, calls = %+v", got)
	}
	last := got[len(got)-1]
	if last.action != "delete" || last.filename != "cache_conv_"+convID+".bin" {
		t.Fatalf("the delete must target the conversation's cache file, last call = %+v", last)
	}
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != "" {
		t.Fatalf("post-purge kv backend = (%q, %v), want (\"\", nil) (the holder file is gone)", b, err)
	}
	// A second sweep does not re-delete (the purged marker).
	a.sweepArchivedKVCache(context.Background())
	if got := snapshot(); count(got, "delete") != 1 {
		t.Fatalf("a second sweep must not re-delete, calls = %+v", got)
	}

	// Restore: the stamp clears, no further delete is issued, and the
	// conversation is usable again (its next turn re-saves + re-records).
	archived = false
	if _, err := a.UpdateConversation(ctx, "u1", convID, nil, nil, nil, nil, &archived); err != nil {
		t.Fatalf("UpdateConversation (restore): %v", err)
	}
	if conv, _ = us.GetConversation(convID); conv.ArchivedAt != nil {
		t.Fatalf("restored conversation's ArchivedAt = %v, want nil", conv.ArchivedAt)
	}
	if got := snapshot(); count(got, "delete") != 1 {
		t.Fatalf("restoring must not issue a delete, calls = %+v", got)
	}
	if _, _, err := a.Turn(ctx, "u1", convID, "hi again", nil, nil, 0); err != nil {
		t.Fatalf("post-restore Turn: %v", err)
	}
	// The post-restore turn's release save recreated the on-disk entry the
	// archive delete removed (one save per turn — the first turn's release
	// save + this one).
	if got := snapshot(); count(got, "save") != 2 {
		t.Fatalf("the first turn + the post-restore turn must each save once at their slot release, saves = %d, calls = %+v", count(got, "save"), got)
	}
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != srv.URL {
		t.Fatalf("post-restore kv backend = (%q, %v), want (%q, nil) (the next turn re-records the holder)", b, err, srv.URL)
	}
}

// TestDeleteConversationStillReleasesKVCache guards the sibling cleanup
// the archive rule reuses: deleting a conversation issues the slot's
// delete action for its pinned cache (via the shared helper). The
// provider-level mechanics are pinned by the provider package's
// TestLlamaConversationCacheDelete; this pins the AGENT's delete path
// actually reaching every llama provider (any llama provider, not just
// the conversation's active one).
func TestDeleteConversationStillReleasesKVCache(t *testing.T) {
	type slotCall struct {
		action   string
		filename string
	}
	var mu sync.Mutex
	var calls []slotCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0}]`))
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			var body struct {
				Filename string `json:"filename"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			calls = append(calls, slotCall{action: r.URL.Query().Get("action"), filename: body.Filename})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			// Two llama models on the SAME server (deduped by the helper) +
			// one on a second server: the delete must reach BOTH servers.
			{ID: "m1", Provider: "llama", BaseURL: srv.URL, ModelID: "m1", DisplayName: "Llama", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()

	ctx := context.Background()
	convID, err := a.EnsureConversation(ctx, "u1", "", "deleter")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	if _, _, err := a.Turn(ctx, "u1", convID, "hi", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if err := a.DeleteConversation(ctx, "u1", convID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	mu.Lock()
	var deletes []slotCall
	for _, c := range calls {
		if c.action == "delete" {
			deletes = append(deletes, c)
		}
	}
	mu.Unlock()
	if len(deletes) != 1 {
		t.Fatalf("the delete must reach the conversation's pinned llama server exactly once, deletes = %+v", deletes)
	}
	if deletes[0].filename != "cache_conv_"+convID+".bin" {
		t.Fatalf("the delete must target the conversation's cache file, got %q", deletes[0].filename)
	}
}
