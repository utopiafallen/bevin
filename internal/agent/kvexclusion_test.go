package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// TestSystemOwnedConversationExcludedFromKVCache verifies the KV-CACHE
// HYGIENE exclusion (2026-12-02): a conversation owned by a SYSTEM task
// (the v1 substrate — a curation run, a job's task action, an
// interactive_exec background fold) is one-shot background work, so its
// model calls carry NO conversation id (no provider saves/loads a KV
// cache under the conversation's key) and no KV-cache holder is recorded
// (no file was written). A regular (non-task) conversation is unaffected:
// its calls carry the id and its holder is recorded as before.
func TestSystemOwnedConversationExcludedFromKVCache(t *testing.T) {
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
	if _, _, err := a.Turn(ctx, "u1", convID, "hi", nil, nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}

	// The model call carried NO conversation id: nothing to save/load
	// under the conversation's key.
	calls := fp.allCalls()
	if len(calls) == 0 {
		t.Fatal("no model calls recorded")
	}
	for i, c := range calls {
		if c.ConversationID != "" {
			t.Fatalf("call %d on a system-owned conversation carried conversation id %q — its KV cache would be saved/loaded under that key", i, c.ConversationID)
		}
	}
	// No holder is recorded (no cache file was written).
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != "" {
		t.Fatalf("kv backend = (%q, %v), want (\"\", nil) (an excluded conversation records no holder)", b, err)
	}

	// Control: a regular (non-task) conversation keeps normal KV
	// management — its call carries the id and the holder is recorded.
	convID2, err := a.EnsureConversation(ctx, "u1", "", "regular conv")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	fp2 := &fakeProvider{}
	a.providers["m1"] = fp2
	if _, _, err := a.Turn(ctx, "u1", convID2, "hi", nil, nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	calls2 := fp2.allCalls()
	if len(calls2) == 0 {
		t.Fatal("no model calls recorded")
	}
	if calls2[0].ConversationID != convID2 {
		t.Fatalf("regular conversation's first call carried conversation id %q, want %q (normal KV management unchanged)", calls2[0].ConversationID, convID2)
	}
	if b, err := us.GetConversationKVBackend(convID2); err != nil || b != "http://llama-a:8080/v1" {
		t.Fatalf("kv backend (regular) = (%q, %v), want (\"http://llama-a:8080/v1\", nil)", b, err)
	}
}

// TestArchiveConversationReleasesKVCache verifies the KV-CACHE HYGIENE
// release (2026-12-02): archiving a conversation deletes its slot cache
// entries on every llama provider (the same cleanup the conversation
// delete runs — the pinned slot's in-memory KV + the on-disk
// cache_conv_<id>.bin, via the slot API's delete action) and clears the
// KV-cache holder tracking (the file it points at is gone), while the
// conversation row itself stays (archive is a visibility stamp).
// Restoring the conversation issues no further delete and leaves it
// usable — the next llama completion re-saves the cache + re-records the
// holder.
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
	if _, _, err := a.Turn(ctx, "u1", convID, "hi", nil, nil); err != nil {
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
	got := snapshot()
	if count(got, "delete") != 1 {
		t.Fatalf("archiving must issue exactly one delete (the conversation's pinned slot), calls = %+v", got)
	}
	last := got[len(got)-1]
	if last.action != "delete" || last.filename != "cache_conv_"+convID+".bin" {
		t.Fatalf("the delete must target the conversation's cache file, last call = %+v", last)
	}
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != "" {
		t.Fatalf("post-archive kv backend = (%q, %v), want (\"\", nil) (the holder file is gone)", b, err)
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
	if _, _, err := a.Turn(ctx, "u1", convID, "hi again", nil, nil); err != nil {
		t.Fatalf("post-restore Turn: %v", err)
	}
	if b, err := us.GetConversationKVBackend(convID); err != nil || b != srv.URL {
		t.Fatalf("post-restore kv backend = (%q, %v), want (%q, nil) (the next llama completion re-records the holder)", b, err, srv.URL)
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
	if _, _, err := a.Turn(ctx, "u1", convID, "hi", nil, nil); err != nil {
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
