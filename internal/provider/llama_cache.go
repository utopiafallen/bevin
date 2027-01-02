package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/serverlog"
)

// cacheFile returns the on-disk KV-cache filename for a conversation —
// "cache_conv_<conversation_id>.bin" (the user's requested naming). The file
// lives in the llama server's --slot-save-path.
func cacheFile(convID string) string {
	return "cache_conv_" + convID + ".bin"
}

// slotCache is the shared per-llama-server state for the per-conversation KV
// cache. It is shared across every Llama instance pointing at the same server
// (a server's slots are a server-level resource, not a per-model one): the
// slot count, the conversation->slot assignment (stable within a run, so a
// conversation keeps its cache across its turns), and the per-slot "last
// conversation" (vestigial bookkeeping — the load decision is the cache-hit
// ratio; the delete path still resets it). The on-disk cache is kept current
// by the RELEASE-save rule (the agent saves the pinned slot at every slot
// release — the turn's end or a yield to queued work — via
// SaveConversationCache), so this state carries no per-conversation save
// bookkeeping.
//
// All of this is best-effort: a save/restore failure is logged and the request
// continues normally (the user's explicit requirement).
type slotCache struct {
	mu        sync.Mutex
	numSlots  int
	slotsSeen bool
	convSlot  map[string]int // conversation id -> assigned slot
	slotLast  map[int]string // slot -> last conversation id it served
}

var (
	slotCaches   = map[string]*slotCache{}
	slotCachesMu sync.Mutex
)

// slotCacheFor returns the shared slotCache for a llama server base URL,
// creating it on first use.
func slotCacheFor(baseURL string) *slotCache {
	slotCachesMu.Lock()
	defer slotCachesMu.Unlock()
	sc, ok := slotCaches[baseURL]
	if !ok {
		sc = &slotCache{
			numSlots: 1,
			convSlot: map[string]int{},
			slotLast: map[int]string{},
		}
		slotCaches[baseURL] = sc
	}
	return sc
}

// serverRoot returns the llama server root URL (the BaseURL minus the /v1
// suffix) — the native slot API (/slots/...) lives at the root, not under
// /v1 (where the OpenAI-compatible endpoints live).
func (l *Llama) serverRoot() string {
	root := strings.TrimRight(l.BaseURL, "/")
	root = strings.TrimSuffix(root, "/v1")
	return root
}

// slotCount queries the llama server's slot status (GET /slots) for its slot
// count, lazily (once per server). It returns 1 on failure (best-effort: a
// server we can't query is treated as single-slot). The HTTP call runs OUTSIDE
// the slotCache lock (never hold it across a network round-trip).
func (l *Llama) slotCount(ctx context.Context) int {
	sc := slotCacheFor(l.BaseURL)
	sc.mu.Lock()
	if sc.slotsSeen {
		n := sc.numSlots
		sc.mu.Unlock()
		return n
	}
	sc.slotsSeen = true
	sc.mu.Unlock()

	n := 1
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, l.serverRoot()+"/slots", nil)
	if err == nil {
		l.authorize(req)
		resp, err := l.HTTP.Do(req)
		if err == nil {
			defer resp.Body.Close()
			var slots []json.RawMessage
			if err := json.NewDecoder(resp.Body).Decode(&slots); err == nil && len(slots) > 0 {
				n = len(slots)
			}
		}
	}
	sc.mu.Lock()
	sc.numSlots = n
	sc.mu.Unlock()
	return n
}

// cacheHitThreshold is the minimum fraction of the outgoing request that must
// already be present in the slot's KV cache for bevin to reuse the slot's
// current cache as-is (no restore). Below it the slot's cache is stale or a
// different conversation (the long shared prompt prefix alone can clear a
// lower bar when slots are shared across conversations), so bevin loads the
// conversation's own cache first.
const cacheHitThreshold = 0.8

// seedRestoreRatio is the in-memory prefix match below which a new
// conversation's request is worth restoring the shared prefix seed from
// disk: above it the slot already holds enough of the request (typically
// the same system prompt + tools from another conversation) that a disk
// load would only clobber a better in-memory prefix.
const seedRestoreRatio = 0.5

