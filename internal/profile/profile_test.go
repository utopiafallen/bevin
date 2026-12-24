package profile

import (
	"strings"
	"testing"
)

// TestGeneralIsTheDefault pins the default profile's identity + the values
// the agent's request builder relies on. "general" is the behavior-neutral
// formalization of what the harness does today, so these values ARE the
// current behavior — a change here is a behavior change and needs a
// conscious decision (not an accidental edit).
func TestGeneralIsTheDefault(t *testing.T) {
	g := Default()
	if g.Name != General {
		t.Fatalf("name = %q, want %q", g.Name, General)
	}
	if g.CharsPerToken != 4 {
		t.Fatalf("CharsPerToken = %d, want 4 (chars/4, the rule of thumb it formalizes)", g.CharsPerToken)
	}
	if g.KeepLastMessages != 5 {
		t.Fatalf("KeepLastMessages = %d, want 5 (the verbatim tail the request builder relies on)", g.KeepLastMessages)
	}
	if !g.ReasoningInTranscript {
		t.Fatal("ReasoningInTranscript = false, want true (the send-all-reasoning-back default)")
	}
	if !strings.Contains(g.SummaryFraming("S"), "summary") {
		t.Fatalf("SummaryFraming = %q, want it to frame the summary text", g.SummaryFraming("S"))
	}
	if !strings.Contains(g.SummaryFraming("S"), "S") {
		t.Fatalf("SummaryFraming must keep the summary text intact")
	}
	// It is THE default.
	if Default().Name != General {
		t.Fatalf("Default = %q, want %q", Default().Name, General)
	}
}

// TestRegistry pins the registry's basics: general is registered, lookup
// finds it, and the listing is stable + complete (the UI renders from it).
func TestRegistry(t *testing.T) {
	g, err := Get(General)
	if err != nil {
		t.Fatalf("Get(%q): %v", General, err)
	}
	if g.Name != General {
		t.Fatalf("lookup returned %q", g.Name)
	}
	// Lookup tolerates surrounding whitespace (a config value with a stray
	// space must not read as an unknown profile).
	g2, err := Get("  " + General + "  ")
	if err != nil {
		t.Fatalf("Get with whitespace: %v", err)
	}
	if g2.Name != General {
		t.Fatalf("whitespace lookup returned %q", g2.Name)
	}
	// The listing is non-empty and contains the default first (the UI's
	// select renders general at the top).
	list := List()
	if len(list) == 0 {
		t.Fatal("List() is empty")
	}
	if list[0].Name != General {
		t.Fatalf("List()[0] = %q, want %q first", list[0].Name, General)
	}
	for _, p := range list {
		if p.Name == "" || p.Description == "" {
			t.Fatalf("profile %q: name/description must be set for the UI", p.Name)
		}
	}
}

// TestUnknownProfileFailsLoudly is the "fail loudly" contract: an unknown
// name (a typo in server.toml, a profile a newer build dropped) is an error,
// never a silent fall-back — a silently changed harness behavior is worse
// than a startup failure.
func TestUnknownProfileFailsLoudly(t *testing.T) {
	_, err := Get("definitely-not-a-profile")
	if err == nil {
		t.Fatal("Get(unknown) = no error, want a loud one")
	}
	if !strings.Contains(err.Error(), "definitely-not-a-profile") {
		t.Fatalf("error = %q, want it to name the unknown profile", err)
	}
	// A blank name is NOT an unknown name (it self-heals to the default at
	// the config layer) — Get treats it as unknown, but the config layer is
	// what self-heals; here we only pin that Get itself is strict.
	if _, err := Get(""); err == nil {
		t.Fatal("Get(\"\") = no error (strict lookup must not invent a profile)")
	}
}

