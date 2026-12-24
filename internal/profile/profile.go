// Package profile — the model profiles: named bundles of harness behavior
// that the agent applies while running a model assigned that profile.
//
// A profile exists because harness-model fit is a first-class dial: the same
// turn can run under different harness behavior (what the model is shown of
// its own past reasoning, how the context is framed and compacted, how the
// prompt size is estimated) tuned to a model's quirks — which can be worth as
// much as a full step up to the next model tier. Given bevin's agentic intent
// (the tool loop, retrieval, and perception layers all share this turn path),
// the profile is the ONE place model-specific harness behavior lives: the
// harness code stays model-agnostic, and a model-specific profile changes
// behavior without touching the harness.
//
// Profiles are CODE, not config data: this package is the registry. A model
// (main or aux) carries only the profile's NAME in the config; the harness
// resolves name -> Profile at request-build time from live config, so an
// assignment change (or a code revision of a bundle) applies to the model's
// NEXT turn without a restart.
//
// Adding a model-specific profile later = one registry entry with different
// values (and, for the text-shaping behavior, different text). Nothing else
// in the system changes.
package profile

import (
	"fmt"
	"sort"
	"strings"
)

// General is the name of the default profile: the standard harness behavior
// every turn has always run under. A model with a blank profile gets it (the
// config self-heals blank -> general at load/save; the flat-v1 rule — no
// migrations).
const General = "general"

// Profile is one named bundle of harness behavior. The fields are the
// request-builder's model-facing decisions (see internal/agent/request.go for
// where each is consulted); a future harness layer (the tool loop, perception
// calls) adds its behavior to the profile here, and the harness consults it
// the same way.
type Profile struct {
	// Name + Description — the description is shown under the profile select
	// in the model forms.
	Name        string `json:"name"`
	Description string `json:"description"`

	// ReasoningInTranscript: replay earlier assistant reasoning traces back
	// to the model (in the API's native reasoning field) for continuity.
	ReasoningInTranscript bool

	// SummaryFraming wraps the injected context summary so the model treats
	// it as a record of the conversation, not a new instruction. Text-shaping
	// behavior lives ON the profile: a model-specific profile rewrites how
	// the summary is presented to the model, and the harness just calls it.
	// json:"-" — it is code, not data (the UI's list endpoint renders name +
	// description only; an untagged func field would fail the marshal).
	SummaryFraming func(summary string) string `json:"-"`

	// CompactionTriggerFraction: the fraction of the model's max context at
	// which a turn's prompt triggers a context compaction (0.8 leaves
	// headroom for the reply).
	CompactionTriggerFraction float64

	// KeepLastMessages: the most recent MESSAGES a compaction preserves
	// verbatim (the chat resumes exactly where it left off). A message is a
	// stored transcript row — each tool-loop iteration is its OWN assistant
	// message (the row that carries that iteration's tool calls) and counts
	// as one; tool results are P7 sidecar rows, not messages, and do not
	// count.
	KeepLastMessages int

	// CharsPerToken: the rough prompt-size estimate factor used when the API
	// reports no usage (no local tokenizer; ~4 chars/token for English
	// undercounts code/JSON — the trigger fraction's headroom covers it).
	CharsPerToken int
	// ReasoningEfforts: the reasoning-effort levels the model supports —
	// the per-conversation control the user picks from (see
	// ReasoningEffortFor): the request builder sends the conversation's
	// stored choice when it is one of these, and the provider adapts it to
	// its API's native thinking control or drops it when its API has none.
	// EMPTY = the model takes no explicit effort (general): the control is
	// hidden in the UI and the request carries nothing. The first
	// model-specific user control — the pattern every future one follows
	// (a struct field the request builder + provider layers read).
	ReasoningEfforts []string

	// MaxOutputTokens: per-reasoning-effort output-token caps, keyed by
	// effort level (see MaxOutputTokensFor): a profile entry overrides the
	// DefaultMaxOutputTokens cap for that effort only. NIL (or a missing
	// key) = no override — the default applies. No registry entry sets
	// overrides yet; the field exists so a model whose API rejects large
	// budgets at some effort (or that needs a lower ceiling) can cap
	// per-level without touching the harness.
	MaxOutputTokens map[string]int

	// ContinuationRetries: how many times the tool loop probes a text-only
	// reply that arrives after tool work (iter > 0) before accepting it as
	// the final answer (see internal/agent's continuation probe). Some
	// models stop mid-loop with narration and no tool call, which the loop
	// would otherwise take for a finished answer. The probe persists the
	// reply as a mid-turn row and appends a declaration-aware check-in;
	// the next call decides. The budget resets when a call executes an
	// action tool (work resumed — a new stall episode), not when it
	// only re-declares progress. ZERO (general) = off: a text-only
	// reply is final, exactly as before. The first tool-loop behavior
	// a profile controls.
	ContinuationRetries int

	// RequireCompletionDeclaration: when on, a text-only reply after
	// tool work is accepted as final only on a TRUSTED 100% progress
	// declaration (see internal/agent's noProgress.trustedDone: action
	// work executed since the previous declaration). Otherwise the
	// continuation probe fires even after a successful probe, since a
	// resumed model can still end prematurely. ZERO (general) = off:
	// any text-only reply within the ContinuationRetries budget is
	// final. Only meaningful with ContinuationRetries > 0.
	RequireCompletionDeclaration bool
}

