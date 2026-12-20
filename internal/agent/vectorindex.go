// vectorIndex embeds conversation messages into the user's Qdrant
// collection so conversation history is searchable semantically.
//
// The split: the per-user SQLite store keeps the
// authoritative ordered transcript (the P3 messages), but it carries NO
// vectors and does no similarity math — conversation history grows over a
// long time, so the searchable representation lives in the per-user vector
// database (the Qdrant sidecar) as embedded points. The embedder is the
// local llama-server (an OpenAI-compatible /v1/embeddings endpoint, always
// the same one the setup derives — see setup.deriveEmbedder).
//
// Everything here is best-effort by design: an embedding or upsert failure
// is logged and the turn proceeds (chat must never break on an index
// outage); a search against a missing/empty collection returns no hits.
package agent

import (
	"context"
	"fmt"
	"hash/fnv"
	"log"
	"math"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/qdrant"
	"github.com/utopiafallen/bevin/internal/store"
)

const (
	// The index stores the embedder's FULL native output (the local
	// embeddinggemma-2 returns 768-dim) — user directive 2026-12-04:
	// 768 native, no MRL truncation. Conversation history is a small
	// per-user corpus and the workspace-file corpus (text chunks +
	// media units) rides the same collection, so one native dim serves
	// both. The collection dimension is learned from the first
	// embedding, so a different-dim embedder later works without code
	// changes.
	//
	// queryPrefix is the task prefix the embedding model expects on search
	// queries (text only, per the model card).
	queryPrefix = "task: search result | query: "

	// embedMaxRuneBudget caps the runes per input sent to the embedder.
	// Runes, not bytes/4: a gemma-family tokenizer (262k vocab) maps ~1:1
	// or less from rune to token, so the rune count is an upper bound on
	// the token count — and half of the model's max input
	// (config.EmbeddingMaxTokens) leaves a 2× margin for tokenizer
	// variance. Every chunk is therefore guaranteed to fit one embedding
	// call.
	embedMaxRuneBudget = config.EmbeddingMaxTokens / 2
)

// SearchHit is one semantically-matched conversation message (one vector
// point in the user's collection).
type SearchHit struct {
	ConversationID string  `json:"conversation_id"`
	Seq            int     `json:"seq"`
	Role           string  `json:"role"`
	Content        string  `json:"content"`
	CreatedAt      string  `json:"created_at"`
	ModelID        string  `json:"model_id,omitempty"`
	Score          float64 `json:"score"`
}

// FileHit is one semantically-matched workspace-file unit (the file
// content leg — the design log's KNOWLEDGE CLASSES section). The point's
// payload carries the file's identity (workspace + path), the unit's
// coordinates (kind + time window / page — a hit lands ON the unit, not
// just the file), and the unit's text; the score is the raw cosine (the
// nudge's per-leg threshold applies to it directly).
type FileHit struct {
	WorkspaceID string  `json:"workspace_id"`
	Path        string  `json:"path"`
	Name        string  `json:"name,omitempty"`
	Chunk       int     `json:"chunk"`
	Content     string  `json:"content"` // the matched unit's text
	Unit        string  `json:"unit,omitempty"`
	T0          float64 `json:"t0,omitempty"` // the unit's window start (seconds; audio/video)
	T1          float64 `json:"t1,omitempty"` // the unit's window end (seconds)
	Page        int     `json:"page,omitempty"`
	Score       float64 `json:"score"`
}

const (
	// fileEmbedRuneBudget: the FILE chunk budget — the embedder's FULL
	// window ( 8k-token chunks, the embedding
	// model's 8192-token window). Runes, not bytes/4: the gemma-family
	// tokenizer maps ~1:1 or less from rune to token, so the rune count
	// is an upper bound on the token count (the same proxy the
	// conversation chunker uses; there it is HALF the window for the
	// 2× margin, but a file chunk is a standalone point — it fits its
	// own call, no prefix to share the budget with).
	fileEmbedRuneBudget = config.EmbeddingMaxTokens
	// fileEmbedOverlapRunes: the overlap between consecutive windows for
	// a non-heading cut (a boundary mid-sentence loses context without
	// it; a heading cut is a clean seam and gets none — the next chunk
	// starts at the heading).
	fileEmbedOverlapRunes = 512
)

