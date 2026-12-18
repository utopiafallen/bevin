package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
)

// probeProvider is a self-contained fake with a CONTROLLABLE probe surface
// (Models) + scriptable Chat/Stream — the health monitor's unit surface
// (probe outcomes) and the turn-failover surface (call outcomes) in one
// type.
type probeProvider struct {
	mu            sync.Mutex
	chats         int
	streams       int
	chatErrs      []error // per-Chat-call error queue (call i returns chatErrs[i-1] when non-nil)
	streamPartial int     // emit this many text deltas before failing (0 = none)
	streamErr     error   // the Stream failure (after the partial deltas)
	streamText    string  // the successful stream's text
	streamHook    func()  // called on Stream entry (test seam: e.g. a scheduler-load snapshot)
	modelsOut     []provider.ModelInfo
	modelsErr     error
}

func (p *probeProvider) Name() string { return "probe" }

func (p *probeProvider) Chat(_ context.Context, _ string, _ provider.ChatRequest) (*provider.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.chats++
	if p.chats <= len(p.chatErrs) {
		if e := p.chatErrs[p.chats-1]; e != nil {
			return nil, e
		}
	}
	return &provider.Result{Text: "ok"}, nil
}

func (p *probeProvider) Stream(_ context.Context, _ string, _ provider.ChatRequest, emit func(provider.Chunk) error) (*provider.Result, error) {
	p.mu.Lock()
	p.streams++
	partial, serr, text, hook := p.streamPartial, p.streamErr, p.streamText, p.streamHook
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	for i := 0; i < partial; i++ {
		if err := emit(provider.Chunk{TextDelta: "part "}); err != nil {
			return nil, err
		}
	}
	if serr != nil {
		return nil, serr
	}
	if err := emit(provider.Chunk{TextDelta: text}); err != nil {
		return nil, err
	}
	return &provider.Result{Text: text}, nil
}

func (p *probeProvider) Models(_ context.Context) ([]provider.ModelInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.modelsOut, p.modelsErr
}

func (p *probeProvider) Embed(_ context.Context, _ string, _ []string) ([][]float32, error) {
	return nil, nil
}

func (p *probeProvider) chatCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.chats
}

func (p *probeProvider) streamCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streams
}

