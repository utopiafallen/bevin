package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Prefix seeds: a shared KV-cache file holding only the rendered
// system-prompt + tools prefix of a request, built pre-emptively by the
// agent's seed pass and restored by prepareSlotCache for new
// conversations. The seed key is the hash of the exact wire prefix
// (model + first system message + tools array, as encoded), so any
// change to the frozen prompt or the tool set yields a different seed
// and never a wrong-prefix restore.

// seedFile returns the on-disk filename for a seed hash —
// "cache_seed_<hash>.bin", in the server's --slot-save-path.
func seedFile(hash string) string {
	return "cache_seed_" + hash + ".bin"
}

// seedKeyFor derives the seed hash for an outgoing request: the first
// message must be a system message (the frozen prompt; a summary
// framing, when present, is a second system message and correctly
// falls outside the seed). ok is false when there is no system message
// to seed.
func seedKeyFor(ocr oaiChatRequest, model string) (string, bool) {
	if len(ocr.Messages) == 0 || ocr.Messages[0].Role != "system" || len(ocr.Messages[0].Content) == 0 {
		return "", false
	}
	return seedHash(model, ocr.Messages[0], ocr.Tools), true
}

// seedHash hashes the wire prefix deterministically. The message
// Content is json.RawMessage as encoded by encodeOAIMessage, and
// json.Marshal sorts map keys, so the same rendered prefix always
// hashes the same.
func seedHash(model string, firstSystem oaiMessage, tools []oaiTool) string {
	payload, _ := json.Marshal(struct {
		Model   string     `json:"model"`
		Message oaiMessage `json:"message"`
		Tools   []oaiTool  `json:"tools"`
	}{Model: model, Message: firstSystem, Tools: tools})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// SeedCache ensures a prefix seed exists on this server for the given
// system prompt + tool set, building it when absent. It first probes
// with a restore: a hit means the seed file is present and valid, and
// no generation is spent. On a miss it runs a real chat completion
// (system + tools only, max_tokens 1, temperature 0) on a
// least-loaded slot — the server renders the chat template exactly as
// it would for a real request, so the saved KV is the true prefix —
// then saves that slot to the seed file. The single generated token
// is harmless: a real request diverges after the prefix and the
// prefix match discards it.
//
// Returns the seed hash and whether this call built the file (false
// when the restore probe found it). An error means no seed was
// recorded and the next pass retries. The call is a scheduler-slot
// unit of work — one prefill plus one save — and honors ctx
// cancellation between its steps.
func (l *Llama) SeedCache(ctx context.Context, model, systemText string, tools []Tool) (string, bool, error) {
	om, err := encodeOAIMessage(Message{Role: RoleSystem, Parts: []ContentPart{{Text: systemText}}}, true)
	if err != nil {
		return "", false, err
	}
	temp := 0.0
	maxTok := 1
	ocr := oaiChatRequest{
		Model:       model,
		Messages:    []oaiMessage{om},
		Tools:       encodeOAITools(tools),
		Temperature: &temp,
		MaxTokens:   &maxTok,
	}
	hash, ok := seedKeyFor(ocr, model)
	if !ok {
		return "", false, fmt.Errorf("seed: empty system prompt")
	}
	slot := l.pickSeedSlot(ctx)
	if err := l.restoreSlotCache(ctx, slot, seedFile(hash)); err == nil {
		return hash, false, nil
	}
	if err := ctx.Err(); err != nil {
		return hash, false, err
	}
	ocr.SlotID = &slot
	body, _ := json.Marshal(ocr)
	var cr oaiChatResponse
	if err := l.do(ctx, "POST", "/chat/completions", body, &cr); err != nil {
		return hash, false, err
	}
	if err := l.saveSlotCache(ctx, slot, seedFile(hash)); err != nil {
		return hash, false, err
	}
	return hash, true, nil
}

// pickSeedSlot chooses a llama slot for seed generation: the
// least-loaded by assigned-conversation count, without pinning any
// conversation to it (the seed pass is not a conversation). The
// evicted slot's in-memory KV is safe to clobber — its file is
// current through its last slot release.
func (l *Llama) pickSeedSlot(ctx context.Context) int {
	numSlots := l.slotCount(ctx)
	sc := slotCacheFor(l.BaseURL)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	load := map[int]int{}
	for _, s := range sc.convSlot {
		load[s]++
	}
	best, bestLoad := 0, 1<<30
	for s := 0; s < numSlots; s++ {
		if load[s] < bestLoad {
			best, bestLoad = s, load[s]
		}
	}
	return best
}
