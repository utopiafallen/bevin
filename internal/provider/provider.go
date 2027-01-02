// Package provider isolates the wire details of each model API (OpenAI,
// Anthropic Messages, llama.cpp) behind a single Provider interface, so the
// rest of bevin never special-cases a vendor. Each implementation maps the
// neutral types defined here to its own request/response shape.
package provider

import (
	"context"
	"net/http"
	"time"
)

// Role is a provider-neutral message role.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// MediaKind is a kind of non-text attachment.
type MediaKind string

const (
	MediaImage MediaKind = "image"
	MediaAudio MediaKind = "audio"
	MediaVideo MediaKind = "video"
)

// Media is a provider-neutral media attachment. Set exactly one of Data
// (inline bytes) or URL (a data:/file:// or http(s) reference).
type Media struct {
	Kind     MediaKind
	MimeType string // e.g. "image/png", "video/mp4"; may be empty
	Data     []byte
	URL      string
}

// ContentPart is one piece of a message body: text or media.
type ContentPart struct {
	Text  string
	Media *Media
}

// ToolCall is a tool invocation requested by the model (assistant) or reported
// as completed.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string // JSON-encoded arguments
	Index     int    // the provider wire's tool_call index (the order the model streamed the calls; OAI delta.tool_calls[i].index / Anthropic content-block index)
}

// ToolCallDelta is one streamed tool-call fragment (the OAI wire's
// delta.tool_calls entries). A call's id + name ride on its first fragment;
// Arguments is THIS fragment's piece of the JSON arguments (the full
// arguments usually arrive across many fragments). The provider accumulates
// the fragments per call index and exposes the complete calls on
// Result.ToolCalls; the raw fragments are here for consumers that want live
// tool-call progress (the Anthropic wire has no equivalent — its stream
// carries whole tool_use blocks, accumulated the same way on Result).
type ToolCallDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
}

// Tool describes a callable tool the model may invoke.
type Tool struct {
	Name        string
	Description string
	Parameters  any // JSON Schema for the tool's arguments
}

// Message is a provider-neutral chat message.
type Message struct {
	Role               Role
	Text               string        // plain text; for RoleTool this is the tool result
	Parts              []ContentPart // structured text/media; used when non-empty
	Reasoning          string        // RoleAssistant: the model's thinking trace for this turn, replayed in the API's native field when non-empty (OAI wire: reasoning_content; Anthropic: a thinking content block, which additionally needs the signature); empty when the model didn't think (or thinking is disabled)
	ReasoningSignature string        // RoleAssistant: the per-turn signature of the trace (Anthropic extended thinking — replay is invalid without it); empty for APIs without signatures
	ToolCalls          []ToolCall    // RoleAssistant: tool calls the model requested
	ToolCallID         string        // RoleTool: which tool call this result answers
	ToolName           string        // RoleTool: the tool's name (templates use it to label tool results without rescanning history)
}

// Usage reports token accounting. PromptMS/PredictedMS and
// PromptN/PredictedN are the backend's own prefill/decode timings
// (llama.cpp's `timings` object on the final chunk); they are zero
// for APIs that do not report them.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	PromptMS         int64
	PredictedMS      int64
	PromptN          int
	PredictedN       int
}

// ChatRequest is a provider-neutral completion request.
type ChatRequest struct {
	System      []ContentPart
	Messages    []Message
	Tools       []Tool
	Temperature *float64
	MaxTokens   *int
	// ReasoningEffort: the requested reasoning effort (one of the active
	// model's profile levels — profile.Profile.ReasoningEfforts, e.g.
	// "low"/"medium"/"xhigh"; set by the request builder only when the
	// profile supports the conversation's stored choice). The provider
	// adapts it to its API's native thinking control (the OAI wire's
	// reasoning_effort) or drops it when its API has none (Anthropic).
	// Empty = the model's own default.
	ReasoningEffort string
	// ConversationID: the bevin-level conversation the completion belongs
	// to (the store's 24-hex id — globally unique across users). Carried
	// verbatim into the OAI wire's `conversation_id` field, where a
	// llama.cpp proxy in front of the model can use it to save/load the
	// slot's KV cache per conversation (turn N's prompt is the prefix of
	// turn N+1's, so the cached KV is directly reusable). Set by the
	// request builder for the conversation's completions only — internal
	// meta-calls (the summarization call) leave it empty because their
	// prompt is NOT a prefix of the conversation's prompt (a different
	// system prompt): loading or saving KV under the conversation's key
	// there would clobber the reusable cache or load a mismatched one.
	// Providers whose API has no such concept (Anthropic) drop it.
	ConversationID string
}

