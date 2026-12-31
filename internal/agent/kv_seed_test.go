package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// seedServerStub stands in for a llama server's slot API + chat
// completions for the seed pass tests.
type seedServerStub struct {
	mu    sync.Mutex
	files map[string]bool
	acts  []string
	chats int
}

func (s *seedServerStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		filename, _ := body["filename"].(string)
		action := r.URL.Query().Get("action")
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
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func TestSeedManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seed-manifests", "k.json")
	if err := saveSeedManifest(path, &seedManifest{Version: 1, BaseURL: "http://x", ModelID: "m", Seeds: []seedManifestEntry{{Hash: "abc", Filename: "cache_seed_abc.bin"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := loadSeedManifest(path)
	if err != nil || len(got.Seeds) != 1 || got.Seeds[0].Hash != "abc" {
		t.Fatalf("load: %+v err=%v", got, err)
	}
	missing, err := loadSeedManifest(filepath.Join(dir, "nope.json"))
	if err != nil || missing == nil || len(missing.Seeds) != 0 {
		t.Fatalf("missing manifest: %+v err=%v", missing, err)
	}
}

func TestDesiredSeedsDedupeByRenderedPrompt(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	approveAgentFacets(t, us, "work")
	if _, err := a.CreatePersona("u1", "Work", []string{"work"}, false, "formal", "ask first"); err != nil {
		t.Fatal(err)
	}
	specs, err := a.desiredSeeds()
	if err != nil {
		t.Fatal(err)
	}
	// Core and restricted render identically with an empty profile
	// (both are bare Base), so they dedupe to one prompt; the Work
	// persona adds a style/autonomy section. Two tool sets each.
	if len(specs) != 4 {
		t.Fatalf("desiredSeeds=%d, want 4 (2 prompts × 2 tool sets)", len(specs))
	}
	prompts := map[string]bool{}
	for _, s := range specs {
		prompts[s.Prompt] = true
	}
	if len(prompts) != 2 {
		t.Fatalf("distinct prompts=%d, want 2", len(prompts))
	}
}

func TestSeedPassSkipsUnhealthyBackend(t *testing.T) {
	stub := &seedServerStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "llama", BaseURL: srv.URL, ModelID: "m1", DisplayName: "M", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()
	if _, err := a.userStore("u1"); err != nil {
		t.Fatal(err)
	}
	a.setHealthState("m1", &modelHealth{checked: true, healthy: false, lastErr: "endpoint down"})

	// Launch gate: no pass is started for a known-down backend.
	// (New's startup pass may still be in flight; the gate must not
	// replace it with a new one.)
	a.seedMu.Lock()
	before := a.seedCancels["m1"]
	a.seedMu.Unlock()
	a.startSeedPass("m1")
	a.seedMu.Lock()
	after := a.seedCancels["m1"]
	a.seedMu.Unlock()
	if after != before {
		t.Fatal("seed pass started for an unhealthy backend")
	}

	// Run gate: a job that runs while the backend is down makes no
	// calls. (Snapshot first: New's startup pass may already have run
	// while health was still unknown.)
	stub.mu.Lock()
	beforeActs, beforeChats := len(stub.acts), stub.chats
	stub.mu.Unlock()
	a.runSeedPool(context.Background(), "m1")
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.acts) != beforeActs || stub.chats != beforeChats {
		t.Fatalf("unhealthy backend called by runSeedPool: acts %d->%d chats %d->%d", beforeActs, len(stub.acts), beforeChats, stub.chats)
	}
}

func TestSeedPassBuildsManifestAndDeletesOrphans(t *testing.T) {
	stub := &seedServerStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "llama", BaseURL: srv.URL, ModelID: "m1", DisplayName: "M", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()
	if _, err := a.userStore("u1"); err != nil {
		t.Fatal(err)
	}
	// Plant an orphan manifest entry the pass must delete.
	manPath := a.seedManifestPath(srv.URL, "m1")
	if err := saveSeedManifest(manPath, &seedManifest{Version: 1, BaseURL: srv.URL, ModelID: "m1", Seeds: []seedManifestEntry{{Hash: "deadbeef", Filename: "cache_seed_deadbeef.bin"}}}); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	stub.files = map[string]bool{"cache_seed_deadbeef.bin": true}
	stub.mu.Unlock()

	a.runSeedPool(context.Background(), "m1")

	man, err := loadSeedManifest(manPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(man.Seeds) == 0 {
		t.Fatal("manifest empty after pass")
	}
	for _, s := range man.Seeds {
		if s.Hash == "deadbeef" {
			t.Fatal("orphan seed still in manifest")
		}
		if !stub.files[s.Filename] {
			t.Fatalf("manifest seed %s not on server", s.Filename)
		}
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	found := false
	for _, a := range stub.acts {
		if a == "delete:cache_seed_deadbeef.bin" {
			found = true
		}
	}
	if !found {
		t.Fatalf("orphan delete not issued: %v", stub.acts)
	}
}