// vectorIndex embeds + indexes conversation messages per user.
type vectorIndex struct {
	emb      provider.Provider // the llama embedder
	embModel string
	qd       *qdrant.Client

	mu sync.Mutex
	// collDim learns each collection's dimension from the first embedding
	// (the embedder's output dim is the source of truth).
	collDim map[string]int
}

func newVectorIndex(emb provider.Provider, embModel string, qd *qdrant.Client) *vectorIndex {
	return &vectorIndex{emb: emb, embModel: embModel, qd: qd, collDim: map[string]int{}}
}

// collection is the user's collection name (one per user: "per-user vector
// db" — a user only ever sees/searches their own history).
func (v *vectorIndex) collection(handle string) string {
	return "user_" + handle
}

// IndexMessage embeds the message content and upserts it into the user's
// collection (point id = the message id, so re-indexing overwrites). Tool,
// summary and task rows are skipped — the searchable "conversation" is the
// user + assistant turns. The task opening (roleTask, the task work turn's
// boilerplate instruction) is deliberately OUT of the index: every task
// starts from the same boilerplate text, so indexing it self-matches 0.95+
// into every later task's relevance nudge (the task's real transcript — the
// model's replies — stays indexed). Empty content is skipped.
func (v *vectorIndex) IndexMessage(ctx context.Context, handle string, msg store.Message, title string) error {
	if msg.Role != roleUser && msg.Role != roleAssistant {
		return nil
	}
	if strings.TrimSpace(msg.Content) == "" {
		return nil
	}
	// Long messages are chunked BEFORE the document prefix is applied (each
	// piece keeps the title); the pieces combine into the one point for the
	// message (embedInputs). A short message is a single piece — the exact
	// same input string as before chunking existed.
	chunks := chunkForEmbedding(msg.Content)
	inputs := make([]string, len(chunks))
	for i, c := range chunks {
		inputs[i] = "title: " + title + " | text: " + c
	}
	vec, err := v.embedInputs(ctx, inputs)
	if err != nil {
		return err
	}
	coll := v.collection(handle)
	if err := v.ensureCollection(ctx, coll, vec); err != nil {
		return err
	}
	payload := map[string]any{
		"conversation_id": msg.ConversationID,
		"seq":             msg.Seq,
		"role":            msg.Role,
		"content":         msg.Content,
		"created_at":      msg.CreatedAt,
	}
	if msg.ModelID != nil {
		payload["model_id"] = *msg.ModelID
	}
	return v.qd.Upsert(ctx, coll, []qdrant.Point{{ID: msg.ID, Vector: vec, Payload: payload}})
}

// DeleteMessages removes the points of the given messages from the user's
// collection (the conversation-delete path: the SQLite rows go first, the
// vectors follow). Point ids are the message ids, so the list needs no
// other mapping.
func (v *vectorIndex) DeleteMessages(ctx context.Context, handle string, msgIDs []int64) error {
	return v.qd.DeletePoints(ctx, v.collection(handle), msgIDs)
}

// DeleteConversationPoints removes a whole conversation's points (the
// search leg's orphan sweep — see the agent's discardOrphanHits): one
// payload delete of everything the conversation indexed. The payload
// match (conversation_id) is exact — file points carry no conversation_id
// key, so a conversation sweep can never touch the file corpus.
func (v *vectorIndex) DeleteConversationPoints(ctx context.Context, handle, conversationID string) error {
	if v.qd == nil {
		return nil
	}
	return v.qd.DeleteByFilter(ctx, v.collection(handle), map[string]string{
		"conversation_id": conversationID,
	})
}

// Search embeds the query and returns the user's nearest message points.
// A query longer than one embedder input is chunked like a message (each
// piece keeps the search prefix) and combined the same way.
func (v *vectorIndex) Search(ctx context.Context, handle, query string, limit int) ([]SearchHit, error) {
	return v.SearchFilter(ctx, handle, query, limit, nil)
}

