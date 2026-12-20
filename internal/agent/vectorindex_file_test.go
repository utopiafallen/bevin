package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/qdrant"
	"github.com/utopiafallen/bevin/internal/store"
)

// recordingEmbedder captures every input it embeds (the file-layer tests
// assert the document prefix rides each chunk's input).
type recordingEmbedder struct {
	mu     sync.Mutex
	inputs []string
}

func (e *recordingEmbedder) Name() string { return "rec" }
func (e *recordingEmbedder) Chat(ctx context.Context, model string, req provider.ChatRequest) (*provider.Result, error) {
	return nil, nil
}
func (e *recordingEmbedder) Stream(ctx context.Context, model string, req provider.ChatRequest, emit func(provider.Chunk) error) (*provider.Result, error) {
	return nil, nil
}
func (e *recordingEmbedder) Models(ctx context.Context) ([]provider.ModelInfo, error) {
	return nil, nil
}
func (e *recordingEmbedder) Embed(_ context.Context, _ string, inputs []string) ([][]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.inputs = append(e.inputs, inputs...)
	out := make([][]float32, len(inputs))
	for i := range out {
		out[i] = []float32{0.25, 0.75}
	}
	return out, nil
}
func (e *recordingEmbedder) seen() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.inputs...)
}

// qdrantFileFake is a recording Qdrant: it stores upserted points,
// records delete filters, and serves canned search hits — applying the
// request's must/must_not payload filters (exact-match equality), the
// same semantics Qdrant uses.
type qdrantFileFake struct {
	t  *testing.T
	mu sync.Mutex
	// coll is the collection name the fake serves (default
	// "user_alice"; the nudge tests use the agent's real handle).
	coll   string
	points []qdrant.Point
	// deleted filters, in order (the request's must map per delete call).
	deleted []map[string]string
	// deletedIDs: the point ids removed by has_id deletes (the
	// conversation sweep) — the fake is STATEFUL for them: the points
	// leave f.points, so a later search sees the deletion (the
	// conversation-delete contract: search must not find the removed
	// conversation).
	deletedIDs []int64
	// searches: the filter per search call (nil when unfiltered).
	searches [][]filterCond
	canned   []qdrant.Hit
}

type filterCond struct {
	must    map[string]string
	mustNot map[string]string
}