// TestIsProviderDownClassification pins the failover's error classifier:
// connection-level failures (no HTTP status) + entry-level status codes
// fail over; payload-level errors (the rest of the 4xx, a 500 from a
// healthy endpoint) do not; an aborted turn never retries.
func TestIsProviderDownClassification(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.setHealthState("m1", &modelHealth{checked: true, healthy: true})
	a.setHealthState("m2", &modelHealth{checked: true, healthy: false, lastErr: "down"})
	cases := []struct {
		name  string
		err   error
		model string
		want  bool
	}{
		{"nil", nil, "m1", false},
		{"connection refused (no status)", errors.New("openai: Post http://u1: dial tcp: connection refused"), "m1", true},
		{"mid-stream break (bare io error)", errors.New("read tcp 127.0.0.1:1->127.0.0.1:9: connection reset by peer"), "m1", true},
		{"context canceled (turn aborted)", context.Canceled, "m1", false},
		{"deadline exceeded (turn aborted)", context.DeadlineExceeded, "m1", false},
		{"400 bad payload", errors.New("openai: 400 Bad Request: invalid content"), "m1", false},
		{"401 auth (entry-level)", errors.New("openai: 401 Unauthorized: invalid key"), "m1", true},
		{"403 forbidden (entry-level)", errors.New("openai: 403 Forbidden: no"), "m1", true},
		{"429 rate limit", errors.New("openai: 429 Too Many Requests: slow down"), "m1", true},
		{"500 from a healthy endpoint (broken payload)", errors.New("openai: 500 Internal Server Error: boom"), "m1", false},
		{"500 from an unhealthy endpoint (outage)", errors.New("openai: 500 Internal Server Error: boom"), "m2", true},
		{"500 unknown health (not yet probed)", errors.New("openai: 500 Internal Server Error: boom"), "m3", false},
		{"502 gateway", errors.New("openai: 502 Bad Gateway: upstream"), "m1", true},
		{"503 service unavailable", errors.New("openai: 503 Service Unavailable"), "m1", true},
		{"504 gateway timeout", errors.New("openai: 504 Gateway Timeout"), "m1", true},
		{"model unavailable phrase", errors.New("openai: 404 Not Found: The model 'x' does not exist"), "m1", true},
	}
	for _, c := range cases {
		if got := a.isProviderDown(c.err, c.model); got != c.want {
			t.Errorf("%s: isProviderDown = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestPickFallbackModelTiers pins the fallback selection: tier 1 is the
// same upstream model on a different endpoint (a different key is a
// different endpoint — the health state is per entry; the same URL+key is
// not), tier 2 is any other healthy main model with room for the prompt,
// catalog order within a tier. An ENDPOINT-level failure (the server
// itself died) narrows both tiers to a different URL — another entry on
// the same URL hits the same dead server; an ENTRY-level failure (a dead
// key) may stay on the URL.
func TestPickFallbackModelTiers(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "cur", Provider: "openai", BaseURL: "http://u1", APIKey: "k1", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "same-endpoint", Provider: "openai", BaseURL: "http://u1", APIKey: "k1", ModelID: "y", DisplayName: "Y", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "other-key", Provider: "openai", BaseURL: "http://u1", APIKey: "k2", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "other-url", Provider: "openai", BaseURL: "http://u2", APIKey: "k3", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "other-model", Provider: "openai", BaseURL: "http://u3", APIKey: "k4", ModelID: "z", DisplayName: "Z", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "same-url-other-model", Provider: "openai", BaseURL: "http://u1", APIKey: "k5", ModelID: "w", DisplayName: "W", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "small-context", Provider: "openai", BaseURL: "http://u4", APIKey: "k6", ModelID: "v", DisplayName: "V", MaxContext: 10, Slots: 1, Enabled: true},
		{ID: "disabled", Provider: "openai", BaseURL: "http://u5", APIKey: "k7", ModelID: "u", DisplayName: "U", MaxContext: 1000, Slots: 1, Enabled: false},
	}
	a.setHealthState("cur", &modelHealth{checked: true, healthy: false, lastErr: "down"})
	down := &modelHealth{checked: true, healthy: false}
	up := &modelHealth{checked: true, healthy: true}

	// ENDPOINT-LEVEL failure (the server itself died): tier 1 needs a
	// different URL (a different key on u1 hits the same dead server).
	if got := a.pickFallbackModel("cur", 100, true); got != "other-url" {
		t.Fatalf("pick (endpoint down) = %q, want other-url (tier 1, different URL)", got)
	}
	// All tier-1 copies down: tier 2 — a different-URL healthy model with
	// room (same-url-other-model is the dead server's other model —
	// skipped; the same-endpoint duplicate never is a candidate; disabled
	// never).
	a.setHealthState("other-url", down)
	if got := a.pickFallbackModel("cur", 100, true); got != "other-model" {
		t.Fatalf("pick tier 2 (endpoint down) = %q, want other-model", got)
	}
	// A small prompt fits the small-context model.
	a.setHealthState("other-model", down)
	if got := a.pickFallbackModel("cur", 5, true); got != "small-context" {
		t.Fatalf("pick = %q, want small-context (the prompt fits)", got)
	}
	// A prompt nothing healthy can carry: no fallback.
	if got := a.pickFallbackModel("cur", 100, true); got != "" {
		t.Fatalf("pick = %q, want \"\" (no healthy candidate)", got)
	}

	// ENTRY-LEVEL failure (a dead key — the server is up): tier 1 may stay
	// on the URL under a different key (catalog order).
	a.setHealthState("other-url", up)
	a.setHealthState("other-model", up)
	if got := a.pickFallbackModel("cur", 100, false); got != "other-key" {
		t.Fatalf("pick (entry down) = %q, want other-key (a different key on the same URL)", got)
	}
	// ...and tier 2 on the same URL is allowed (another model — the server
	// is up).
	a.setHealthState("other-key", down)
	a.setHealthState("other-url", down)
	a.setHealthState("other-model", down)
	if got := a.pickFallbackModel("cur", 100, false); got != "same-url-other-model" {
		t.Fatalf("pick tier 2 (entry down) = %q, want same-url-other-model (the server is up)", got)
	}
	// The duplicate entry (the same URL+key) is never a fallback for
	// itself, under either failure class.
	a.setHealthState("same-url-other-model", down)
	a.setHealthState("small-context", down)
	if got := a.pickFallbackModel("cur", 100, false); got != "" {
		t.Fatalf("pick (only the same-endpoint duplicate left) = %q, want \"\"", got)
	}
	if got := a.pickFallbackModel("cur", 100, true); got != "" {
		t.Fatalf("pick (only the same-endpoint duplicate left) = %q, want \"\"", got)
	}
	// An unknown current model: no fallback.
	if got := a.pickFallbackModel("ghost", 100, true); got != "" {
		t.Fatalf("pick for an unknown model = %q, want \"\"", got)
	}
}

// TestPickFallbackModelPrefersFreePool pins the occupancy preference: among
// healthy candidates the one whose POOL has a free slot wins — the
// failed-over call runs on the candidate's endpoint without taking a slot
// there, so a catalog-first candidate whose pool is full would run beside
// its running job, unaccounted (a single-slot llama endpoint thrashes) —
// and when no pool is free the first healthy candidate stands.
func TestPickFallbackModelPrefersFreePool(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "cur", Provider: "openai", BaseURL: "http://u1", APIKey: "k1", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "busy-url", Provider: "openai", BaseURL: "http://u2", APIKey: "k2", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "free-url", Provider: "openai", BaseURL: "http://u3", APIKey: "k3", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
	}
	// busy-url (earlier in the catalog) has its only slot occupied by a
	// gated holder; free-url is idle.
	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- a.sched.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "busy-url"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted
	if got := a.pickFallbackModel("cur", 100, true); got != "free-url" {
		t.Fatalf("pick (catalog-first candidate busy) = %q, want free-url (the free pool beats catalog order)", got)
	}
	// Both pools busy: the catalog-first healthy candidate stands (a
	// failover is better than a failed turn).
	holder2Started := make(chan struct{})
	releaseHolder2 := make(chan struct{})
	doneHolder2 := make(chan error, 1)
	go func() {
		doneHolder2 <- a.sched.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "free-url"}, func(context.Context) error {
			close(holder2Started)
			<-releaseHolder2
			return nil
		})
	}()
	<-holder2Started
	if got := a.pickFallbackModel("cur", 100, true); got != "busy-url" {
		t.Fatalf("pick (all pools busy) = %q, want busy-url (the first healthy candidate stands)", got)
	}
	close(releaseHolder)
	if err := <-doneHolder; err != nil {
		t.Fatalf("holder: %v", err)
	}
	close(releaseHolder2)
	if err := <-doneHolder2; err != nil {
		t.Fatalf("holder 2: %v", err)
	}
}

