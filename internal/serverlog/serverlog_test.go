package serverlog

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenWritesTimestampedFileAndRestores(t *testing.T) {
	dir := t.TempDir()
	h, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	if filepath.Base(h.Path) == "" || !strings.HasPrefix(filepath.Base(h.Path), "bevin-") || !strings.HasSuffix(h.Path, ".log") {
		t.Fatalf("log path %q is not a timestamped bevin-*.log", h.Path)
	}
	if filepath.Dir(h.Path) != filepath.Join(dir, "logs") {
		t.Fatalf("log dir = %q, want %q", filepath.Dir(h.Path), filepath.Join(dir, "logs"))
	}
	log.Print("marker-line-for-test")
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(h.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "marker-line-for-test") {
		t.Fatalf("log file does not contain the marker:\n%s", data)
	}
	if Current() != nil {
		t.Fatal("Current() still set after Close")
	}
}

func TestOpenPrunesToRetention(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < retentionCount+3; i++ {
		name := fmt.Sprintf("bevin-20260101-0000%02dZ.log", i)
		if err := os.WriteFile(filepath.Join(logs, name), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	names, err := logFileNames(logs)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != retentionCount {
		t.Fatalf("%d files retained, want %d: %v", len(names), retentionCount, names)
	}
	// The oldest seeded files are gone; the new file is present.
	if _, err := os.Stat(filepath.Join(logs, "bevin-20260101-000000Z.log")); !os.IsNotExist(err) {
		t.Fatal("oldest file survived the prune")
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatal("the new startup file was pruned")
	}
}

func TestTailLastLinesAndCategories(t *testing.T) {
	dir := t.TempDir()
	h, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	Perf("turn.done", "handle", "u1", "conv", "c1", "total_ms", 42, "status", "ok")
	log.Print("bevin: turn c1 queue-migrated a → b (queued 1s, routed false)")
	log.Print("health: model m1 is down: boom")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	// Re-open is not needed: Tail reads the directory registered by the
	// (now closed) handle — logsDir stays set; Current is nil but the
	// files remain readable by name.
	lines, err := Tail(filepath.Base(h.Path), 3)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("%d lines, want 3: %+v", len(lines), lines)
	}
	if lines[0].Category != "perf" || !strings.Contains(lines[0].Text, "event=turn.done") {
		t.Fatalf("line 0 = %+v, want a perf turn.done line", lines[0])
	}
	if lines[1].Category != "turn" {
		t.Fatalf("line 1 category = %q, want turn", lines[1].Category)
	}
	if lines[2].Category != "health" {
		t.Fatalf("line 2 category = %q, want health", lines[2].Category)
	}
	if lines[0].TS.IsZero() {
		t.Fatal("perf line timestamp was not parsed")
	}
}

func TestTailRejectsTraversalAndForeignNames(t *testing.T) {
	dir := t.TempDir()
	h, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	for _, name := range []string{"../server.db", "logs/bevin-20260101-000000Z.log", "server.db", "", "bevin-x.txt"} {
		if _, err := Tail(name, 10); err == nil {
			t.Fatalf("Tail(%q) succeeded, want an error", name)
		}
	}
}

func TestPerfRendering(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(old); log.SetFlags(oldFlags) }()
	Perf("model.call", "handle", "u1", "iter", 0, "first_delta_ms", 123, "note", "a b=c", "ok", true)
	got := strings.TrimSpace(buf.String())
	want := `perf event=model.call handle=u1 iter=0 first_delta_ms=123 note="a b=c" ok=true`
	if got != want {
		t.Fatalf("Perf line:\n got %q\nwant %q", got, want)
	}
	// Odd field count drops the line rather than emitting a half schema.
	buf.Reset()
	Perf("broken", "only-key")
	if buf.Len() != 0 {
		t.Fatalf("odd-kv Perf emitted %q, want nothing", buf.String())
	}
}

func TestCategoryForLine(t *testing.T) {
	cases := map[string]string{
		"perf event=turn.done total_ms=1":       "perf",
		"bevin: turn abc queue-migrated x → y":  "turn",
		"health: model m is back (probe ok)":    "health",
		"health: model m is down: boom":         "health",
		"health: model m is down: probe error":  "error",
		"login: bob (1.2.3.4)":                  "auth",
		"bevin: admin: created internal user x": "admin",
		"node: paired \"n\" for u":              "node",
		"compact after turn: failed: boom":      "error",
		"compact after turn: boom":              "compact",
		"bevin: seed pass (m): done":            "seed",
		"bevin: listening on 0.0.0.0:8080":      "server",
		"random other line":                     "other",
	}
	for line, want := range cases {
		if got := CategoryForLine(line); got != want {
			t.Errorf("CategoryForLine(%q) = %q, want %q", line, got, want)
		}
	}
}
