// Package qdrant is a thin REST client for the Qdrant vector database
// (the loopback sidecar the setup provisions; see setup/sidecar.go). It
// covers exactly what bevin needs: ensure a collection, upsert points,
// vector-search them, and delete them. No other Qdrant features (shards,
// aliases, snapshots, gRPC) are used.
//
// Point IDs are the SQLite message IDs (integer IDs are natively
// supported and returned verbatim on search — a string ID would be
// hashed by Qdrant and the mapping lost).
package qdrant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client talks to one Qdrant endpoint (loopback; no auth on the local
// sidecar).
type Client struct {
	BaseURL string // e.g. http://127.0.0.1:6333
	HTTP    *http.Client
}

// New builds a client for the endpoint. An empty BaseURL yields a nil
// client (vector search is unavailable — callers must treat a nil client
// as "off", not an error).
func New(baseURL string) *Client {
	if baseURL == "" {
		return nil
	}
	return &Client{BaseURL: baseURL, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Point is one vector + its payload.
type Point struct {
	ID      int64     // the point id: a SQLite message id, or a file chunk's deterministic hash (filePointID — always non-negative; Qdrant ids are unsigned)
	Vector  []float32 // the embedding (collection dim)
	Payload map[string]any
}

// Hit is one search result.
type Hit struct {
	ID      int64          `json:"id"`
	Score   float64        `json:"score"`
	Payload map[string]any `json:"payload"`
}

// EnsureCollection creates the collection (fixed dim, cosine) when it
// does not exist yet. Idempotent.
func (c *Client) EnsureCollection(ctx context.Context, name string, dim int) error {
	// GET /collections/{name} — 404 means create.
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/collections/"+name, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("qdrant: GET /collections/%s: %s", name, errorBody(resp))
	}
	ioClose(resp.Body)
	if resp.StatusCode == http.StatusOK {
		return nil
	}

	body, _ := json.Marshal(map[string]any{
		"vectors": map[string]any{"size": dim, "distance": "Cosine"},
	})
	// The current Qdrant API puts the collection name in the path.
	r, err = http.NewRequestWithContext(ctx, http.MethodPut, c.BaseURL+"/collections/"+name, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err = c.HTTP.Do(r)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("qdrant: create collection %s: %s", name, errorBody(resp))
	}
	ioClose(resp.Body)
	return nil
}

// Upsert inserts (or overwrites) the points. wait=true so the points are
// searchable immediately on return (small per-message batches; latency is
// negligible on the loopback sidecar).
func (c *Client) Upsert(ctx context.Context, name string, pts []Point) error {
	if len(pts) == 0 {
		return nil
	}
	out := make([]map[string]any, len(pts))
	for i, p := range pts {
		out[i] = map[string]any{"id": p.ID, "vector": p.Vector, "payload": p.Payload}
	}
	body, _ := json.Marshal(map[string]any{"points": out, "wait": true})
	r, err := http.NewRequestWithContext(ctx, http.MethodPut, c.BaseURL+"/collections/"+name+"/points", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("qdrant: upsert %s: %s", name, errorBody(resp))
	}
	ioClose(resp.Body)
	return nil
}

// DeletePoints removes the given points by id (wait=true so the delete is
// durable on return). The current Qdrant API takes the selector as the raw
// body — an id filter is {"filter":{"must":[{"has_id":[...]}]}} (the older
// top-level {"id": [...]} form was removed) — with wait as a query param.
// An empty id list is a no-op; a missing collection is a no-op, not an
// error (nothing to delete).
func (c *Client) DeletePoints(ctx context.Context, name string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	body, _ := json.Marshal(map[string]any{
		"filter": map[string]any{"must": []any{map[string]any{"has_id": ids}}},
	})
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/collections/"+name+"/points/delete?wait=true", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		ioClose(resp.Body)
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("qdrant: delete points %s: %s", name, errorBody(resp))
	}
	ioClose(resp.Body)
	return nil
}

// Search returns the limit nearest vectors (cosine, as the collection is
// created) with their payloads.
func (c *Client) Search(ctx context.Context, name string, vector []float32, limit int) ([]Hit, error) {
	return c.SearchFilterEx(ctx, name, vector, limit, nil, nil)
}

// SearchFilter is Search with an optional payload filter: exact-match
// equality on the given payload keys (a Qdrant "must" match). must == nil
// (or empty) is an unfiltered search.
func (c *Client) SearchFilter(ctx context.Context, name string, vector []float32, limit int, must map[string]string) ([]Hit, error) {
	return c.SearchFilterEx(ctx, name, vector, limit, must, nil)
}

// SearchFilterEx is Search with both filter directions: must (exact-match
// equality, a Qdrant "must") and mustNot (exact-match exclusion, a Qdrant
// "must_not" — e.g. the relevance nudge's conversation leg keeps the
// running conversation's own points out of the global search). Both nil
// (or empty) is an unfiltered search.
func (c *Client) SearchFilterEx(ctx context.Context, name string, vector []float32, limit int, must, mustNot map[string]string) ([]Hit, error) {
	if limit <= 0 {
		limit = 10
	}
	req := map[string]any{
		"vector": vector, "limit": limit, "with_payload": true,
	}
	if len(must) > 0 || len(mustNot) > 0 {
		cond := map[string]any{}
		if len(must) > 0 {
			cond["must"] = matchEntries(must)
		}
		if len(mustNot) > 0 {
			cond["must_not"] = matchEntries(mustNot)
		}
		req["filter"] = cond
	}
	body, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/collections/"+name+"/points/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// The collection does not exist yet (nothing indexed) — no hits,
		// not an error.
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qdrant: search %s: %s", name, errorBody(resp))
	}
	var sr struct {
		Result []Hit `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return nil, err
	}
	return sr.Result, nil
}

// Count returns the number of points in the collection, optionally
// restricted by the same must/mustNot payload filters as SearchFilterEx.
// The conversation leg's total: that leg ranks the whole corpus (floor 0),
// so "how many results" is the number of points it ranks. A missing
// collection is zero, not an error (nothing indexed yet).
func (c *Client) Count(ctx context.Context, name string, must, mustNot map[string]string) (int, error) {
	req := map[string]any{"count_only": true}
	if len(must) > 0 || len(mustNot) > 0 {
		cond := map[string]any{}
		if len(must) > 0 {
			cond["must"] = matchEntries(must)
		}
		if len(mustNot) > 0 {
			cond["must_not"] = matchEntries(mustNot)
		}
		req["filter"] = cond
	}
	body, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/collections/"+name+"/points/count", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("qdrant: count %s: %s", name, errorBody(resp))
	}
	var cr struct {
		Result struct {
			Count int `json:"count"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return 0, err
	}
	return cr.Result.Count, nil
}