// TestHealthProbeTransitions pins the monitor's state machine: a good probe
// marks healthy (+ records the modalities), a failed probe marks unhealthy
// (the model-level state untouched), a listing backend that drops the model
// auto-disables it, one that lists it again re-enables it, and a
// non-listing backend's empty list IS the health.
// splitEndpoints puts the test agent's two models on DIFFERENT base URLs
// (newTestAgent's default shares one URL — realistic for one server + two
// models, but the failover tests need the second model on a different
// server to be a valid fallback target). The max contexts go up to real
// sizes: the harness system prompt + tool list makes the turn's prompt
// well past newTestAgent's 1000-token stubs, and a fallback whose context
// can't carry the prompt is correctly not a fallback.
func splitEndpoints(cfg *config.ServerConfig) {
	cfg.Models[0].BaseURL = "http://u1"
	cfg.Models[1].BaseURL = "http://u2"
	for i := range cfg.Models {
		cfg.Models[i].MaxContext = 1_000_000
	}
}

func TestHealthProbeTransitions(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// m2's fake keeps the probe pass off the real (unreachable) client —
	// healthProbeOnce visits EVERY enabled model.
	a.providers["m2"] = &probeProvider{}
	// m1's wire model id is "x" (newTestAgent's config).
	listing := func(list ...provider.ModelInfo) *probeProvider {
		return &probeProvider{modelsOut: list}
	}

	// A healthy listing probe.
	a.providers["m1"] = listing(provider.ModelInfo{ID: "x", InputModalities: []string{"text", "image"}})
	a.healthProbeOnce()
	h := a.healthState("m1")
	if h == nil || !h.checked || !h.healthy || !h.modelListed {
		t.Fatalf("after a good probe, m1 = %+v, want checked+healthy+listed", h)
	}
	if len(h.modalities) != 2 || h.modalities[0] != "text" || h.modalities[1] != "image" {
		t.Fatalf("modalities = %v, want [text image] (the fallback's 'can serve this' fact)", h.modalities)
	}
	if a.isAutoDisabled("m1") {
		t.Fatal("a good probe must not auto-disable the model")
	}

	// An endpoint failure: unhealthy, the model-level state untouched.
	a.providers["m1"] = &probeProvider{modelsErr: errors.New("connection refused")}
	a.healthProbeOnce()
	h = a.healthState("m1")
	if h.healthy || h.lastErr == "" {
		t.Fatalf("after a failed probe, m1 = %+v, want unhealthy with the error", h)
	}
	if a.isAutoDisabled("m1") {
		t.Fatal("an ENDPOINT failure must not auto-disable the model (the model may be fine, its server just down)")
	}
	// ...and a good probe brings it back.
	a.providers["m1"] = listing(provider.ModelInfo{ID: "x"})
	a.healthProbeOnce()
	if h := a.healthState("m1"); !h.healthy {
		t.Fatalf("after the recovery probe, m1 = %+v, want healthy", h)
	}

	// A LISTING backend that no longer names the model: auto-disabled (the
	// original unavailability signal, proactively) although the endpoint is
	// up.
	a.providers["m1"] = listing(provider.ModelInfo{ID: "renamed-upstream"})
	a.healthProbeOnce()
	if !a.isAutoDisabled("m1") {
		t.Fatal("a model missing from its backend's list must be auto-disabled")
	}
	if h := a.healthState("m1"); !h.healthy || h.modelListed {
		t.Fatalf("missing-from-list state = %+v, want endpoint-healthy + not-listed", h)
	}
	// ...and a probe that lists it again re-enables it.
	a.providers["m1"] = listing(provider.ModelInfo{ID: "x"})
	a.healthProbeOnce()
	if a.isAutoDisabled("m1") {
		t.Fatal("a model listed again must be re-enabled")
	}

	// A non-listing backend: an empty list is reachability, not absence.
	a.providers["m1"] = &probeProvider{}
	a.healthProbeOnce()
	if h := a.healthState("m1"); !h.healthy || !h.modelListed {
		t.Fatalf("non-listing backend state = %+v, want healthy (the reachability IS the health)", h)
	}
	if a.isAutoDisabled("m1") {
		t.Fatal("a non-listing backend must never auto-disable on an empty list")
	}
}