// Result is the aggregated result of a completion (streaming or not).
type Result struct {
	Text               string
	Reasoning          string
	ReasoningSignature string // Anthropic: the thinking block's per-turn signature (required to replay the trace); empty for APIs without signatures
	ToolCalls          []ToolCall
	StopReason         string
	Usage              *Usage
}

// Chunk is a streaming delta.
type Chunk struct {
	TextDelta          string          // incremental text
	ReasoningDelta     string          // incremental reasoning trace
	ReasoningSignature string          // Anthropic: per-turn signature when the thinking block finalizes
	ToolCallDeltas     []ToolCallDelta // streamed tool-call fragments (OAI wire; empty when the chunk carries none)
	StopReason         string          // stop_reason from message_delta
	Usage              *Usage
	Done               bool

	// ToolIndex (issue events only) = the provider wire's index of the
	// issued call — the UI matches it against the early "tool_start"
	// indicator's index and adopts that row in place (no second row).
	ToolIndex *int

	// Harness-level tool-call indicators (the backends never set these;
	// the agent's turn loop emits them so the UI can render a row per
	// issued tool call — the model's next reply lands below the rows).
	// ToolName non-empty = an indicator: ToolDone false = the call was
	// issued, true = it finished (ToolSuccess carries the outcome).
	// ToolSeq (issue events only) = the seq of the PERSISTED assistant
	// row that carries this call's sidecar entry — the row is appended
	// before the indicator is emitted, so the UI tags its live row at
	// RENDER TIME. Every parallel call of one model reply shares the
	// message's seq (the history render tags the bubble + all its tool
	// rows the same way): the tag is the sync pull's dedupe identity,
	// so a row rendered live can never be re-rendered from the store.
	//
	// *int = PRESENCE (the store's seq starts at 0, so a plain int's
	// zero value would read "absent" for a valid first row): nil = the
	// indicator carries no identity (tool-done, backends never set
	// these).
	ToolName    string
	ToolDone    bool
	ToolSuccess bool
	ToolSeq     *int

	// Harness-level ROW IDENTITY (the multi-device sync's dedupe
	// contract): a row's persisted seq is known the moment
	// it is PERSISTED — the UI tags its live row at render time, and a
	// row rendered live is never re-rendered by the sync pull (the
	// duplicate-message class died on late/positional tagging). UserSeq:
	// the turn's user row (persisted before the model loop — the
	// conversation's first user row is seq 0, hence *int). ReplySeq: the
	// turn's final reply row (persisted when the final answer lands —
	// the one row whose identity can only exist at the end). AssistantSeq:
	// a MID-TURN assistant row (the tool-call carrier, or the final answer
	// persisted on a queue-extended turn) — the UI's live row IS that row.
	// ReplyStart: the next reply row begins (the UI starts a fresh row —
	// a tool-less reply emits no tool event, so the row boundary has no
	// other signal). The server's stream maps them to the "user",
	// "assistant", "reply_start" events and the done payload's reply_seq.
	UserSeq      *int
	ReplySeq     *int
	AssistantSeq *int
	ReplyStart   bool

	// ReplyToken: the row-identity key for the reply row this call
	// produces (the assistant-row twin of ClientToken for user rows).
	// Minted at ReplyStart — before the row persists — and stamped on
	// the row's AppendMessage, so the UI binds its live bubble by token
	// at render time and a sync pull adopts it by token instead of
	// guessing from content/reasoning. Rides the "reply_start" event
	// (the bubble's key), the "assistant"/"reply_seq" identity events
	// (confirmation), and the re-attach snapshot.
	ReplyToken string

	// QueueRowID: the delivered queue row's identity (the interactive
	// turn's head — the row the turn's user message was delivered FROM,
	// nil for task/direct turns that carry no queue row). It rides the
	// "user" event's payload (queue_row) so the client can dedupe its
	// queued rows against the delivered head: the enqueue's /queue
	// snapshot, taken while the row was still queued, can land AFTER
	// the mark delivered it, and without the id the client cannot tell
	// the delivered head from a genuinely queued row (the
	// duplicate-queued-row on first send — the stale apply rendering
	// the head beside its solid twin). *int64 = PRESENCE, the store's
	// row id (sqlite integer PK, never 0).
	QueueRowID *int64

	// ClientToken: the client's name for the delivered row (the
	// ROW-IDENTITY contract — the send POST's client_token, stored on
	// the queue row and the persisted user row). It rides the "user"
	// event's payload (client_token) so the client BINDS its optimistic
	// row by key: the row born with data-pid == the event's token is
	// the row the event's seq belongs to. Nil = the client sent no
	// token (old clients — the event payload omits the field and the
	// client falls back to its positional adoption).
	ClientToken *string

	// Harness-level context-compaction indicator (the backends never set
	// these; the agent's compaction emits them so the UI can show a live
	// "Compacting context…" row while the summarizer runs, stream the
	// summarizer's reasoning into the row's thinking block (same behavior
	// as a regular message), and settle the row into a persistent "Context
	// compacted from X to Y tokens" marker with the compacted context
	// (CompactedSummary) in a default-collapsed block).
	// CompactionPhase "start" = compaction began; "reasoning" = the
	// summarizer emitted a reasoning delta (carried in ReasoningDelta);
	// "done" = it finished (CompactedFrom/To carry the prompt size in
	// tokens before/after, CompactedSummary the new summary).
	// "" = the chunk is not a compaction indicator.
	CompactionPhase  string
	CompactedFrom    int
	CompactedTo      int
	CompactedSummary string
	// CompactedSeq: the persisted summary row's seq (phase "done") — the
	// UI tags the settled marker with it (the flow/vault pattern: seq at
	// event time) so a later sync pull recognizes the live marker instead
	// of rendering the summary row a second time (the duplicate marker
	// around compactions). 0 = unknown.
	CompactedSeq int

	// Harness-level browser-flow indicator (the backends never set these;
	// the agent's flow coordinator emits them so the UI can render the
	// "you're needed at the browser" card and settle it in place when the
	// flow resolves). FlowPhase "pending" = the card was issued (FlowURL/
	// FlowTitle describe the tab the user will be handed, FlowNote the
	// model's one-line reason, FlowSnapshot the static preview's flow id);
	// FlowPhase "completed" | "cancelled" | "timeout" | "closed" = the
	// flow resolved (the card settles on the same row — FlowSeq is the
	// persisted card row's seq, unchanged by the resolution).
	// FlowID "" = the chunk is not a flow indicator.
	FlowID       string
	FlowPhase    string
	FlowSeq      int
	FlowURL      string
	FlowTitle    string
	FlowNote     string
	FlowSnapshot string

	// Harness-level credential-vault card indicator (the CREDENTIAL
	// VAULT section — the vault_set tool's blocking card). The card
	// shows the input form the user fills (name/label/kind/target/
	// targets prefilled by the model via the tool args + the value,
	// which the model NEVER knows): VaultPhase "pending" = the card is
	// up (VaultNote the model's one-line reason); "completed" = the
	// user saved it (the harness stored the value — the model sees
	// only the name in the tool result); "cancelled" | "timeout" = the
	// card ended without a save. VaultSeq is the persisted card row's
	// seq. VaultID "" = the chunk is not a vault card.
	VaultID       string
	VaultPhase    string
	VaultSeq      int
	VaultName     string
	VaultLabel    string
	VaultBindings []VaultBinding
	VaultNote     string

	// Harness-level inter-agent delivery indicator (agent messaging
	// v2, spec §7): announceTurnStart delivers the conversation's
	// queued inbound agent messages at turn start — one chunk per
	// delivered message, so the streaming tab renders the delivery row
	// LIVE (in the persisted order — between the user row and the
	// turn's rows), tagged with the row's seq from the start (the done
	// event's seq mapping re-confirms it; a viewer that already has
	// the row dedupes on it). AMSeq 0 = the chunk is not a delivery
	// indicator.
	AMSeq       int
	AMMsgID     int64
	AMKind      string
	AMFrom      string
	AMContent   string
	AMReplyTo   int64
	AMAttach    string
	AMCreatedAt string
}