// SearchInConversation is Search restricted to one of the user's
// conversations — the scope the search tool / search page offer
// (conversation = which conversation to look in). The restriction happens
// inside Qdrant (a payload filter on the point's conversation_id), not by
// post-filtering: a scoped search never wastes its limit on points from
// other conversations.
func (v *vectorIndex) SearchInConversation(ctx context.Context, handle, conversationID, query string, limit int) ([]SearchHit, error) {
	return v.SearchFilter(ctx, handle, query, limit, map[string]string{"conversation_id": conversationID})
}

// SearchFilter is Search with an optional payload filter (exact-match
// equality on the given payload keys). must == nil (or empty) is an
// unfiltered search.
func (v *vectorIndex) SearchFilter(ctx context.Context, handle, query string, limit int, must map[string]string) ([]SearchHit, error) {
	return v.SearchFilterEx(ctx, handle, query, limit, must, nil)
}

// SearchFilterEx is SearchFilter with BOTH filter directions: must
// (exact-match equality, a Qdrant "must") and mustNot (exact-match
// exclusion, a Qdrant "must_not"). The relevance nudge's conversation
// leg uses mustNot to keep the running conversation's own points out of
// the global search (its recent turns are already in context). Both nil
// (or empty) is an unfiltered search.
func (v *vectorIndex) SearchFilterEx(ctx context.Context, handle, query string, limit int, must, mustNot map[string]string) ([]SearchHit, error) {
	chunks := chunkForEmbedding(query)
	inputs := make([]string, len(chunks))
	for i, c := range chunks {
		inputs[i] = queryPrefix + c
	}
	vec, err := v.embedInputs(ctx, inputs)
	if err != nil {
		return nil, err
	}
	hits, err := v.qd.SearchFilterEx(ctx, v.collection(handle), vec, limit, must, mustNot)
	if err != nil {
		return nil, err
	}
	out := make([]SearchHit, 0, len(hits))
	for _, h := range hits {
		ph := SearchHit{ConversationID: str(h.Payload["conversation_id"]), Seq: int64to(h.Payload["seq"]), Role: str(h.Payload["role"]), Content: str(h.Payload["content"]), CreatedAt: str(h.Payload["created_at"]), ModelID: str(h.Payload["model_id"]), Score: h.Score}
		out = append(out, ph)
	}
	return out, nil
}

// Count is the number of points in the user's collection (must/mustNot
// follow SearchFilterEx). A nil client (no sidecar) is zero, not an error.
func (v *vectorIndex) Count(ctx context.Context, handle string, must, mustNot map[string]string) (int, error) {
	if v.qd == nil {
		return 0, nil
	}
	return v.qd.Count(ctx, v.collection(handle), must, mustNot)
}

// filePointID is a file chunk's deterministic point id: the FNV-1a 64 of
// "<rowID>:<chunk>" with the top bit cleared. A Qdrant point id is an
// UNSIGNED 64-bit integer (or a UUID) — a negative id (the raw FNV-1a
// cast to int64, top bit set) is a 400 on upsert, so the id space is
// [0, 2^63): still ~2^62 away from the message rowid space (SQLite
// autoincrement from 1), so a collision with a message point is
// astronomically unlikely within one user's collection. The row id +
// chunk index identify the chunk, so re-ingesting the same file
// overwrites the same points.
func filePointID(rowID int64, chunk int) int64 {
	h := fnv64a(fmt.Sprintf("wf:%d:%d", rowID, chunk))
	return int64(h & 0x7FFFFFFFFFFFFFFF)
}