// TestRoutingSkipsUnhealthyModels pins the routing gate: a display name
// resolves to a HEALTHY provider (a known-down one is skipped, including a
// down KV-cache holder), while a concrete id still resolves to itself (the
// pin is honored — the turn-loop failover covers a down concrete pick) and
// an unprobed provider counts as available (routing must not wait on the
// monitor).
func TestRoutingSkipsUnhealthyModels(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "down", Provider: "openai", BaseURL: "http://u1", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "up", Provider: "openai", BaseURL: "http://u2", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
	}
	a.setHealthState("down", &modelHealth{checked: true, healthy: false, lastErr: "down"})

	if got, ok := a.resolveModelRef("X"); !ok || got != "up" {
		t.Fatalf("resolveModelRef(X) = %q, %v; want up (the down provider is skipped)", got, ok)
	}
	if got, ok := a.resolveModelRef("down"); !ok || got != "down" {
		t.Fatalf("resolveModelRef(down) = %q, %v; want down (concrete ids keep resolving)", got, ok)
	}
	if got, ok := a.resolveModelRefTracked("X", "http://u1"); !ok || got != "up" {
		t.Fatalf("resolveModelRefTracked(X, u1) = %q, %v; want up (a down KV holder is not preferred)", got, ok)
	}
	a.setHealthState("up", &modelHealth{}) // checked=false: never probed
	if _, ok := a.resolveModelRef("X"); !ok {
		t.Fatal("an unprobed provider must still resolve (unknown = available)")
	}
}