// prepareSlotCache pins a conversation's turn to a slot and decides whether to
// load the conversation's KV cache. It asks the server how much of the outgoing
// request is already cached in the slot (checkRequestCacheHit); when that is
// above cacheHitThreshold the slot's current cache is reused as-is, otherwise
// (stale/different conversation, or the check failed — fall back to the safe
// load) bevin loads this conversation's cache. Both are best-effort. It returns
// the slot to pin the request to (via id_slot), or -1 when there is no
// conversation (a meta-call, which carries no ConversationID and has no cache).
// The evicted conversation's cache is NOT saved here: the release-save rule
// already kept its file current through its last slot release (its last
// turn's end or yield).
func (l *Llama) prepareSlotCache(ctx context.Context, convID string, ocr oaiChatRequest, model string) int {
	if convID == "" {
		return -1
	}
	sc := slotCacheFor(l.BaseURL)
	numSlots := l.slotCount(ctx)
	sc.mu.Lock()
	slot := l.assignSlotLocked(sc, convID, numSlots)
	// Was this slot last served by THIS conversation? Its in-memory KV
	// is then this conversation's own state from the previous call —
	// the next request extends it (history is append-only), so on a
	// failed check it is the safe fallback (see below).
	slotWasOurs := sc.slotLast[slot] == convID
	sc.slotLast[slot] = convID
	sc.mu.Unlock()

	// How much of the outgoing request is already cached in this slot?
	// The perf lines below are the restore decision's audit trail: a
	// restore on every call (the 40s first deltas) is only diagnosable
	// from the ratio / ok inputs, so both are logged every time.
	checkStart := time.Now()
	ratio, ok, checkReason := l.checkRequestCacheHit(ctx, slot, ocr)
	checkMS := time.Since(checkStart).Milliseconds()
	serverlog.Perf("kv.check", "conv", convID, "slot", slot, "ratio", ratio, "ok", ok, "reason", checkReason, "check_ms", checkMS)
	// A failed check (the render can exceed its 10s budget on a long
	// conversation) with this conversation's own slot state in memory:
	// trust the in-memory cache instead of restoring from disk. A
	// stale prefix only costs prefill — llama.cpp re-prefills the
	// mismatched suffix — never correctness, and the disk restore
	// (seconds) plus cold prefill is exactly the slow path this
	// avoids. Only a DIFFERENT conversation's slot state (or no
	// prior state) falls back to the disk load below.
	if !ok && slotWasOurs {
		return slot
	}
	// Reuse the slot's current cache only when it already matches this request
	// well enough. Otherwise (stale/different conversation, or the check failed
	// — fall back to the safe load) load the conversation's own cache.
	if !ok || ratio <= cacheHitThreshold {
		reason := "ratio_below_threshold"
		if !ok {
			reason = "check_failed"
		}
		restoreStart := time.Now()
		err := l.restoreSlotCache(ctx, slot, cacheFile(convID))
		serverlog.Perf("kv.restore", "conv", convID, "slot", slot, "kind", "conversation", "reason", reason, "total_ms", time.Since(restoreStart).Milliseconds(), "ok", err == nil)
		if err != nil {
			// No conversation cache (a new conversation, or a server restart
			// with a missing file): fall back to the shared prefix seed for
			// this request's system prompt + tools, when the slot holds
			// little of the request already — a decent in-memory prefix is
			// at least as good as a disk load, so only restore the seed on a
			// poor match. Restore-only: seed files are built pre-emptively
			// by the agent's seed pass, never here. A missing seed is a safe
			// no-op on the deployed fork (missing-file restore leaves the
			// slot untouched) and the request proceeds cold.
			if !ok || ratio <= seedRestoreRatio {
				if hash, sok := seedKeyFor(ocr, model); sok {
					seedStart := time.Now()
					serr := l.restoreSlotCache(ctx, slot, seedFile(hash))
					serverlog.Perf("kv.restore", "conv", convID, "slot", slot, "kind", "seed", "reason", reason, "total_ms", time.Since(seedStart).Milliseconds(), "ok", serr == nil)
				}
			}
		}
	}
	return slot
}

