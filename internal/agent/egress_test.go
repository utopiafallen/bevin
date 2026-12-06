package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/vault"
)

// TestDeclaredHosts pins the declared scanner's boundary (the exec/pty
// lanes' rows): URLs and real hosts in, files/paths/versions/emails'
// local parts out. It is best-effort by contract (the trail LABELS its
// rows declared) — the test pins the cases that must not become noise,
// not perfection.
func TestDeclaredHosts(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`curl https://api.example.com/v1/users`, []string{"api.example.com"}},
		{`git clone https://github.com/utopiafallen/bevin.git`, []string{"github.com"}},
		{`wget http://192.168.1.5:8080/x`, []string{"192.168.1.5"}},
		{`curl api.github.com/repos/x`, []string{"api.github.com"}},
		{`scp file.txt user@host.example:/path`, []string{"host.example"}},
		{`echo a@b.com`, []string{"b.com"}},
		{`ping 8.8.8.8`, []string{"8.8.8.8"}},
		{`npm run dev -- --host=0.0.0.0`, []string{"0.0.0.0"}},
		{`curl https://sub.domain.co.uk/deep/path?q=1`, []string{"sub.domain.co.uk"}},
		// The non-hosts (no row for these):
		{`make build`, nil},
		{`python -m http.server`, nil},
		{`echo hi > notes.md`, nil},
		{`./scripts/deploy.sh`, nil},
		{`git push origin main`, nil},
		{`docker run -p 8080:80 nginx`, nil},
		{`C:\temp\test.com\file.txt`, nil},
		{`pip install requests==2.7.0`, nil},
	}
	for _, c := range cases {
		got := declaredHosts(c.in)
		if len(got) != len(c.want) {
			t.Errorf("declaredHosts(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("declaredHosts(%q) = %v, want %v", c.in, got, c.want)
				break
			}
		}
	}
}

// TestMailHostFor pins the mail lane's destination derivation (the
// recipient's domain — v1 has no observable relay layer).
func TestMailHostFor(t *testing.T) {
	cases := map[string]string{
		"a@example.org":       "example.org",
		"First Last <a@x.io>": "x.io",
		"  spaced@x.co  ":     "x.co",
		"plain":               "plain",
	}
	for in, want := range cases {
		if got := mailHostFor(in); got != want {
			t.Errorf("mailHostFor(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestExecEgressLanes drives exec through the real executor (fake
// backend + fake vault) and asserts the trail rows: the DECLARED host of
// the command text and the OBSERVED vault resolution — and the load-
// bearing invariant: NO row may contain the secret VALUE (the hooks run
// on the pre-substitution text).
func TestExecEgressLanes(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.SetContainerBackend(func() sandbox.Backend { return newFakeContainerBackend() })
	fv := newFakeVaultSvc()
	if err := fv.Save("u1", "GH_TOKEN", "test", []vault.Binding{{Kind: vault.KindBinary, Target: "curl"}}, "SUPERSECRET-VALUE"); err != nil {
		t.Fatal(err)
	}
	a.vaultSvc = fv
	ctx := context.WithValue(context.Background(), ctxConversationKey, "c1")
	args, _ := json.Marshal(map[string]any{"command": "curl https://api.example.com/v1/x --token @vault:GH_TOKEN"})
	out, err := a.execExec(ctx, "u1", args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "vault: substituted @vault:GH_TOKEN") {
		t.Fatalf("the exec result should carry the vault audit line, got: %s", out)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	evs, err := us.ListEgressEvents(time.Time{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var declared, vaultRow *store.EgressEvent
	for i := range evs {
		ev := &evs[i]
		switch {
		case ev.Lane == "exec" && ev.Kind == store.KindDeclared && ev.Host == "api.example.com":
			declared = ev
		case ev.Lane == "vault" && ev.Kind == store.KindObserved:
			vaultRow = ev
		}
		// The invariant: the secret value never reaches the trail.
		if strings.Contains(ev.Host, "SUPERSECRET-VALUE") || strings.Contains(ev.Detail, "SUPERSECRET-VALUE") {
			t.Fatalf("secret value leaked into the trail: %+v", ev)
		}
		if ev.ConvID != "c1" {
			t.Fatalf("row conv = %q, want c1: %+v", ev.ConvID, ev)
		}
	}
	if declared == nil {
		t.Fatalf("missing the exec declared row for api.example.com: %+v", evs)
	}
	if vaultRow == nil {
		t.Fatalf("missing the vault observed row: %+v", evs)
	}
	if vaultRow.Host != "curl" || !strings.Contains(vaultRow.Detail, "GH_TOKEN") {
		t.Fatalf("vault row = host %q detail %q — want host curl + the entry name", vaultRow.Host, vaultRow.Detail)
	}
	// The declared row's detail is the ORIGINAL command (references in
	// place, no value).
	if strings.Contains(declared.Detail, "SUPERSECRET-VALUE") || !strings.Contains(declared.Detail, "@vault:GH_TOKEN") {
		t.Fatalf("declared detail must be the pre-substitution command, got %q", declared.Detail)
	}
}

// TestRecordEgressConv pins the seam's store behavior: the row lands
// with its conversation, the detail cap applies, and a zero-CreatedAt
// stamp is the store's job (the row reads back with a time).
func TestRecordEgressConv(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// No user store exists yet: the first call opens it (the seam is
	// lazy, like every other per-user store use).
	a.recordEgressConv("u9", "c7", "web", store.KindObserved, "provider.example", strings.Repeat("x", 600))
	us, err := a.userStore("u9")
	if err != nil {
		t.Fatal(err)
	}
	evs, err := us.ListEgressEvents(time.Time{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("want 1 row, got %d", len(evs))
	}
	ev := evs[0]
	if ev.ConvID != "c7" || ev.Lane != "web" || ev.Kind != store.KindObserved || ev.Host != "provider.example" {
		t.Fatalf("row = %+v", ev)
	}
	if len(ev.Detail) > 503 { // 500-char cap + the 3-byte ellipsis
		t.Fatalf("detail not capped: %d bytes", len(ev.Detail))
	}
	if ev.CreatedAt.IsZero() {
		t.Fatal("created_at should be stamped by the store")
	}
}