// TestTurnFailoverToHealthyModel is the end-to-end failover: the turn's
// model dies on a connection error before the first token, the turn
// switches to the healthy model for the rest of the turn (one retry), the
// conversation keeps its original model pin, the reply row records the
// model that actually generated it, and a harness notice explains the
// switch.
func TestTurnFailoverToHealthyModel(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	dead := &probeProvider{chatErrs: []error{errors.New("openai: Post http://u1/chat/completions: dial tcp: connection refused")}}
	live := &probeProvider{}
	a.providers["m1"] = dead
	a.providers["m2"] = live

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	gotID, reply, err := a.Turn(context.Background(), "u1", convID, "hi", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v (the failover should have landed the turn on m2)", err)
	}
	if gotID != convID || reply != "ok" {
		t.Fatalf("turn = (%q, %q), want (%q, ok)", gotID, reply, convID)
	}
	if n := dead.chatCount(); n != 1 {
		t.Fatalf("m1 called %d times, want 1 (one failover — no loops)", n)
	}
	if n := live.chatCount(); n != 1 {
		t.Fatalf("m2 called %d times, want 1", n)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.ActiveModelID != "m1" {
		t.Fatalf("active model = %q, want m1 (the failover must not repin the conversation)", conv.ActiveModelID)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawNotice, sawReply bool
	for _, m := range msgs {
		if m.Role == roleHarnessNotice && strings.Contains(m.Content, "Provider X is unavailable") && strings.Contains(m.Content, "generated by Y") {
			sawNotice = true
		}
		if m.Role == roleAssistant && m.Content == "ok" {
			sawReply = true
			if m.ModelID == nil || *m.ModelID != "m2" {
				t.Fatalf("the reply row's model = %v, want m2 (the model that actually generated it)", m.ModelID)
			}
		}
	}
	if !sawNotice {
		t.Fatalf("no failover notice row:\n%+v", msgs)
	}
	if !sawReply {
		t.Fatalf("no reply row:\n%+v", msgs)
	}
	if h := a.healthState("m1"); h == nil || h.healthy {
		t.Fatalf("m1 health = %+v, want unhealthy (the live failure marked it)", h)
	}
	if h := a.healthState("m2"); h == nil || !h.healthy {
		t.Fatalf("m2 health = %+v, want healthy (the successful call confirmed it)", h)
	}
}

// TestTurnFailoverMidStream is the mid-stream half: the stream dies after
// partial output, the retry lands on the healthy provider, the fresh row
// carries the full reply (the partial is never persisted), and a second
// ReplyStart starts the fresh row in the UI.
func TestTurnFailoverMidStream(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	dead := &probeProvider{streamPartial: 3, streamErr: errors.New("read tcp 127.0.0.1:1->127.0.0.1:9: connection reset by peer")}
	live := &probeProvider{streamText: "the full reply from the healthy provider"}
	a.providers["m1"] = dead
	a.providers["m2"] = live

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	var mu sync.Mutex
	replyStarts, textDeltas := 0, 0
	emit := func(c provider.Chunk) error {
		mu.Lock()
		defer mu.Unlock()
		if c.ReplyStart {
			replyStarts++
		}
		if c.TextDelta != "" {
			textDeltas++
		}
		return nil
	}
	gotID, reply, err := a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, emit)
	if err != nil {
		t.Fatalf("TurnStream: %v (a mid-stream death must fail over, not surface)", err)
	}
	if gotID != convID || reply != live.streamText {
		t.Fatalf("turn = (%q, %q), want the full reply from m2", gotID, reply)
	}
	if n := dead.streamCount(); n != 1 {
		t.Fatalf("m1 streamed %d times, want 1", n)
	}
	if n := live.streamCount(); n != 1 {
		t.Fatalf("m2 streamed %d times, want 1", n)
	}
	mu.Lock()
	if replyStarts != 2 {
		t.Fatalf("ReplyStart emitted %d times, want 2 (the failed attempt's row + the retry's fresh row)", replyStarts)
	}
	if textDeltas != 4 {
		t.Fatalf("text deltas = %d, want 4 (3 partial from m1 + the full reply from m2)", textDeltas)
	}
	mu.Unlock()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawNotice bool
	var replyRow string
	for _, m := range msgs {
		if m.Role == roleHarnessNotice {
			sawNotice = true
		}
		if m.Role == roleAssistant {
			replyRow = m.Content
		}
	}
	if !sawNotice {
		t.Fatalf("no failover notice (the mid-stream death's partial row needs the explanation):\n%+v", msgs)
	}
	if replyRow != live.streamText {
		t.Fatalf("persisted reply = %q, want %q (m1's partial must not be persisted)", replyRow, live.streamText)
	}
}

// TestTurnNoFailoverOnRequestLevelError pins the classifier's other side:
// a 400 is a PAYLOAD failure — it fails on every endpoint, so the turn
// surfaces the error instead of failing over.
func TestTurnNoFailoverOnRequestLevelError(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bad := &probeProvider{chatErrs: []error{errors.New("openai: 400 Bad Request: invalid image content")}}
	live := &probeProvider{}
	a.providers["m1"] = bad
	a.providers["m2"] = live

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	if _, _, err := a.Turn(context.Background(), "u1", convID, "hi", nil, nil, 0); err == nil {
		t.Fatal("Turn succeeded, want the 400 to surface")
	}
	if n := live.chatCount(); n != 0 {
		t.Fatalf("m2 called %d times, want 0 (a 400 fails on every endpoint — no failover)", n)
	}
	if n := bad.chatCount(); n != 1 {
		t.Fatalf("m1 called %d times, want 1 (no retry on a payload failure)", n)
	}
}

// TestPoolsCarryHealth pins the admin wire: the pool rows carry the health
// state (fresh = unknown, a down endpoint = unavailable + the note).
func TestPoolsCarryHealth(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	pools := a.Pools()
	var m1 *PoolStatus
	for i := range pools {
		if pools[i].ID == "m1" {
			m1 = &pools[i]
		}
	}
	if m1 == nil || m1.Health != "unknown" {
		t.Fatalf("fresh pool health = %+v, want unknown", m1)
	}
	a.setHealthState("m1", &modelHealth{checked: true, healthy: false, lastErr: "boom", lastCheck: time.Now()})
	pools = a.Pools()
	for i := range pools {
		if pools[i].ID == "m1" {
			if pools[i].Health != "unavailable" || pools[i].Note != "boom" {
				t.Fatalf("pool health = %q/%q, want unavailable/boom", pools[i].Health, pools[i].Note)
			}
		}
	}
}

// TestPoolsCarryRunningConvs verifies the pool row's new visibility fields:
// the provider base URL, and the conversation holding a busy slot (handle +
// title + rolling purpose + the raw id) — with graceful degradation when
// the conversation is deleted out from under the running job (the labels
// fall away, the raw id stays).
func TestPoolsCarryRunningConvs(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	if err := us.SetConversationSummary(convID, "research reflux remedies", ""); err != nil {
		t.Fatalf("SetConversationSummary: %v", err)
	}
	gate := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_ = a.sched.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: convID, ModelID: "m1"}, func(context.Context) error {
			close(started)
			<-gate
			return nil
		})
	}()
	<-started
	m1 := func() *PoolStatus {
		pools := a.Pools()
		for i := range pools {
			if pools[i].ID == "m1" {
				return &pools[i]
			}
		}
		t.Fatalf("no m1 pool row")
		return nil
	}
	p := m1()
	if p.BaseURL != "http://u" {
		t.Errorf("m1 base_url = %q, want http://u", p.BaseURL)
	}
	if p.Busy != 1 || len(p.Running) != 1 {
		t.Fatalf("m1 = busy %d, running %v, want busy 1 + one running", p.Busy, p.Running)
	}
	r := p.Running[0]
	if r.Handle != "u1" || r.ConvID != convID || r.Title != "Test chat" || r.Purpose != "research reflux remedies" {
		t.Fatalf("running conv = %+v, want u1/%s/Test chat/research reflux remedies", r, convID)
	}
	// The conversation is deleted while the job still holds the slot:
	// the row keeps the raw id, the labels fall away.
	if err := us.DeleteConversation(convID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	p = m1()
	if len(p.Running) != 1 || p.Running[0].Handle != "u1" || p.Running[0].ConvID != convID {
		t.Fatalf("after delete: running = %v, want the raw u1/%s entry to survive", p.Running, convID)
	}
	if p.Running[0].Title != "" || p.Running[0].Purpose != "" {
		t.Fatalf("after delete: labels = %q/%q, want both blank", p.Running[0].Title, p.Running[0].Purpose)
	}
	close(gate)
}