// IndexFile chunks the file content, embeds every chunk, and upserts the
// points (payload: kind=file + the file's identity + the chunk text).
// The embed calls are batched under the payload cap (embedBatchMaxBytes
// — the sidecar 413). The caller has already written the metadata row
// (this is the content half of the ingestion). The workspace title rides
// each chunk's input (the same document-prefix pattern as the
// conversation leg).
func (v *vectorIndex) IndexFile(ctx context.Context, handle string, wf store.WorkspaceFile, content, workspaceTitle string) error {
	chunks := chunkFileDoc(content)
	if len(chunks) == 0 {
		return nil
	}
	inputs := make([]string, len(chunks))
	sizes := make([]int, len(chunks))
	for i, c := range chunks {
		inputs[i] = "title: " + workspaceTitle + " | path: " + wf.RelativePath + " | text: " + c
		sizes[i] = len(inputs[i])
	}
	var vecs [][]float32
	var err error
	for _, r := range batchUnitRanges(sizes) {
		batch, berr := v.emb.Embed(ctx, v.embModel, inputs[r[0]:r[1]])
		if berr != nil {
			err = berr
			break
		}
		vecs = append(vecs, batch...)
	}
	if err != nil {
		return fmt.Errorf("embed file: %w", err)
	}
	if len(vecs) != len(inputs) {
		return fmt.Errorf("embed file: %d vectors for %d chunks", len(vecs), len(inputs))
	}
	coll := v.collection(handle)
	if err := v.ensureCollection(ctx, coll, vecs[0]); err != nil {
		return err
	}
	pts := make([]qdrant.Point, len(chunks))
	for i, c := range chunks {
		pts[i] = qdrant.Point{
			ID:     filePointID(wf.ID, i),
			Vector: vecs[i],
			Payload: map[string]any{
				"kind":         "file",
				"workspace_id": wf.WorkspaceID,
				"path":         wf.RelativePath,
				"name":         wf.Name,
				"chunk":        i,
				"content":      c,
			},
		}
	}
	return v.qd.Upsert(ctx, coll, pts)
}

// The unit-kind labels (the design log's payload addition): how a file
// point maps back onto the file. A search hit lands on a UNIT, not just
// a file — the kind + coordinates (time window / page) ride the point's
// payload so the model can say "the 3:40-4:30 window of the podcast" or
// "the figure on page 12".
const (
	UnitTextChunk   = "text-chunk"
	UnitImage       = "image"
	UnitAudioWindow = "audio-window"
	UnitVideoFrames = "video-frames"
)

// IndexedUnit is one indexable unit of a file (the MULTIMODAL INGEST
// pipeline's output): the text to embed plus optional inline media (raw
// bytes — image bytes / 16 kHz mono WAV) and the unit's coordinates,
// which ride the point's payload. One unit -> one point.
type IndexedUnit struct {
	Text      string
	Media     [][]byte // nil = a text-only unit (N=1 image/audio; N≤29 video frames)
	Kind      string   // one of the Unit* constants
	MediaMIME string   // the MIME of every Media blob ("" = a text-only unit)
	StartSec  float64
	EndSec    float64
	Page      int
}

// embedBatchMaxBytes: the per-POST embed payload cap. The local
// embedder sidecar's HTTP layer rejects oversized bodies with a 413,
// and a whole file's units in ONE call is hundreds of MB for a long
// video (each 300 s audio window alone is ~13 MB of base64) — the
// observed "llama: 413 Payload Too Large" that left a 51-minute
// lecture permanently un-ingested. A batch stays at or under this; a
// unit LARGER than the cap rides alone (a unit is one embedding —
// unsplittable), which the sidecar must accept whole. A var so the
// tests can shrink it.
var embedBatchMaxBytes = 8 << 20

// unitWireBytes estimates one unit's share of an embed request (the
// media base64 + the text) for the batch cap.
func unitWireBytes(text string, media [][]byte) int {
	n := len(text)
	for _, c := range media {
		n += 4 * ((len(c) + 2) / 3) // base64 expansion
	}
	return n
}

// batchUnitRanges partitions unit indices into batches whose estimated
// payload stays at or under the cap; a unit over the cap is a batch of
// one. Order is preserved (each batch covers a contiguous unit range).
func batchUnitRanges(sizes []int) [][2]int {
	var ranges [][2]int
	start := 0
	total := 0
	for i, s := range sizes {
		if total > 0 && total+s > embedBatchMaxBytes {
			ranges = append(ranges, [2]int{start, i})
			start = i
			total = s
		} else {
			total += s
		}
	}
	if start < len(sizes) {
		ranges = append(ranges, [2]int{start, len(sizes)})
	}
	return ranges
}