// VaultBinding is a vault card's allowlist entry (the CREDENTIAL
// VAULT's public shape — the model prefills the bindings via
// vault_set; the harness enforces them at substitution time: use
// requires ANY ONE to be satisfied).
type VaultBinding struct {
	Kind    string   `json:"kind"`
	Target  string   `json:"target"`
	Targets []string `json:"targets,omitempty"`
}

// ModelInfo describes one model a backend serves, incl. its modalities.
type ModelInfo struct {
	ID               string
	InputModalities  []string
	OutputModalities []string
	MaxContext       int
}

// Provider is implemented by the OpenAI, Anthropic, and llama.cpp backends.
// The model id is passed per call so a single endpoint (which may serve several
// models) can be reused.
type Provider interface {
	// Name returns a short identifier (e.g. "openai", "anthropic", "llama").
	Name() string
	// Chat performs a non-streaming completion with the given model.
	Chat(ctx context.Context, model string, req ChatRequest) (*Result, error)
	// Stream performs a streaming completion, calling emit for each delta, and
	// returns the aggregated Result.
	Stream(ctx context.Context, model string, req ChatRequest, emit func(Chunk) error) (*Result, error)
	// Models lists the models the backend serves (with modalities where known).
	Models(ctx context.Context) ([]ModelInfo, error)
	// Embed returns one embedding per input (multimodal where the backend
	// supports it). Not all backends support embeddings (e.g. Anthropic).
	Embed(ctx context.Context, model string, inputs []string) ([][]float32, error)
}

