package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Llama is a provider for llama.cpp (llama-server) endpoints. It speaks the
// OpenAI-compatible wire but adds llama's multimodal content parts (image /
// audio / video) and reads the real modalities from /v1/models. Video needs
// ffmpeg on the server side (--video-fps / --video-ffmpeg-dir); that is an
// operator concern, not an bevin one.
type Llama struct {
	BaseURL string // e.g. http://127.0.0.1:8080/v1
	APIKey  string
	HTTP    *http.Client
	// StreamHTTP serves the SSE model stream (no client-level timeout -
	// see streamHTTP).
	StreamHTTP *http.Client
}

func NewLlama(baseURL, apiKey string) *Llama {
	return &Llama{BaseURL: strings.TrimRight(baseURL, "/"), APIKey: apiKey, HTTP: defaultHTTP(), StreamHTTP: streamHTTP()}
}

func (l *Llama) Name() string { return "llama" }

func (l *Llama) do(ctx context.Context, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, l.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if l.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+l.APIKey)
	}
	resp, err := l.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s: %s", l.Name(), resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (l *Llama) Chat(ctx context.Context, model string, req ChatRequest) (*Result, error) {
	ocr, err := buildOAIChatRequest(req, model, false, true)
	if err != nil {
		return nil, err
	}
	// Pin the conversation to a slot + manage its KV cache (save/restore,
	// best-effort). Meta-calls carry no ConversationID, so this is a no-op
	// for them.
	slot := l.prepareSlotCache(ctx, req.ConversationID, ocr)
	if slot >= 0 {
		ocr.SlotID = &slot
	}
	body, _ := json.Marshal(ocr)
	var cr oaiChatResponse
	if err := l.do(ctx, http.MethodPost, "/chat/completions", body, &cr); err != nil {
		return nil, err
	}
	return decodeOAIResult(cr), nil
}

func (l *Llama) Stream(ctx context.Context, model string, req ChatRequest, emit func(Chunk) error) (*Result, error) {
	ocr, err := buildOAIChatRequest(req, model, true, true)
	if err != nil {
		return nil, err
	}
	// Pin the conversation to a slot + manage its KV cache (best-effort); a
	// no-op for meta-calls (no ConversationID).
	slot := l.prepareSlotCache(ctx, req.ConversationID, ocr)
	if slot >= 0 {
		ocr.SlotID = &slot
	}
	body, _ := json.Marshal(ocr)
	// The stream client has no client-level timeout (see the stall guard),
	// so it bounds the call; the pre-stream slot-cache calls above carry
	// their own timeouts and keep the original context.
	sg := newStallGuard(ctx)
	defer sg.Stop()
	req2, err := http.NewRequestWithContext(sg.Ctx(), http.MethodPost, l.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Accept", "text/event-stream")
	if l.APIKey != "" {
		req2.Header.Set("Authorization", "Bearer "+l.APIKey)
	}
	resp, err := l.StreamHTTP.Do(req2)
	if err != nil {
		if sg.Stalled() {
			return nil, ErrStreamStalled
		}
		return nil, err
	}
	sg.Progress() // headers
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%s: %s: %s", l.Name(), resp.Status, strings.TrimSpace(string(bb)))
	}

	var res Result
	acc := newOAIToolAccumulator()
	scanner := newLineScanner(resp.Body)
	for scanner.Scan() {
		sg.Progress() // any byte on the wire: the connection is alive
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "data:"))
		if line == "" || line == "[DONE]" {
			continue
		}
		var chunk oaiStreamChunk
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			continue
		}
		c := Chunk{}
		for _, ch := range chunk.Choices {
			c.TextDelta += ch.Delta.Content
			c.ReasoningDelta += ch.Delta.ReasoningContent
			c.StopReason = ch.FinishReason
		}
		// The model's tool calls ride in delta.tool_calls fragments (id +
		// name on the first, the JSON arguments usually split across the
		// following chunks; llama.cpp may send a whole call in one).
		// Accumulate them per call index — without this a streamed tool
		// call arrives as an EMPTY reply and the tool loop never fires.
		c.ToolCallDeltas = acc.Absorb(chunk)
		if chunk.Usage != nil {
			c.Usage = &Usage{PromptTokens: chunk.Usage.PromptTokens, CompletionTokens: chunk.Usage.CompletionTokens, TotalTokens: chunk.Usage.TotalTokens}
			res.Usage = c.Usage
		}
		res.Text += c.TextDelta
		res.Reasoning += c.ReasoningDelta
		if c.StopReason != "" {
			res.StopReason = c.StopReason
			c.Done = true
		}
		if emit != nil {
			if err := emit(c); err != nil {
				return &res, err
			}
		}
	}
	res.ToolCalls = acc.Result()
	// A mid-stream failure is the call's error. The partial message's KV
	// stays in the slot, but it never becomes the transcript, so a later
	// prefix match can't reach past the divergence — the slot (and any
	// cache saved from it at the turn's release) stays valid.
	if err := scanner.Err(); err != nil {
		if sg.Stalled() {
			return nil, ErrStreamStalled
		}
		return &res, err
	}
	return &res, nil
}

