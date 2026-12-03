package qdrant

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestEnsureCollection — a 404 creates the collection (cosine, the given
// dim); a 200 does not; any other status is an error.
func TestEnsureCollection(t *testing.T) {
	var exists bool
	var createBody map[string]any
	var creates int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/collections/c1":
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":{"error":"Not found: collection 'c1' does not exist"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"result":{"status":"green"}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/collections/c1":
			creates++
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &createBody)
			exists = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"result":true}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := context.Background()

	// First call: 404 -> create.
	if err := c.EnsureCollection(ctx, "c1", 512); err != nil {
		t.Fatal(err)
	}
	if creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}
	v := createBody["vectors"].(map[string]any)
	if v["size"] != float64(512) || v["distance"] != "Cosine" {
		t.Fatalf("create body = %v, want 512-dim Cosine", createBody)
	}
	// Second call: exists -> no create.
	if err := c.EnsureCollection(ctx, "c1", 512); err != nil {
		t.Fatal(err)
	}
	if creates != 1 {
		t.Fatalf("creates = %d after idempotent call, want 1", creates)
	}
}

// TestUpsertAndSearch — the upsert body carries id/vector/payload +
// wait=true; the search body carries the vector + limit + with_payload and
// the response maps back to hits (id, score, payload). A search against a
// missing collection is an empty result, not an error.
func TestUpsertAndSearch(t *testing.T) {
	var upsertBody map[string]any
	var searchBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/collections/c1/points":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &upsertBody)
			_, _ = w.Write([]byte(`{"result":{"status":"acknowledged"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/collections/c1/points/search":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &searchBody)
			_, _ = w.Write([]byte(`{"result":[{"id":7,"score":0.91,"payload":{"conversation_id":"cv1","content":"the cat sat"}}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/collections/nope/points/search":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":{"error":"not found"}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := context.Background()

	if err := c.Upsert(ctx, "c1", []Point{{ID: 7, Vector: []float32{0.1, 0.2, 0.3}, Payload: map[string]any{"conversation_id": "cv1", "content": "the cat sat"}}}); err != nil {
		t.Fatal(err)
	}
	pts := upsertBody["points"].([]any)
	if len(pts) != 1 {
		t.Fatalf("points = %v", pts)
	}
	p0 := pts[0].(map[string]any)
	if p0["id"] != float64(7) {
		t.Fatalf("point id = %v, want 7 (the message id)", p0["id"])
	}
	if upsertBody["wait"] != true {
		t.Fatalf("wait = %v, want true (points must be searchable on return)", upsertBody["wait"])
	}
	if p0["payload"].(map[string]any)["conversation_id"] != "cv1" {
		t.Fatalf("payload = %v", p0["payload"])
	}

	hits, err := c.Search(ctx, "c1", []float32{0.9, 0.1, 0.1}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != 7 || hits[0].Score != 0.91 {
		t.Fatalf("hits = %+v", hits)
	}
	if hits[0].Payload["content"] != "the cat sat" {
		t.Fatalf("hit payload = %v", hits[0].Payload)
	}
	if searchBody["limit"] != float64(5) || searchBody["with_payload"] != true {
		t.Fatalf("search body = %v", searchBody)
	}

	// Missing collection: empty, not an error.
	hits, err = c.Search(ctx, "nope", []float32{0.1}, 3)
	if err != nil {
		t.Fatalf("search on missing collection = %v, want nil", err)
	}
	if len(hits) != 0 {
		t.Fatalf("hits on missing collection = %v, want none", hits)
	}
}

// TestDeletePoints — the delete is a POST to /collections/{name}/points/
// delete with wait=true as a query param and the id filter as the raw body
// (the current Qdrant form: {"filter":{"must":[{"has_id":[...]}]}}); an
// empty id list sends nothing; a missing collection (404) is a no-op.
func TestDeletePoints(t *testing.T) {
	var deleteBody map[string]any
	var deleteQuery string
	var deletes, requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method == http.MethodPost && r.URL.Path == "/collections/c1/points/delete" {
			deletes++
			deleteQuery = r.URL.RawQuery
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &deleteBody)
			_, _ = w.Write([]byte(`{"result":{"status":"completed"}}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/collections/nope/points/delete" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":{"error":"not found"}}`))
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := context.Background()

	// Empty id list: no request at all.
	if err := c.DeletePoints(ctx, "c1", nil); err != nil {
		t.Fatal(err)
	}
	if requests != 0 {
		t.Fatalf("requests for empty id list = %d, want 0", requests)
	}

	if err := c.DeletePoints(ctx, "c1", []int64{901, 902}); err != nil {
		t.Fatal(err)
	}
	if deletes != 1 {
		t.Fatalf("deletes = %d, want 1", deletes)
	}
	if deleteQuery != "wait=true" {
		t.Fatalf("query = %q, want wait=true (durable on return)", deleteQuery)
	}
	filter, ok := deleteBody["filter"].(map[string]any)
	if !ok {
		t.Fatalf("delete body missing filter: %v", deleteBody)
	}
	must, ok := filter["must"].([]any)
	if !ok || len(must) != 1 {
		t.Fatalf("filter.must = %v, want one condition", filter)
	}
	cond, ok := must[0].(map[string]any)
	if !ok {
		t.Fatalf("condition = %v", must[0])
	}
	ids, ok := cond["has_id"].([]any)
	if !ok || len(ids) != 2 || ids[0] != float64(901) || ids[1] != float64(902) {
		t.Fatalf("condition = %v, want has_id [901 902] (the message ids)", cond)
	}

	// Missing collection: no error.
	if err := c.DeletePoints(ctx, "nope", []int64{1}); err != nil {
		t.Fatalf("delete on missing collection = %v, want nil", err)
	}
}

// TestUpsertErrorCarriesBody — a non-200 upsert reports the RESPONSE
// BODY, not just the status line. Qdrant's 400s carry the actual
// rejection reason in the body (which point id / which field failed
// validation) — the status line alone leaves the log line useless
// ("400 Bad Request" with no reason was a real debugging dead end).
func TestUpsertErrorCarriesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/collections/c1/points" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":{"error":"Point id -5 is not a valid point ID, valid values are either an unsigned integer or a UUID","operation_id":0},"time":0.0001}`))
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := New(srv.URL)
	err := c.Upsert(context.Background(), "c1", []Point{{ID: 1, Vector: []float32{0.1}, Payload: map[string]any{"kind": "file"}}})
	if err == nil {
		t.Fatal("upsert = nil error, want the 400")
	}
	for _, want := range []string{"400", "not a valid point ID"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q (the response body must ride the error)", err.Error(), want)
		}
	}
}

// TestUpsertFileSizedID — a file chunk's point id (a large positive
// int64 from filePointID) rides the wire as an EXACT unsigned decimal.
// Qdrant's NumId is a u64 (a negative number is a 400), and ids above
// 2^53 would be silently rounded if the value ever transited a float64
// — so the body is checked via json.Number, not float64.
func TestUpsertFileSizedID(t *testing.T) {
	var rawBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/collections/c1/points" {
			rawBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"result":{"status":"acknowledged"}}`))
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	id := int64(5000000000000000001) // > 2^53: a float64 would round
	c := New(srv.URL)
	if err := c.Upsert(context.Background(), "c1", []Point{{ID: id, Vector: []float32{0.1}, Payload: map[string]any{"kind": "file"}}}); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Points []struct {
			ID json.Number `json:"id"`
		} `json:"points"`
	}
	if err := json.Unmarshal(rawBody, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Points[0].ID.String(); got != "5000000000000000001" {
		t.Fatalf("wire id = %s, want 5000000000000000001 (exact unsigned decimal)", got)
	}
}

// TestNewEmpty — a blank endpoint yields a nil client (vector search is
// "off", never an error path).
func TestNewEmpty(t *testing.T) {
	if New("") != nil {
		t.Fatal("New(\"\") must return nil")
	}
}

// TestSearchFilter — the payload-filtered search: the conversation scope's
// wire form. must == nil sends NO filter key (behavior identical to the
// pre-filter Search); a non-empty must sends {"filter":{"must":[...]}} with
// one exact-match condition per key.
func TestSearchFilter(t *testing.T) {
	var searchBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/collections/c1/points/search":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &searchBody)
			_, _ = w.Write([]byte(`{"result":[{"id":7,"score":0.9,"payload":{"conversation_id":"cv1"}}]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := context.Background()
	vec := []float32{0.9, 0.1, 0.1}

	// Unfiltered: no filter key in the body at all.
	if _, err := c.SearchFilter(ctx, "c1", vec, 5, nil); err != nil {
		t.Fatal(err)
	}
	if _, has := searchBody["filter"]; has {
		t.Fatalf("unfiltered search body carries a filter: %v", searchBody)
	}

	// Filtered: one must condition per key, exact-match values.
	if _, err := c.SearchFilter(ctx, "c1", vec, 5, map[string]string{"conversation_id": "cv1"}); err != nil {
		t.Fatal(err)
	}
	filter, ok := searchBody["filter"].(map[string]any)
	if !ok {
		t.Fatalf("filtered search body missing filter: %v", searchBody)
	}
	must, ok := filter["must"].([]any)
	if !ok || len(must) != 1 {
		t.Fatalf("filter.must = %v, want one condition", filter)
	}
	cond, ok := must[0].(map[string]any)
	if !ok {
		t.Fatalf("condition = %v", must[0])
	}
	if cond["key"] != "conversation_id" {
		t.Fatalf("condition key = %v, want conversation_id", cond["key"])
	}
	match, ok := cond["match"].(map[string]any)
	if !ok || match["value"] != "cv1" {
		t.Fatalf("condition match = %v, want {value: cv1}", cond["match"])
	}
}