// IndexUnits indexes one file's units (the multimodal ingest path):
// one point per unit, the payload carrying the unit's kind +
// coordinates (the IndexFile payload, plus unit/t0/t1/page). The
// document prefix rides each unit's text (the same family as
// IndexFile's input); a media-only unit carries the prefix as its whole
// text (the figure gets its document's identity in the unified
// embedding). Embedding: the units are batched under the payload cap
// (embedBatchMaxBytes — the sidecar 413), via the MediaEmbedder seam
// when any unit carries media (a backend without the seam is a hard
// error: a media unit would silently degrade to text), the plain text
// Embed otherwise. Point ids are row id + unit ordinal, so
// re-ingesting the same file overwrites the same points.
func (v *vectorIndex) IndexUnits(ctx context.Context, handle string, wf store.WorkspaceFile, units []IndexedUnit, workspaceTitle string) error {
	if len(units) == 0 {
		return nil
	}
	prefix := "title: " + workspaceTitle + " | path: " + wf.RelativePath + " | text: "
	barePrefix := strings.TrimSuffix(prefix, "text: ")
	anyMedia := false
	for _, u := range units {
		if len(u.Media) > 0 {
			anyMedia = true
			break
		}
	}
	var vecs [][]float32
	var err error
	if anyMedia {
		me, ok := v.emb.(provider.MediaEmbedder)
		if !ok {
			return fmt.Errorf("index units: units carry media but the embedder has no multimodal path")
		}
		pu := make([]provider.EmbedUnit, len(units))
		sizes := make([]int, len(units))
		for i, u := range units {
			text := u.Text
			if text == "" {
				text = barePrefix // a media-only unit: the prefix IS its text
			} else {
				text = prefix + text
			}
			pu[i] = provider.EmbedUnit{Text: text, Content: u.Media, MIME: u.MediaMIME}
			sizes[i] = unitWireBytes(text, u.Media)
		}
		for _, r := range batchUnitRanges(sizes) {
			batch, berr := me.EmbedUnits(ctx, v.embModel, pu[r[0]:r[1]])
			if berr != nil {
				err = berr
				break
			}
			vecs = append(vecs, batch...)
		}
	} else {
		texts := make([]string, len(units))
		sizes := make([]int, len(units))
		for i, u := range units {
			if u.Text == "" {
				texts[i] = barePrefix
			} else {
				texts[i] = prefix + u.Text
			}
			sizes[i] = len(texts[i])
		}
		for _, r := range batchUnitRanges(sizes) {
			batch, berr := v.emb.Embed(ctx, v.embModel, texts[r[0]:r[1]])
			if berr != nil {
				err = berr
				break
			}
			vecs = append(vecs, batch...)
		}
	}
	if err != nil {
		return fmt.Errorf("embed units: %w", err)
	}
	if len(vecs) != len(units) {
		return fmt.Errorf("embed units: %d vectors for %d units", len(vecs), len(units))
	}
	coll := v.collection(handle)
	if err := v.ensureCollection(ctx, coll, vecs[0]); err != nil {
		return err
	}
	pts := make([]qdrant.Point, len(units))
	for i, u := range units {
		payload := map[string]any{
			"kind":         "file",
			"workspace_id": wf.WorkspaceID,
			"path":         wf.RelativePath,
			"name":         wf.Name,
			"chunk":        i,
			"unit":         u.Kind,
		}
		if u.StartSec > 0 || u.EndSec > 0 {
			payload["t0"] = u.StartSec
			payload["t1"] = u.EndSec
		}
		if u.Page > 0 {
			payload["page"] = u.Page
		}
		if u.Text != "" {
			payload["content"] = u.Text
		}
		pts[i] = qdrant.Point{ID: filePointID(wf.ID, i), Vector: vecs[i], Payload: payload}
	}
	return v.qd.Upsert(ctx, coll, pts)
}

