package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// seedStub is a minimal llama-server stand-in for the slot API and
// chat completions: slot files live in a set, restore succeeds only
// for files present, and every action is recorded.
type seedStub struct {
	mu     sync.Mutex
	files  map[string]bool
	acts   []string
	chats  int
	ratios map[string]float64 // filename-independent cache-hit ratio
}

func (s *seedStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files == nil {
		s.files = map[string]bool{}
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.HasPrefix(r.URL.Path, "/slots") && r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`[{"id":0}]`))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/slots/") {
		action := r.URL.Query().Get("action")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		filename, _ := body["filename"].(string)
		s.acts = append(s.acts, action+":"+filename)
		switch action {
		case "cache-hit":
			_, _ = w.Write([]byte(`{"ratio":0}`))
		case "restore":
			if s.files[filename] {
				_, _ = w.Write([]byte(`{}`))
			} else {
				w.WriteHeader(http.StatusBadRequest)
			}
		case "save":
			s.files[filename] = true
			_, _ = w.Write([]byte(`{}`))
		case "delete":
			delete(s.files, filename)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/chat/completions") {
		s.chats++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func seedTestTools() []Tool {
	return []Tool{{Name: "get_time", Description: "Get time", Parameters: map[string]any{"type": "object"}}}
}

func TestSeedCacheBuildsThenProbes(t *testing.T) {
	stub := &seedStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	ll := NewLlama(srv.URL, "")

	hash, built, err := ll.SeedCache(context.Background(), "m1", "You are Bevin.", seedTestTools())
	if err != nil || !built {
		t.Fatalf("first SeedCache: built=%v err=%v", built, err)
	}
	if !stub.files[seedFile(hash)] {
		t.Fatalf("seed file %s not saved", seedFile(hash))
	}
	if stub.chats != 1 {
		t.Fatalf("chats=%d, want 1 build generation", stub.chats)
	}
	hash2, built2, err := ll.SeedCache(context.Background(), "m1", "You are Bevin.", seedTestTools())
	if err != nil || built2 || hash2 != hash {
		t.Fatalf("second SeedCache: hash=%s built=%v err=%v, want probe hit on %s", hash2, built2, err, hash)
	}
	if stub.chats != 1 {
		t.Fatalf("chats=%d after probe, want still 1", stub.chats)
	}
}

func TestSeedHashDistinguishesToolsAndPrompt(t *testing.T) {
	om, _ := encodeOAIMessage(Message{Role: RoleSystem, Parts: []ContentPart{{Text: "sys"}}}, true)
	a := seedHash("m1", om, encodeOAITools(seedTestTools()))
	b := seedHash("m1", om, nil)
	if a == b {
		t.Fatal("seed hash ignores tools")
	}
	om2, _ := encodeOAIMessage(Message{Role: RoleSystem, Parts: []ContentPart{{Text: "other"}}}, true)
	if seedHash("m1", om2, encodeOAITools(seedTestTools())) == a {
		t.Fatal("seed hash ignores prompt")
	}
}

func TestPrepareSlotCacheRestoresSeedForNewConversation(t *testing.T) {
	stub := &seedStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	ll := NewLlama(srv.URL, "")
	// Pre-build the seed for this request's prefix, as the pass would.
	if _, _, err := ll.SeedCache(context.Background(), "m1", "You are Bevin.", seedTestTools()); err != nil {
		t.Fatalf("SeedCache: %v", err)
	}
	stub.mu.Lock()
	stub.acts = nil
	stub.mu.Unlock()

	res, err := ll.Chat(context.Background(), "m1", ChatRequest{
		System:         []ContentPart{{Text: "You are Bevin."}},
		Messages:       []Message{{Role: RoleUser, Text: "hi"}},
		Tools:          seedTestTools(),
		ConversationID: "new-conv",
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Text != "ok" {
		t.Fatalf("res.Text=%q, want ok", res.Text)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if !contains(stub.acts, "restore:cache_conv_new-conv.bin") {
		t.Fatalf("conv restore not attempted: %v", stub.acts)
	}
	foundSeed := false
	for _, a := range stub.acts {
		if strings.HasPrefix(a, "restore:cache_seed_") {
			foundSeed = true
		}
	}
	if !foundSeed {
		t.Fatalf("seed restore not attempted after conv miss: %v", stub.acts)
	}
}
