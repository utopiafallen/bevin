package agent

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestIsSidecarDown is the classifier behind the vector-index boot-race
// fix: a connection-class failure (the embedder / Qdrant sidecar not yet
// up at boot) is retried, while a real index failure (a bad model response,
// a dimension mismatch) is surfaced immediately and NOT retried.
func TestIsSidecarDown(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dial refused (net.OpError)", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"dial timeout (net.OpError)", &net.OpError{Op: "dial", Err: errors.New("i/o timeout")}, true},
		{"windows connectex", errors.New(`Post "http://127.0.0.1:8081/v1/embeddings": dial tcp 127.0.0.1:8081: connectex: No connection could be made because the target machine actively refused it.`), true},
		{"connection refused (string form)", errors.New(`openai: Post http://x: dial tcp: connection refused`), true},
		{"real index failure: dimension mismatch", errors.New(`qdrant: vector size 384 does not match collection size 1536`), false},
		{"model 404", errors.New(`openai: 404 Not Found: unknown model`), false},
		{"context deadline (not the sidecar)", errors.New(`context deadline exceeded`), false},
		{"qdrant 500", errors.New(`qdrant: 500 Internal Server Error: boom`), false},
	}
	for _, c := range cases {
		if got := isSidecarDown(c.err); got != c.want {
			t.Errorf("%s: isSidecarDown = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestSyncBuiltinsAdminExcluded is the regression for the admin curation
// jobs (live 2026-12-02): the code-defined built-ins were upserted into
// EVERY user store, including the admin's — the admin "does not participate
// as a regular user", yet its boot curation fired at startup and fought the
// user's turn for the model slot (and, before the environment gate,
// auto-created the admin container). The sync is now role-aware: a non-admin
// gets the built-ins, and an admin does not — any pre-existing rows are
// DELETED (the upgrade path; a restart cannot re-arm them).
func TestSyncBuiltinsAdminExcluded(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	// A non-admin handle: first open upserts the built-ins.
	a.SetUserRoleLookup(func(string) string { return "user" })
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = us.GetCronJob(curationCronJobID)
	if err != nil {
		t.Fatalf("memory-curation missing for a non-admin: %v", err)
	}
	_, err = us.GetCronJob(skillCurationCronJobID)
	if err != nil {
		t.Fatalf("skill-curation missing for a non-admin: %v", err)
	}

	// The same handle is now the admin: a re-sync DELETES the built-ins
	// (the upgrade path from before the exclusion).
	a.SetUserRoleLookup(func(string) string { return "admin" })
	a.crons.syncBuiltinsFor("u1", us)
	if _, err := us.GetCronJob(curationCronJobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("memory-curation still present for an admin (err = %v), want it deleted", err)
	}
	if _, err := us.GetCronJob(skillCurationCronJobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("skill-curation still present for an admin (err = %v), want it deleted", err)
	}
}

// TestSyncBuiltinsFirstOpenAdmin: a handle that is the admin from the START
// never gets the built-ins (the boot / first-open sync sees the role, since
// the server now passes it into New — the boot catch-up tick cannot fire a
// curation task for the admin).
func TestSyncBuiltinsFirstOpenAdmin(t *testing.T) {
	// Build the agent the way the server does, with the role lookup wired
	// at construction (WithRoleLookup) — so the boot + first-open sync see
	// it. The production path for a brand-new admin user.
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "openai", BaseURL: "http://u", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a2, err := New(cfg, t.TempDir(), WithRoleLookup(func(string) string { return "admin" }))
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	us, err := a2.userStore("admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.GetCronJob(curationCronJobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("admin's first-open store has memory-curation (err = %v), want none", err)
	}
	if _, err := us.GetCronJob(skillCurationCronJobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("admin's first-open store has skill-curation (err = %v), want none", err)
	}
}

var _ = strings.Contains