// DeleteFile removes one file's points (a re-ingest clears the stale
// chunk set first — a shrunken file would otherwise keep its old tail
// chunks; a deletion removes them for good). The payload match (kind +
// workspace + path) is exact: two workspaces can share a relative path.
func (v *vectorIndex) DeleteFile(ctx context.Context, handle, workspaceID, relPath string) error {
	if v.qd == nil {
		return nil
	}
	return v.qd.DeleteByFilter(ctx, v.collection(handle), map[string]string{
		"kind":         "file",
		"workspace_id": workspaceID,
		"path":         relPath,
	})
}

// DeleteWorkspaceFiles removes a whole workspace's points (the
// workspace-delete cascade — the P12 rows go via the FK, the points
// follow).
func (v *vectorIndex) DeleteWorkspaceFiles(ctx context.Context, handle, workspaceID string) error {
	if v.qd == nil {
		return nil
	}
	return v.qd.DeleteByFilter(ctx, v.collection(handle), map[string]string{
		"kind":         "file",
		"workspace_id": workspaceID,
	})
}

// SearchFiles is the file CONTENT leg: the query's nearest file-chunk
// points (all workspaces, or one when workspaceID != ""). The query is
// encoded like the conversation leg's (the search prefix) — file chunks
// are indexed as documents, the same family.
func (v *vectorIndex) SearchFiles(ctx context.Context, handle, query, workspaceID string, limit int) ([]FileHit, error) {
	must := map[string]string{"kind": "file"}
	if workspaceID != "" {
		must["workspace_id"] = workspaceID
	}
	vec, err := v.embedInputs(ctx, []string{queryPrefix + query})
	if err != nil {
		return nil, err
	}
	hits, err := v.qd.SearchFilter(ctx, v.collection(handle), vec, limit, must)
	if err != nil {
		return nil, err
	}
	out := make([]FileHit, 0, len(hits))
	for _, h := range hits {
		out = append(out, FileHit{
			WorkspaceID: str(h.Payload["workspace_id"]),
			Path:        str(h.Payload["path"]),
			Name:        str(h.Payload["name"]),
			Chunk:       int64to(h.Payload["chunk"]),
			Content:     str(h.Payload["content"]),
			Unit:        str(h.Payload["unit"]),
			T0:          float64to(h.Payload["t0"]),
			T1:          float64to(h.Payload["t1"]),
			Page:        int64to(h.Payload["page"]),
			Score:       h.Score,
		})
	}
	return out, nil
}