// DeleteByFilter removes the points whose payload matches every key in
// must (exact-match equality — the file ingestion's delete paths: a
// re-ingested file's stale chunk points, a deleted file's, a deleted
// workspace's). An empty filter is a no-op; a missing collection is a
// no-op, not an error (nothing to delete).
func (c *Client) DeleteByFilter(ctx context.Context, name string, must map[string]string) error {
	if len(must) == 0 {
		return nil
	}
	body, _ := json.Marshal(map[string]any{
		"filter": map[string]any{"must": matchEntries(must)},
	})
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/collections/"+name+"/points/delete?wait=true", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		ioClose(resp.Body)
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("qdrant: delete by filter %s: %s", name, errorBody(resp))
	}
	ioClose(resp.Body)
	return nil
}

// matchEntries renders the payload-key equality matches (one Qdrant
// "match" entry per key) shared by the search and delete filters.
func matchEntries(kv map[string]string) []map[string]any {
	entries := make([]map[string]any, 0, len(kv))
	for k, v := range kv {
		entries = append(entries, map[string]any{
			"key":   k,
			"match": map[string]any{"value": v},
		})
	}
	return entries
}

func ioClose(b interface{ Close() error }) { _ = b.Close() }

// errorBody renders a non-OK response for error reporting: the status
// line plus a short excerpt of the body. Qdrant carries the real reason
// for a rejection in the body (a 400 says WHICH validation failed —
// the status line alone is unhelpful), so it belongs in the log line.
// The excerpt is capped; the body is closed (a second close by a
// deferred Close is a harmless no-op).
func errorBody(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	ioClose(resp.Body)
	if len(b) == 0 {
		return resp.Status
	}
	return fmt.Sprintf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
}