// EmbedUnit is one unit of the multimodal embeddings path (the design
// log's MULTIMODAL INGEST): optional text plus one inline media payload
// (raw bytes — the provider base64s it at the wire). A unit maps 1:1 to
// an embedding: the backend embeds the (text, media) pair as ONE input,
// so a figure attached to its chunk's text becomes one unified vector.
type EmbedUnit struct {
	Text string
	// Content: raw media payloads (N=1 for an image or an audio window;
	// N≤29 for a video frame window); nil = a text-only unit.
	Content [][]byte
	// MIME: the MIME of every Content blob (a unit's media is
	// homogeneous: image/jpeg|image/png for an image or a frame window,
	// audio/wav for an audio window); "" = a text-only unit. The provider
	// routes each blob to its wire part by prefix (image/ -> image_url,
	// audio/ -> input_audio).
	MIME string
}

// MediaEmbedder is the OPTIONAL multimodal embeddings capability:
// backends whose /v1/embeddings accepts interleaved text + media
// (the llama.cpp embedding server) implement it. Provider.Embed
// (text only) stays the universal path — a corpus ingested against a
// backend without the seam simply takes the text-only route.
type MediaEmbedder interface {
	Provider
	// EmbedUnits returns one embedding per unit, in unit order.
	EmbedUnits(ctx context.Context, model string, units []EmbedUnit) ([][]float32, error)
}

// defaultHTTP returns the shared http.Client used by providers.
func defaultHTTP() *http.Client { return &http.Client{Timeout: 10 * time.Minute} }

// streamHTTP returns the client for STREAMING model calls. A client-level
// Timeout bounds the WHOLE request — for an SSE model stream that means the
// stream's entire lifetime, so a slow first token (a long prefill) or a long
// generation would be cut by bevin's own client mid-stream (the UI shows the
// "Thinking…" animation die with a timeout error). Streaming carries no
// client-level bound: the request's context is the only lifecycle (a turn
// may legitimately run long — the same posture as the browser-facing stream,
// which the Go server serves with no write timeout).
func streamHTTP() *http.Client { return &http.Client{} }