// chunkFileDoc splits file content into windows of at most
// fileEmbedRuneBudget runes. A window ends at the LAST markdown heading
// start (a line opening with "#") inside it when there is one (a clean
// seam — the next chunk starts at the heading); otherwise at the last
// whitespace (with fileEmbedOverlapRunes of overlap, so a mid-sentence
// boundary keeps context); otherwise a hard cut. Content that fits comes
// back as a single piece (the common path for docs at this budget).
func chunkFileDoc(content string) []string {
	rs := []rune(content)
	if len(rs) <= fileEmbedRuneBudget {
		if strings.TrimSpace(content) == "" {
			return nil
		}
		return []string{content}
	}
	var chunks []string
	for start := 0; start < len(rs); {
		end := start + fileEmbedRuneBudget
		if end > len(rs) {
			end = len(rs)
		}
		cut, nextStart := fileWindowCut(rs, start, end)
		chunks = append(chunks, string(rs[start:cut]))
		if nextStart <= start || nextStart >= len(rs) {
			break
		}
		start = nextStart
	}
	out := chunks[:0]
	for _, c := range chunks {
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}

// fileWindowCut finds where a window [start, end) ends: the last heading
// start inside (start, end] — the next window then starts exactly there
// (clean seam, no overlap) — else the last whitespace with the overlap
// backing up, else a hard cut at end.
func fileWindowCut(rs []rune, start, end int) (cut, nextStart int) {
	for i := end; i > start; i-- {
		if i < len(rs) && rs[i] == '#' && (i == 0 || rs[i-1] == '\n') {
			// An ATX heading start: a run of 1-6 '#' at line start,
			// followed by a space (or the very end of the content). The
			// run matters — "## " must not be mistaken for a level-1
			// heading with a '#' in its text, and 7+ '#' is not a
			// heading at all (it is code/prose).
			j := i
			for j < len(rs) && rs[j] == '#' {
				j++
			}
			if j-i <= 6 && (j >= len(rs) || rs[j] == ' ') {
				// The window ends before it; the next starts at it
				// (a clean seam, no overlap).
				return i, i
			}
		}
	}
	// No heading in the window: break at the last whitespace.
	for i := end - 1; i > start; i-- {
		if unicode.IsSpace(rs[i]) {
			cut = i
			nextStart = cut - fileEmbedOverlapRunes
			if nextStart <= start {
				nextStart = cut
			}
			return cut, nextStart
		}
	}
	return end, end
}

// chunkForEmbedding splits content into pieces of at most
// embedMaxRuneBudget runes, preferring a whitespace boundary (an
// unbreakable run is hard-cut). Content that already fits comes back as a
// single piece — the common path, byte-identical to pre-chunking behavior.
// The caller applies its prefix to each piece (a titled document keeps its
// title on every piece).
func chunkForEmbedding(content string) []string {
	if utf8.RuneCountInString(content) <= embedMaxRuneBudget {
		return []string{content}
	}
	rs := []rune(content)
	var chunks []string
	for start := 0; start < len(rs); {
		end := start + embedMaxRuneBudget
		if end > len(rs) {
			end = len(rs)
		}
		// Break at the last whitespace inside the window (the next chunk
		// then starts right at/after the space); none found: hard cut.
		cut := end
		for i := end - 1; i > start; i-- {
			if unicode.IsSpace(rs[i]) {
				cut = i
				break
			}
		}
		chunks = append(chunks, string(rs[start:cut]))
		start = cut
	}
	// Drop whitespace-only fragments (a window ending on a run of spaces
	// could otherwise yield a final " " chunk — nothing to embed).
	out := chunks[:0]
	for _, c := range chunks {
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}

// embedInputs embeds the inputs and returns ONE combined vector. A single
// input returns exactly what the embedder gave (the common path — behavior
// unchanged); multiple inputs (a chunked message or query) are averaged and
// L2-normalized, so a long input maps to the same single, unit-length point
// the rest of the corpus has (a mean of unit vectors is not unit-length, and
// cosine ranking needs it normalized back).
func (v *vectorIndex) embedInputs(ctx context.Context, inputs []string) ([]float32, error) {
	vecs, err := v.emb.Embed(ctx, v.embModel, inputs)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("embed: no vectors returned")
	}
	if len(vecs) == 1 {
		return vecs[0], nil
	}
	if len(vecs) != len(inputs) {
		return nil, fmt.Errorf("embed: %d vectors for %d inputs", len(vecs), len(inputs))
	}
	dim := len(vecs[0])
	avg := make([]float32, dim)
	for _, vec := range vecs {
		if len(vec) != dim {
			return nil, fmt.Errorf("embed: inconsistent vector dims (%d vs %d)", len(vec), dim)
		}
		for i := range vec {
			avg[i] += vec[i]
		}
	}
	for i := range avg {
		avg[i] /= float32(len(vecs))
	}
	norm := float32(0)
	for _, x := range avg {
		norm += x * x
	}
	if norm > 0 {
		inv := float32(1 / math.Sqrt(float64(norm)))
		for i := range avg {
			avg[i] *= inv
		}
	}
	return avg, nil
}

func (v *vectorIndex) ensureCollection(ctx context.Context, name string, vec []float32) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	dim := len(vec)
	if d, ok := v.collDim[name]; ok {
		dim = d
	} else {
		v.collDim[name] = dim
	}
	return v.qd.EnsureCollection(ctx, name, dim)
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// fnv64a is the FNV-1a 64-bit hash (the file point id's deterministic
// mapping — the standard library's, no crypto needed: the id only has to
// be stable for the same row+chunk, not collision-resistant).
func fnv64a(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func int64to(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}

func float64to(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

// logVectorIndexError is the single place index/search failures are logged
// (best-effort — see the package doc).
func logVectorIndexError(op string, err error) {
	log.Printf("vector index %s: %v", op, err)
}