// checkRequestCacheHit asks the llama server how much of the outgoing request is
// already present in the slot's current KV cache (POST
// /slots/{slot}?action=cache-hit). The server renders the request exactly as a
// chat completion and reports the fraction (n_match/n_total) already cached —
// the same prefix match llama.cpp uses to pick a slot for a request.
// Best-effort: it returns (0, false, reason) on any failure (a server without
// the action, a network error, or a malformed response) so the caller falls
// back to loading the conversation's cache. The 10s budget bounds the
// critical-path wait; the server-side render of a very long request can
// exceed it, which the caller treats as a failed check (reason "timeout").
func (l *Llama) checkRequestCacheHit(ctx context.Context, slot int, ocr oaiChatRequest) (float64, bool, string) {
	body, err := json.Marshal(ocr)
	if err != nil {
		return 0, false, "error"
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, fmt.Sprintf("%s/slots/%d?action=cache-hit", l.serverRoot(), slot), strings.NewReader(string(body)))
	if err != nil {
		return 0, false, "error"
	}
	req.Header.Set("Content-Type", "application/json")
	l.authorize(req)
	resp, err := l.HTTP.Do(req)
	if err != nil {
		reason := "error"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(cctx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		log.Printf("bevin: llama cache-hit check failed (slot %d): %v", slot, err)
		return 0, false, reason
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("bevin: llama cache-hit check failed (slot %d): status %d", slot, resp.StatusCode)
		return 0, false, "error"
	}
	var out struct {
		Ratio float64 `json:"ratio"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		log.Printf("bevin: llama cache-hit check failed (slot %d): bad response: %v", slot, err)
		return 0, false, "error"
	}
	return out.Ratio, true, "ok"
}

// assignSlotLocked returns a conversation's slot, assigning one if needed.
// The assignment is STABLE within a run (a conversation keeps its slot, so its
// cache is preserved across its turns) and roughly balanced (the least-loaded
// slot by assigned-conversation count is chosen). Call with sc.mu held.
func (l *Llama) assignSlotLocked(sc *slotCache, convID string, numSlots int) int {
	if numSlots < 1 {
		numSlots = 1
	}
	if s, ok := sc.convSlot[convID]; ok {
		return s
	}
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
	sc.convSlot[convID] = best
	return best
}

// saveSlotCache saves a slot's KV cache to a file (POST /slots/{id}?action=save).
// Best-effort: failures are logged; callers that must know (seed generation)
// read the error, the release-save path ignores it.
func (l *Llama) saveSlotCache(ctx context.Context, slot int, filename string) error {
	return l.slotAction(ctx, "save", slot, map[string]any{"filename": filename}, "save", filename)
}

// restoreSlotCache restores a slot's KV cache from a file
// (POST /slots/{id}?action=restore). Best-effort: a missing/mismatched file is
// a non-fatal failure (the slot then starts with a cold cache). The error is
// returned so prepareSlotCache can fall back to the prefix seed when the
// conversation's own file is absent.
func (l *Llama) restoreSlotCache(ctx context.Context, slot int, filename string) error {
	return l.slotAction(ctx, "restore", slot, map[string]any{"filename": filename}, "restore", filename)
}

// deleteSlotCache deletes an on-disk KV cache file on the server
// (POST /slots/{id}?action=delete). The fork's delete action is
// SLOT-AGNOSTIC: it removes the named file and never touches any slot's
// in-memory KV state, so any valid slot id serves as the address (slot 0
// always exists). Best-effort: a server failure is logged, never fatal —
// the caller that needs to know (the archive purge sweep, the seed orphan
// cleanup) reads the returned error and retries on a later tick.
func (l *Llama) deleteSlotCache(ctx context.Context, slot int, filename string) error {
	return l.slotAction(ctx, "delete", slot, map[string]any{"filename": filename}, "delete", filename)
}

// DeleteSeedCache deletes a prefix-seed file (cache_seed_<hash>.bin) on the
// llama server at baseURL — the seed pass's orphan cleanup. Slot-agnostic
// like the conversation delete; a missing file is a server-side no-op.
func DeleteSeedCache(ctx context.Context, baseURL, apiKey, hash string) error {
	return NewLlama(baseURL, apiKey).deleteSlotCache(ctx, 0, seedFile(hash))
}

// SaveConversationCache saves the conversation's pinned slot's KV cache to
// disk NOW (POST /slots/{slot}?action=save) — the RELEASE-save rule: when
// a conversation stops holding its scheduler slot (its turn ends, or it
// yields the slot to queued work), its in-slot KV is persisted BEFORE the
// handoff, so a clobber by the next conversation on the same llama slot (or
// a server restart in the gap) loses nothing — the restore path
// (prepareSlotCache) brings the full prefix back on resume. The file is
// always current through the conversation's last slot release (there is no
// per-message save). The conversation must be pinned on THIS server (a
// never-pinned conversation has no slot to save; the call is a no-op).
// Best-effort, like every cache op: a failure is logged, never returned
// (the release proceeds regardless).
func (l *Llama) SaveConversationCache(ctx context.Context, convID string) {
	if convID == "" {
		return
	}
	sc := slotCacheFor(l.BaseURL)
	sc.mu.Lock()
	slot, pinned := sc.convSlot[convID]
	sc.mu.Unlock()
	if !pinned {
		return
	}
	saveStart := time.Now()
	err := l.saveSlotCache(ctx, slot, cacheFile(convID))
	serverlog.Perf("kv.save", "conv", convID, "slot", slot, "total_ms", time.Since(saveStart).Milliseconds(), "ok", err == nil)
}

// DeleteLlamaConversationCache deletes a conversation's on-disk KV cache on
// the llama server at baseURL — the conversation delete/archive cleanup
// path. It issues the delete action UNCONDITIONALLY (any llama provider —
// the cache could have been saved there earlier in the conversation's life,
// and after a bevin restart nothing is remembered): the fork's delete action
// is slot-agnostic — it removes the named file and never touches any slot's
// in-memory KV state — so no pinning information is needed, and a missing
// file is a server-side no-op. It also clears bevin's slot tracking for the
// conversation (so its cache is never restored again) and, when the
// conversation was last served by a slot, resets that slot's "last
// conversation" so the slot's next conversation restores ITS OWN cache
// instead of the release-save rule re-saving the closed conversation's
// in-memory KV back to disk at its next slot release (the one path that
// would resurrect the deleted file). Called once per distinct llama server
// (baseURL). Returns the delete error (if any) so the archive purge sweep
// can retry on a later tick; delete paths that are already best-effort
// ignore it.
func DeleteLlamaConversationCache(ctx context.Context, baseURL, convID, apiKey string) error {
	if convID == "" {
		return nil
	}
	sc := slotCacheFor(baseURL)
	sc.mu.Lock()
	if slot, pinned := sc.convSlot[convID]; pinned {
		delete(sc.convSlot, convID)
		// Reset the slot's "last conversation" so the next conversation to
		// run on this slot restores ITS OWN cache (not the deleted one's).
		if sc.slotLast[slot] == convID {
			sc.slotLast[slot] = ""
		}
	}
	sc.mu.Unlock()
	return NewLlama(baseURL, apiKey).deleteSlotCache(ctx, 0, cacheFile(convID))
}

// slotAction issues a native slot API call at the server root:
// POST /slots/{slot}?action={save|restore|delete}. A non-nil body is sent as
// JSON (save/restore/delete carry {filename}). Failures are logged and
// returned; save/restore callers ignore the error (best-effort), the
// delete caller reports it so the archive purge sweep can retry.
func (l *Llama) slotAction(ctx context.Context, action string, slot int, body map[string]any, verb, filename string) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		payload, _ := json.Marshal(body)
		rd = strings.NewReader(string(payload))
	}
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, fmt.Sprintf("%s/slots/%d?action=%s", l.serverRoot(), slot, action), rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	l.authorize(req)
	resp, err := l.HTTP.Do(req)
	if err != nil {
		log.Printf("bevin: llama cache %s failed (slot %d, %s): %v", verb, slot, filename, err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("bevin: llama cache %s failed (slot %d, %s): status %d", verb, slot, filename, resp.StatusCode)
		return fmt.Errorf("llama cache %s: status %d", verb, resp.StatusCode)
	}
	return nil
}