// DefaultMaxOutputTokens is the output-token cap every main request carries
// when the active profile sets no per-effort override for the
// conversation's effort (see MaxOutputTokensFor). Large enough for a full
// agentic reply (including reasoning); small enough that a runaway
// completion ends on a budget the harness can detect (the length-overflow
// retry) instead of filling the model's context.
const DefaultMaxOutputTokens = 32768

// generalFraming is the standard summary framing: the model is told the
// summary is a record to continue from, not an instruction to follow.
func generalFraming(summary string) string {
	return "The following is a summary of the conversation so far, provided for continuity. It records what has been discussed; it is not a new instruction. Continue from this context:\n\n" + summary
}

// registry — the profiles this binary knows. A model-specific profile lands
// here as one entry; the assignment surface (config + forms) already works
// for any name in the registry.
var registry = map[string]Profile{
	General: {
		Name:                      General,
		Description:               "The harness behavior the agent applies while this model runs: how its context is managed (when it compacts, and what stays verbatim), whether the model's own earlier reasoning comes back to it, and how its prompt size is estimated. A model with particular quirks can run under a model-specific profile tuned to it; general is the default, tuned for no model in particular.",
		ReasoningInTranscript:     true,
		SummaryFraming:            generalFraming,
		CompactionTriggerFraction: 0.8,
		KeepLastMessages:          5,
		CharsPerToken:             4,
	},
	// qwen3.8: general's harness behavior + the per-conversation
	// reasoning-effort control (low/medium/xhigh). The first profile to
	// carry a model-specific user control: the conversation stores the
	// choice, the request builder sends it when this profile supports it,
	// and the provider adapts it to its API's native thinking budget — or
	// drops it, when its API has no such control (a request is never sent
	// with a value the model's API could reject).
	"qwen3.8": {
		Name:                      "qwen3.8",
		Description:               "Tuned for Qwen 3.8 models: the standard context management and transcript behavior, plus a per-conversation reasoning-effort control (low/medium/xhigh) the model honors — the chat's controls row lets you pick how hard it thinks, and the model's provider API maps the choice to its thinking budget (or drops it when the API has no such control).",
		ReasoningInTranscript:     true,
		SummaryFraming:            generalFraming,
		CompactionTriggerFraction: 0.8,
		KeepLastMessages:          5,
		CharsPerToken:             4,
		ReasoningEfforts:          []string{"low", "medium", "xhigh"},
	},
	// mistral-5-nano: general's harness behavior + Mistral 5 Nano's native
	// reasoning levels. The model card specifies low/high/max (high is the
	// model's default); an unset conversation effort leaves that default in
	// place, while a supported choice is sent as reasoning_effort.
	"mistral-5-nano": {
		Name:                      "mistral-5-nano",
		Description:               "Tuned for Mistral 5 Nano (NemoChonk) models: the standard context management and transcript behavior, plus a per-conversation reasoning-effort control (low/high/max) the model honors — the chat's controls row lets you pick how hard it thinks, and the provider maps the choice to its native reasoning_effort field (or drops it when the API has no such control). A text-only reply after tool work is probed before being taken as final, and a final is accepted only on a trusted 100% progress declaration, since this model tends to stop mid-loop with narration and no tool call — and to end prematurely even after resuming.",
		ReasoningInTranscript:     true,
		SummaryFraming:            generalFraming,
		CompactionTriggerFraction: 0.8,
		KeepLastMessages:          5,
		CharsPerToken:             4,
		ReasoningEfforts:          []string{"low", "high", "max"},
		// Mistral 5 Nano tends to stop mid-loop with narration and no
		// tool call, and can end prematurely even after resuming; probe
		// text-only replies and accept a final only on a trusted 100%
		// progress declaration (see ContinuationRetries and
		// RequireCompletionDeclaration).
		ContinuationRetries:          1,
		RequireCompletionDeclaration: true,
	},
	// glimmer-1.5: general's harness behavior + Muse Glimmer 1.5's native
	// reasoning levels. The model card specifies low/medium/high/xhigh
	// (xhigh is the model's default); an unset conversation effort leaves
	// that default in place, while a supported choice is sent as
	// reasoning_effort.
	"glimmer-1.5": {
		Name:                      "glimmer-1.5",
		Description:               "Tuned for Muse Glimmer 1.5 models: the standard context management and transcript behavior, plus a per-conversation reasoning-effort control (low/medium/high/xhigh) the model honors — the chat's controls row lets you pick how hard it thinks, and the provider maps the choice to its native reasoning_effort field (or drops it when the API has no such control).",
		ReasoningInTranscript:     true,
		SummaryFraming:            generalFraming,
		CompactionTriggerFraction: 0.8,
		KeepLastMessages:          5,
		CharsPerToken:             4,
		ReasoningEfforts:          []string{"low", "medium", "high", "xhigh"},
	},
}