// authorize sets the bearer auth header on a request when the provider has an
// API key (shared by the OpenAI wire calls and the native slot API).
func (l *Llama) authorize(req *http.Request) {
	if l.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+l.APIKey)
	}
}

// Models lists models with their modalities (llama exposes
// architecture.input_modalities / output_modalities).
func (l *Llama) Models(ctx context.Context) ([]ModelInfo, error) {
	var lm oaiModelList
	if err := l.do(ctx, http.MethodGet, "/models", nil, &lm); err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(lm.Data))
	for _, m := range lm.Data {
		out = append(out, ModelInfo{
			ID:               m.ID,
			InputModalities:  m.Architecture.InputModalities,
			OutputModalities: m.Architecture.OutputModalities,
		})
	}
	return out, nil
}

// Embed returns embeddings (multimodal-capable on llama-server).
func (l *Llama) Embed(ctx context.Context, model string, inputs []string) ([][]float32, error) {
	var er oaiEmbedRequest
	er.Model = model
	er.Input = inputs
	b, _ := json.Marshal(er)
	var ev oaiEmbedResponse
	if err := l.do(ctx, http.MethodPost, "/embeddings", b, &ev); err != nil {
		return nil, err
	}
	out := make([][]float32, 0, len(ev.Data))
	for _, d := range ev.Data {
		out = append(out, d.Embedding)
	}
	return out, nil
}

// EmbedUnits is the multimodal embeddings path (the design log's
// MULTIMODAL INGEST): the llama.cpp server's wrapped-content shape, one
// item per unit ({content:[{type:"text"...},{type:"image_url"|"input_audio"...}]}),
// media inline. One unit -> one embedding, returned in unit order
// (indexed by the response's index).
func (l *Llama) EmbedUnits(ctx context.Context, model string, units []EmbedUnit) ([][]float32, error) {
	items := make([]oaiEmbedItem, len(units))
	for i, u := range units {
		parts := []oaiEmbedPart{{Type: "text", Text: u.Text}}
		for _, c := range u.Content {
			p, err := mediaPart(u.MIME, c)
			if err != nil {
				return nil, err
			}
			parts = append(parts, p)
		}
		items[i] = oaiEmbedItem{Content: parts}
	}
	b, _ := json.Marshal(oaiEmbedUnitsRequest{Model: model, Input: items})
	var ev oaiEmbedResponse
	if err := l.do(ctx, http.MethodPost, "/embeddings", b, &ev); err != nil {
		return nil, err
	}
	out := make([][]float32, len(ev.Data))
	for _, d := range ev.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, fmt.Errorf("embed units: out-of-range index %d", d.Index)
		}
		out[d.Index] = d.Embedding
	}
	return out, nil
}

// mediaPart maps one media payload to its wire part by the unit's MIME
// prefix: image/ -> an image_url data URI, audio/ -> an input_audio raw
// base64 payload. Anything else is a builder bug (a unit carrying media
// the wire cannot express) — a loud error, not a silent degrade.
func mediaPart(mime string, b []byte) (oaiEmbedPart, error) {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return oaiEmbedPart{Type: "image_url", ImageURL: &oaiEmbedImageURL{URL: "data:" + mime + ";base64," + b64encode(b)}}, nil
	case strings.HasPrefix(mime, "audio/"):
		return oaiEmbedPart{Type: "input_audio", InputAudio: &oaiEmbedInputAudio{Data: b64encode(b)}}, nil
	default:
		return oaiEmbedPart{}, fmt.Errorf("embed units: media MIME %q is not image/* or audio/*", mime)
	}
}
