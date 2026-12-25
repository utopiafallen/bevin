package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestServeHTTPGzipJSON — JSON responses gzip when the client accepts
// it (a full /messages payload is megabytes of text); without the
// header the body stays plain, so existing callers/tests are unaffected.
func TestServeHTTPGzipJSON(t *testing.T) {
	a, _, _ := twoModelApp(t)

	get := func(acceptEncoding string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := newRequestAs(http.MethodGet, "/api/conversations", "tok-bob", nil)
		if acceptEncoding != "" {
			r.Header.Set("Accept-Encoding", acceptEncoding)
		}
		a.ServeHTTP(rec, r)
		return rec
	}

	t.Run("gzip_when_accepted", func(t *testing.T) {
		rec := get("gzip, deflate, br")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := io.ReadAll(zr)
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Conversations []json.RawMessage `json:"conversations"`
		}
		if err := json.Unmarshal(plain, &d); err != nil {
			t.Fatalf("decompressed body is not the JSON list: %v (%s)", err, plain)
		}
	})

	t.Run("plain_without_accept_encoding", func(t *testing.T) {
		rec := get("")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("Content-Encoding = %q, want none", got)
		}
		var d struct {
			Conversations []json.RawMessage `json:"conversations"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatalf("plain body is not the JSON list: %v", err)
		}
	})
}