// TestQwen38Profile pins the first model-specific profile: general's harness
// behavior + the reasoning-effort levels (the per-conversation control's
// option list). The harness values must stay equal to general's — qwen3.8 is
// a control addition, not a behavior change.
func TestQwen38Profile(t *testing.T) {
	p, err := Get("qwen3.8")
	if err != nil {
		t.Fatalf("Get(qwen3.8): %v", err)
	}
	g := Default()
	if p.ReasoningInTranscript != g.ReasoningInTranscript ||
		p.KeepLastMessages != g.KeepLastMessages ||
		p.CompactionTriggerFraction != g.CompactionTriggerFraction ||
		p.CharsPerToken != g.CharsPerToken {
		t.Fatalf("qwen3.8 deviates from general's harness behavior: %+v", p)
	}
	want := []string{"low", "medium", "xhigh"}
	if len(p.ReasoningEfforts) != len(want) {
		t.Fatalf("ReasoningEfforts = %v, want %v", p.ReasoningEfforts, want)
	}
	for i := range want {
		if p.ReasoningEfforts[i] != want[i] {
			t.Fatalf("ReasoningEfforts = %v, want %v", p.ReasoningEfforts, want)
		}
	}
}

// TestMistral5NanoAndGlimmer15Profiles pins the two model-specific effort
// sets from the models' published cards. Like qwen3.8, both add only the
// reasoning-effort control; their context and transcript behavior stays
// identical to general.
func TestMistral5NanoAndGlimmer15Profiles(t *testing.T) {
	g := Default()
	tests := []struct {
		name    string
		efforts []string
	}{
		{name: "mistral-5-nano", efforts: []string{"low", "high", "max"}},
		{name: "glimmer-1.5", efforts: []string{"low", "medium", "high", "xhigh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Get(tt.name)
			if err != nil {
				t.Fatalf("Get(%q): %v", tt.name, err)
			}
			if p.ReasoningInTranscript != g.ReasoningInTranscript ||
				p.KeepLastMessages != g.KeepLastMessages ||
				p.CompactionTriggerFraction != g.CompactionTriggerFraction ||
				p.CharsPerToken != g.CharsPerToken {
				t.Fatalf("%s deviates from general's harness behavior: %+v", tt.name, p)
			}
			if len(p.ReasoningEfforts) != len(tt.efforts) {
				t.Fatalf("ReasoningEfforts = %v, want %v", p.ReasoningEfforts, tt.efforts)
			}
			for i := range tt.efforts {
				if p.ReasoningEfforts[i] != tt.efforts[i] {
					t.Fatalf("ReasoningEfforts = %v, want %v", p.ReasoningEfforts, tt.efforts)
				}
				if got := p.ReasoningEffortFor(tt.efforts[i]); got != tt.efforts[i] {
					t.Fatalf("ReasoningEffortFor(%q) = %q, want it back", tt.efforts[i], got)
				}
			}
		})
	}

	// Effort names are profile-specific: a stale choice from another model
	// must resolve to the provider default, never leak onto the wire.
	m, err := Get("mistral-5-nano")
	if err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"medium", "xhigh"} {
		if got := m.ReasoningEffortFor(stale); got != "" {
			t.Fatalf("mistral-5-nano ReasoningEffortFor(%q) = %q, want empty", stale, got)
		}
	}
	gl, err := Get("glimmer-1.5")
	if err != nil {
		t.Fatal(err)
	}
	if got := gl.ReasoningEffortFor("max"); got != "" {
		t.Fatalf("glimmer-1.5 ReasoningEffortFor(max) = %q, want empty", got)
	}

	// ContinuationRetries: only mistral-5-nano opts in (one probe per
	// turn); every other profile takes a text-only reply as final.
	if m.ContinuationRetries != 1 {
		t.Fatalf("mistral-5-nano ContinuationRetries = %d, want 1", m.ContinuationRetries)
	}
	if gl.ContinuationRetries != 0 {
		t.Fatalf("glimmer-1.5 ContinuationRetries = %d, want 0", gl.ContinuationRetries)
	}
	if got := Default().ContinuationRetries; got != 0 {
		t.Fatalf("general ContinuationRetries = %d, want 0", got)
	}
	// RequireCompletionDeclaration: only mistral-5-nano gates finals on
	// a trusted 100% progress declaration.
	if !m.RequireCompletionDeclaration {
		t.Fatal("mistral-5-nano RequireCompletionDeclaration = false, want true")
	}
	if gl.RequireCompletionDeclaration {
		t.Fatal("glimmer-1.5 RequireCompletionDeclaration = true, want false")
	}
	if Default().RequireCompletionDeclaration {
		t.Fatal("general RequireCompletionDeclaration = true, want false")
	}
}