func (f *qdrantFileFake) Server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		coll := f.coll
		if coll == "" {
			coll = "user_alice"
		}
		root := "/collections/" + coll
		switch {
		case r.Method == http.MethodGet && r.URL.Path == root:
			w.WriteHeader(http.StatusOK)
			ioJSON(w, map[string]any{"status": "green"})
		case r.Method == http.MethodPut && r.URL.Path == root+"/points":
			// The id is a json.Number: float64 only has a 53-bit mantissa
			// and a 64-bit point id (the filePointID hash space) would
			// lose precision through a float decode.
			var body struct {
				Points []struct {
					ID      json.Number    `json:"id"`
					Vector  []float32      `json:"vector"`
					Payload map[string]any `json:"payload"`
				} `json:"points"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				f.t.Errorf("bad upsert body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			for _, p := range body.Points {
				id, err := p.ID.Int64()
				if err != nil {
					f.t.Errorf("bad point id %q: %v", p.ID, err)
					w.WriteHeader(http.StatusBadRequest)
					f.mu.Unlock()
					return
				}
				f.points = append(f.points, qdrant.Point{ID: id, Vector: p.Vector, Payload: p.Payload})
			}
			f.mu.Unlock()
			ioJSON(w, map[string]any{"result": map[string]any{"status": "completed"}})
		case r.Method == http.MethodPost && r.URL.Path == root+"/points/search":
			var body struct {
				Filter struct {
					Must    []matchEntry `json:"must"`
					MustNot []matchEntry `json:"must_not"`
				} `json:"filter"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			cond := filterCond{must: map[string]string{}, mustNot: map[string]string{}}
			for _, m := range body.Filter.Must {
				cond.must[m.Key] = str(m.Match["value"])
			}
			for _, m := range body.Filter.MustNot {
				cond.mustNot[m.Key] = str(m.Match["value"])
			}
			f.mu.Lock()
			if len(cond.must) > 0 || len(cond.mustNot) > 0 {
				f.searches = append(f.searches, []filterCond{cond})
			}
			// Canned hits (the file-layer tests) win; otherwise the
			// search is served from the LIVE points — a search after a
			// has_id delete must see the deletion (the conversation
			// sweep's contract).
			source := f.canned
			if len(source) == 0 {
				source = make([]qdrant.Hit, 0, len(f.points))
				for _, p := range f.points {
					source = append(source, qdrant.Hit{ID: p.ID, Score: 0.9, Payload: p.Payload})
				}
			}
			out := make([]qdrant.Hit, 0, len(source))
			for _, h := range source {
				ok := true
				for k, v := range cond.must {
					if str(h.Payload[k]) != v {
						ok = false
						break
					}
				}
				for k, v := range cond.mustNot {
					if str(h.Payload[k]) == v {
						ok = false
						break
					}
				}
				if ok {
					out = append(out, h)
				}
			}
			f.mu.Unlock()
			ioJSON(w, map[string]any{"result": out})
		case r.Method == http.MethodPost && r.URL.Path == root+"/points/delete":
			var body struct {
				Filter struct {
					Must []matchEntry `json:"must"`
				} `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				f.t.Errorf("bad delete body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			must := map[string]string{}
			for _, m := range body.Filter.Must {
				if m.Key != "" {
					must[m.Key] = str(m.Match["value"])
				}
				for _, idn := range m.HasID {
					if id, err := idn.Int64(); err == nil {
						must[fmt.Sprintf("has_id:%d", id)] = "x"
					}
				}
			}
			f.mu.Lock()
			f.deleted = append(f.deleted, must)
			// Stateful: both delete forms remove the points (Qdrant
			// semantics — wait=true, durable on return). has_id by the
			// point id (the conversation sweep at delete time),
			// key/match by payload (the orphan sweep at search time, the
			// file deletes).
			seen := map[int64]bool{}
			payloadKeys := map[string]string{}
			for k := range must {
				var id int64
				if _, err := fmt.Sscanf(k, "has_id:%d", &id); err == nil {
					seen[id] = true
					continue
				}
				payloadKeys[k] = must[k]
			}
			kept := f.points[:0]
			for _, p := range f.points {
				if seen[p.ID] {
					f.deletedIDs = append(f.deletedIDs, p.ID)
					continue
				}
				match := len(payloadKeys) > 0
				for k, v := range payloadKeys {
					if str(p.Payload[k]) != v {
						match = false
						break
					}
				}
				if match {
					f.deletedIDs = append(f.deletedIDs, p.ID)
					continue
				}
				kept = append(kept, p)
			}
			f.points = kept
			f.mu.Unlock()
			ioJSON(w, map[string]any{"result": map[string]any{"status": "completed"}})
		case r.Method == http.MethodPost && r.URL.Path == root+"/points/count":
			var body struct {
				CountOnly bool `json:"count_only"`
				Filter    struct {
					Must    []matchEntry `json:"must"`
					MustNot []matchEntry `json:"must_not"`
				} `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				f.t.Errorf("bad count body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cond := filterCond{must: map[string]string{}, mustNot: map[string]string{}}
			for _, m := range body.Filter.Must {
				cond.must[m.Key] = str(m.Match["value"])
			}
			for _, m := range body.Filter.MustNot {
				cond.mustNot[m.Key] = str(m.Match["value"])
			}
			f.mu.Lock()
			n := 0
			for _, p := range f.points {
				ok := true
				for k, v := range cond.must {
					if str(p.Payload[k]) != v {
						ok = false
						break
					}
				}
				for k, v := range cond.mustNot {
					if str(p.Payload[k]) == v {
						ok = false
						break
					}
				}
				if ok {
					n++
				}
			}
			f.mu.Unlock()
			ioJSON(w, map[string]any{"result": map[string]any{"count": n}})
		default:
			f.t.Errorf("unexpected qdrant request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
}

type matchEntry struct {
	Key   string         `json:"key"`
	Match map[string]any `json:"match"`
	// HasID is the id-form delete ({"has_id": [...]}): the conversation
	// point sweep (point ids ARE the message ids).
	HasID []json.Number `json:"has_id"`
}

func ioJSON(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

func (f *qdrantFileFake) vi() *vectorIndex {
	srv := f.Server()
	f.t.Cleanup(srv.Close)
	emb := &recordingEmbedder{}
	return &vectorIndex{emb: emb, embModel: "emb", qd: qdrant.New(srv.URL), collDim: map[string]int{}}
}

// IndexFile: the chunks carry the document prefix on their embed inputs,
// the points carry the file identity payload + the chunk text, and the
// ids are the deterministic filePointID(rowID, chunk).
func TestIndexFileChunksAndPayloads(t *testing.T) {
	f := &qdrantFileFake{t: t}
	vi := f.vi()
	ctx := context.Background()
	doc := "alpha\n\nbeta\n\ngamma"
	wf := store.WorkspaceFile{
		ID: 42, WorkspaceID: "ws1", RelativePath: "notes/a.md", Name: "a.md",
	}
	if err := vi.IndexFile(ctx, "alice", wf, doc, "Deploy Docs"); err != nil {
		t.Fatalf("IndexFile: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.points) != 1 {
		t.Fatalf("upserted %d points, want 1 (a single short chunk)", len(f.points))
	}
	p := f.points[0]
	if p.ID != filePointID(42, 0) {
		t.Fatalf("point id = %d, want filePointID(42,0)=%d", p.ID, filePointID(42, 0))
	}
	if p.Payload["kind"] != "file" || p.Payload["workspace_id"] != "ws1" || p.Payload["path"] != "notes/a.md" || p.Payload["name"] != "a.md" {
		t.Fatalf("payload identity wrong: %v", p.Payload)
	}
	if p.Payload["chunk"] != float64(0) && p.Payload["chunk"] != 0 {
		t.Fatalf("payload chunk = %v, want 0", p.Payload["chunk"])
	}
	if p.Payload["content"] != doc {
		t.Fatalf("payload content = %q, want the full short doc", p.Payload["content"])
	}
}

// A multi-chunk file: every chunk is embedded with the title + path
// prefix, and the chunk payloads are numbered in order.
func TestIndexFileMultiChunkPrefix(t *testing.T) {
	f := &qdrantFileFake{t: t}
	vi := f.vi()
	emb := vi.emb.(*recordingEmbedder)
	ctx := context.Background()
	// 3 sections sized to exact budget boundaries → 2 heading-seam
	// chunks (+ a possible overlap tail).
	doc := docWithSections(2, 8174)
	wf := store.WorkspaceFile{ID: 7, WorkspaceID: "ws9", RelativePath: "docs/runbook.md", Name: "runbook.md"}
	if err := vi.IndexFile(ctx, "alice", wf, doc, "Deploy Docs"); err != nil {
		t.Fatalf("IndexFile: %v", err)
	}
	f.mu.Lock()
	pts := append([]qdrant.Point(nil), f.points...)
	f.mu.Unlock()
	if len(pts) < 2 {
		t.Fatalf("upserted %d points, want >= 2 chunks", len(pts))
	}
	seen := emb.seen()
	if len(seen) != len(pts) {
		t.Fatalf("%d embed inputs for %d chunks", len(seen), len(pts))
	}
	for i, p := range pts {
		want := "title: Deploy Docs | path: docs/runbook.md | text: " + p.Payload["content"].(string)
		if seen[i] != want {
			t.Fatalf("embed input %d = %q…, want the title+path prefix over chunk %d", i, seen[i][:60], i)
		}
		if p.ID != filePointID(7, i) {
			t.Fatalf("chunk %d point id = %d, want filePointID(7,%d)", i, p.ID, i)
		}
	}
}

// DeleteFile / DeleteWorkspaceFiles: the delete filter is the exact
// identity match (kind + workspace + path) — a shrunken file's stale
// tail chunks, a deleted workspace's points.
func TestDeleteFileFilter(t *testing.T) {
	f := &qdrantFileFake{t: t}
	vi := f.vi()
	ctx := context.Background()
	if err := vi.DeleteFile(ctx, "alice", "ws1", "notes/a.md"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if err := vi.DeleteWorkspaceFiles(ctx, "alice", "ws1"); err != nil {
		t.Fatalf("DeleteWorkspaceFiles: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 2 {
		t.Fatalf("%d delete calls, want 2", len(f.deleted))
	}
	d0 := f.deleted[0]
	if d0["kind"] != "file" || d0["workspace_id"] != "ws1" || d0["path"] != "notes/a.md" || len(d0) != 3 {
		t.Fatalf("DeleteFile filter = %v, want kind+workspace+path", d0)
	}
	d1 := f.deleted[1]
	if d1["kind"] != "file" || d1["workspace_id"] != "ws1" || len(d1) != 2 {
		t.Fatalf("DeleteWorkspaceFiles filter = %v, want kind+workspace (no path)", d1)
	}
}

// SearchFiles: the file CONTENT leg — the query is encoded with the
// search prefix, the request filters kind=file (+ the workspace when
// scoped), and the hits come back as FileHits.
func TestSearchFilesFilterAndHits(t *testing.T) {
	f := &qdrantFileFake{t: t}
	f.canned = []qdrant.Hit{
		{ID: 100, Score: 0.9, Payload: map[string]any{"kind": "file", "workspace_id": "ws1", "path": "a.md", "name": "a.md", "chunk": float64(1), "content": "chunk text"}},
		{ID: 200, Score: 0.8, Payload: map[string]any{"kind": "file", "workspace_id": "ws2", "path": "b.md", "name": "b.md", "chunk": float64(0), "content": "other"}},
		{ID: 300, Score: 0.7, Payload: map[string]any{"kind": "message", "conversation_id": "c1", "content": "a message point"}},
	}
	vi := f.vi()
	ctx := context.Background()
	hits, err := vi.SearchFiles(ctx, "alice", "the deployment procedure", "ws1", 10)
	if err != nil {
		t.Fatalf("SearchFiles: %v", err)
	}
	if len(hits) != 1 || hits[0].Path != "a.md" || hits[0].WorkspaceID != "ws1" || hits[0].Chunk != 1 || hits[0].Score != 0.9 {
		t.Fatalf("hits = %+v, want the one ws1 file hit", hits)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.searches) != 1 {
		t.Fatalf("%d filtered searches, want 1", len(f.searches))
	}
	must := f.searches[0][0].must
	if must["kind"] != "file" || must["workspace_id"] != "ws1" || len(must) != 2 {
		t.Fatalf("unscoped-then-scoped filter = %v, want kind+workspace", must)
	}
	// The message-kind canned hit was filtered OUT by kind=file (the
	// fake applies the filter; so must Qdrant).
	for _, h := range hits {
		if h.WorkspaceID != "ws1" {
			t.Fatalf("a non-ws1 hit slipped through the scoped filter: %+v", h)
		}
	}
}

// SearchFilterEx: must AND mustNot ride one request — the nudge's
// conversation leg (all of the user's points, except the running
// conversation's).
func TestSearchFilterExMustNot(t *testing.T) {
	f := &qdrantFileFake{t: t}
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.9, Payload: map[string]any{"kind": "message", "conversation_id": "c1", "seq": float64(3), "role": "user", "content": "in this conversation", "created_at": "t1"}},
		{ID: 2, Score: 0.8, Payload: map[string]any{"kind": "message", "conversation_id": "c2", "seq": float64(9), "role": "user", "content": "in another", "created_at": "t2"}},
	}
	vi := f.vi()
	ctx := context.Background()
	hits, err := vi.SearchFilterEx(ctx, "alice", "query", 10,
		map[string]string{"kind": "message"},
		map[string]string{"conversation_id": "c1"})
	if err != nil {
		t.Fatalf("SearchFilterEx: %v", err)
	}
	if len(hits) != 1 || hits[0].ConversationID != "c2" {
		t.Fatalf("hits = %+v, want only the c2 point (c1 excluded by mustNot)", hits)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.searches) != 1 {
		t.Fatalf("%d filtered searches, want 1", len(f.searches))
	}
	cond := f.searches[0][0]
	if cond.must["kind"] != "message" {
		t.Fatalf("must = %v, want kind=message", cond.must)
	}
	if cond.mustNot["conversation_id"] != "c1" {
		t.Fatalf("mustNot = %v, want conversation_id=c1", cond.mustNot)
	}
}

// The file point id must never collide with the message point ids in the
// same collection: message ids are small rowids, filePointID is a 64-bit
// hash. (A direct property check lives in filechunk_test.go; here the
// upserted file point sits alongside a message-shaped id with no clash.)
func TestFilePointNoMessageCollision(t *testing.T) {
	f := &qdrantFileFake{t: t}
	vi := f.vi()
	ctx := context.Background()
	wf := store.WorkspaceFile{ID: 1, WorkspaceID: "w", RelativePath: "a.md", Name: "a.md"}
	if err := vi.IndexFile(ctx, "alice", wf, "hello", "W"); err != nil {
		t.Fatalf("IndexFile: %v", err)
	}
	msg := store.Message{ID: 1, ConversationID: "c", Seq: 1, Role: roleUser, Content: "hi", CreatedAt: "t"}
	if err := vi.IndexMessage(ctx, "alice", msg, "C"); err != nil {
		t.Fatalf("IndexMessage: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.points) != 2 {
		t.Fatalf("upserted %d points, want 2", len(f.points))
	}
	if f.points[0].ID == f.points[1].ID {
		t.Fatalf("file point and message point share id %d", f.points[0].ID)
	}
}