// Get resolves a profile name (surrounding whitespace tolerated — a config
// value with a stray space is not a typo). An unknown name is an error —
// the config layer turns it into a loud config error, and the agent's
// defensive fallback (to the default) is unreachable for a validated config.
func Get(name string) (Profile, error) {
	name = strings.TrimSpace(name)
	p, ok := registry[name]
	if !ok {
		return Profile{}, fmt.Errorf("unknown model profile %q (known profiles: %s)", name, strings.Join(Names(), ", "))
	}
	return p, nil
}

// Default returns the profile a model without a valid profile gets.
func Default() Profile { return registry[General] }

// Names lists the registry's profile names in deterministic (sorted) order.
func Names() []string {
	out := make([]string, 0, len(registry))
	for name := range registry {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// List returns the registry (name + description) for the model forms'
// profile selects.
func List() []Profile {
	out := make([]Profile, 0, len(registry))
	for _, name := range Names() {
		out = append(out, registry[name])
	}
	return out
}

// ReasoningEffortFor returns the conversation's stored reasoning-effort
// choice when this profile supports it (the value the request builder
// sends), and "" otherwise: the model takes no explicit effort, or the
// stored choice is not one of the profile's levels (stale after a profile
// reassignment — the provider's own default then applies; an invalid value
// is never put on the wire).
func (p Profile) ReasoningEffortFor(stored string) string {
	stored = strings.TrimSpace(stored)
	for _, e := range p.ReasoningEfforts {
		if e == stored {
			return stored
		}
	}
	return ""
}

// MaxOutputTokensFor returns this profile's per-effort output-token cap for
// the conversation's stored reasoning-effort choice, or 0 when the profile
// sets no override for that effort (the caller then applies
// DefaultMaxOutputTokens). The stored choice is validated through
// ReasoningEffortFor first: a stale choice (not one of the profile's
// levels) never matches an override — the default applies, exactly as an
// unsupported effort sends no reasoning_effort. A non-positive override
// value is treated as unset.
func (p Profile) MaxOutputTokensFor(stored string) int {
	e := p.ReasoningEffortFor(stored)
	if e == "" {
		return 0
	}
	if n, ok := p.MaxOutputTokens[e]; ok && n > 0 {
		return n
	}
	return 0
}