// TestReasoningEffortFor pins the request builder's gate: a conversation's
// stored choice is sent only when the profile supports it. Everything else —
// a profile with no efforts, an empty choice, a level the profile doesn't
// know (stale after a profile reassignment) — resolves to "" (nothing on the
// wire; the provider's own default applies). Surrounding whitespace is
// tolerated.
func TestReasoningEffortFor(t *testing.T) {
	// general: no effort support at all — always "".
	if got := Default().ReasoningEffortFor("low"); got != "" {
		t.Fatalf("general ReasoningEffortFor(low) = %q, want \"\"", got)
	}
	q, err := Get("qwen3.8")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"low", "medium", "xhigh"} {
		if got := q.ReasoningEffortFor(e); got != e {
			t.Fatalf("qwen3.8 ReasoningEffortFor(%q) = %q, want it back", e, got)
		}
	}
	if got := q.ReasoningEffortFor("  low  "); got != "low" {
		t.Fatalf("qwen3.8 ReasoningEffortFor(whitespace) = %q, want \"low\" (trimmed)", got)
	}
	if got := q.ReasoningEffortFor("high"); got != "" {
		t.Fatalf("qwen3.8 ReasoningEffortFor(high) = %q, want \"\" (not a supported level)", got)
	}
	if got := q.ReasoningEffortFor(""); got != "" {
		t.Fatalf("qwen3.8 ReasoningEffortFor(\"\") = %q, want \"\" (nothing stored)", got)
	}
}

// TestMaxOutputTokensFor pins the output-cap lookup: no registry entry sets
// overrides yet, so every profile resolves to 0 (the request builder then
// applies DefaultMaxOutputTokens). The override path itself is exercised on
// a synthetic profile: a supported effort with an override returns it, an
// unsupported/stale effort or a non-positive override resolves to 0.
func TestMaxOutputTokensFor(t *testing.T) {
	if DefaultMaxOutputTokens != 32768 {
		t.Fatalf("DefaultMaxOutputTokens = %d, want 32768", DefaultMaxOutputTokens)
	}
	for _, name := range Names() {
		p, err := Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.MaxOutputTokens) != 0 {
			t.Fatalf("%s: MaxOutputTokens = %v, want none set (no overrides yet)", name, p.MaxOutputTokens)
		}
		for _, e := range p.ReasoningEfforts {
			if got := p.MaxOutputTokensFor(e); got != 0 {
				t.Fatalf("%s MaxOutputTokensFor(%q) = %d, want 0 (no override)", name, e, got)
			}
		}
		if got := p.MaxOutputTokensFor(""); got != 0 {
			t.Fatalf("%s MaxOutputTokensFor(\"\") = %d, want 0", name, got)
		}
	}
	p := Profile{
		ReasoningEfforts: []string{"low", "high"},
		MaxOutputTokens:  map[string]int{"low": 4096, "high": 0},
	}
	if got := p.MaxOutputTokensFor("low"); got != 4096 {
		t.Fatalf("override low = %d, want 4096", got)
	}
	if got := p.MaxOutputTokensFor("  low  "); got != 4096 {
		t.Fatalf("override low (whitespace) = %d, want 4096 (trimmed)", got)
	}
	if got := p.MaxOutputTokensFor("high"); got != 0 {
		t.Fatalf("non-positive override high = %d, want 0 (treated as unset)", got)
	}
	if got := p.MaxOutputTokensFor("xhigh"); got != 0 {
		t.Fatalf("unsupported effort = %d, want 0", got)
	}
	if got := p.MaxOutputTokensFor(""); got != 0 {
		t.Fatalf("empty effort = %d, want 0", got)
	}
}
