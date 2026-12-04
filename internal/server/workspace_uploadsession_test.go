package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// rawPartRequest builds a raw-body part request (the session upload's
// shape — plain bytes, not multipart).
func rawPartRequest(t *testing.T, url string, body []byte) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/octet-stream")
	r.AddCookie(&http.Cookie{Name: "bevin_session", Value: "tok-bob"})
	return r
}

// sessionInit begins a session upload through the API and returns the
// upload id (fails the test on a non-200).
func sessionInit(t *testing.T, a *App, wsID, name, dir string, size int64) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces/"+wsID+"/files/upload", "tok-bob", map[string]any{"name": name, "path": dir, "size": size}))
	if w.Code != http.StatusOK {
		t.Fatalf("init code = %d body=%s, want 200", w.Code, w.Body.String())
	}
	var res struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.UploadID == "" {
		t.Fatalf("init response: %s", w.Body.String())
	}
	return res.UploadID
}

// sessionSendParts uploads every part of content through the API and
// returns the last part's response.
func sessionSendParts(t *testing.T, a *App, wsID, uploadID string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var last *httptest.ResponseRecorder
	for i := 0; i*int(wsUploadPartMax) < len(content); i++ {
		start := i * int(wsUploadPartMax)
		end := start + int(wsUploadPartMax)
		if end > len(content) {
			end = len(content)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id="+uploadID+"&part="+strconv.Itoa(i), content[start:end]))
		if w.Code != http.StatusOK {
			t.Fatalf("part %d code = %d body=%s, want 200", i, w.Code, w.Body.String())
		}
		last = w
	}
	return last
}

func sessionFinalize(t *testing.T, a *App, wsID, uploadID string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces/"+wsID+"/files/upload/finalize?upload_id="+uploadID, "tok-bob", nil))
	return w
}

// TestUploadSessionHappyPath — init -> parts -> finalize lands the exact
// bytes (a multi-part file with distinct per-part content), the P12 row
// (source=user, kind per the registry), and the refreshed workspace size;
// the session's dir is gone afterwards.
func TestUploadSessionHappyPath(t *testing.T) {
	a, _, _ := twoModelApp(t)
	oldPart := wsUploadPartMax
	wsUploadPartMax = 1024
	t.Cleanup(func() { wsUploadPartMax = oldPart })

	wsID, folder := createBobWorkspace(t, a, "sess")
	// 2.5 parts of 1 KiB: distinct bytes per part prove reassembly order.
	content := make([]byte, 2600)
	for i := range content {
		content[i] = byte('a' + i%26)
	}
	uploadID := sessionInit(t, a, wsID, "movie-notes.txt", "docs", int64(len(content)))
	if _, err := os.Stat(sessionDir(a, "bob", uploadID)); err != nil {
		t.Fatalf("the session dir must exist while in flight: %v", err)
	}
	sessionSendParts(t, a, wsID, uploadID, content)
	fw := sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusCreated {
		t.Fatalf("finalize code = %d body=%s, want 201", fw.Code, fw.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(folder, "docs", "movie-notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("assembled bytes differ (len %d vs %d, first diff at %d)", len(got), len(content), firstDiff(got, content))
	}
	if _, err := os.Stat(sessionDir(a, "bob", uploadID)); !os.IsNotExist(err) {
		t.Fatalf("the session dir must be removed after finalize (err = %v)", err)
	}
	// The row: kind doc (.txt), source user — via the listing API.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/workspaces/"+wsID+"/files", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("files code = %d", w.Code)
	}
	var list struct {
		Files []wsEntry `json:"files"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	found := false
	for _, e := range list.Files {
		if e.Path == "docs/movie-notes.txt" {
			found = true
			if e.Size != 2600 {
				t.Fatalf("listed size = %d, want 2600", e.Size)
			}
		}
	}
	if !found {
		t.Fatalf("the uploaded file is missing from the listing: %+v", list.Files)
	}
	// The P12 row itself: source user, kind doc (the .txt registry entry).
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	files, err := us.ListWorkspaceFiles(wsID)
	if err != nil {
		t.Fatal(err)
	}
	rowFound := false
	for _, f := range files {
		if f.RelativePath == "docs/movie-notes.txt" {
			rowFound = true
			if f.Source != "user" {
				t.Fatalf("row source = %q, want user", f.Source)
			}
			if f.Kind != "doc" {
				t.Fatalf("row kind = %q, want doc (.txt)", f.Kind)
			}
			if f.Size != 2600 || f.Hash == nil || *f.Hash == "" {
				t.Fatalf("row metadata wrong: size=%d hash=%v", f.Size, f.Hash)
			}
		}
	}
	if !rowFound {
		t.Fatalf("the P12 row is missing: %+v", files)
	}
}

func firstDiff(a, b []byte) int {
	for i := range a {
		if i >= len(b) || a[i] != b[i] {
			return i
		}
	}
	return len(a)
}

// TestUploadSessionIdempotentPartRetry — re-sending a part (the client's
// retry after a dropped request) must not corrupt the bookkeeping: the
// session's Written stays at the true total and finalize still lands.
func TestUploadSessionIdempotentPartRetry(t *testing.T) {
	a, _, _ := twoModelApp(t)
	oldPart := wsUploadPartMax
	wsUploadPartMax = 1024
	t.Cleanup(func() { wsUploadPartMax = oldPart })

	wsID, folder := createBobWorkspace(t, a, "retry")
	content := bytes.Repeat([]byte("z"), 3000)
	uploadID := sessionInit(t, a, wsID, "r.bin", "", int64(len(content)))
	// Part 0, then the SAME part 0 again (the retry), then 1 and 2.
	for _, i := range []int{0, 0, 1, 2} {
		start, end := i*1024, (i+1)*1024
		if end > len(content) {
			end = len(content)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id="+uploadID+"&part="+strconv.Itoa(i), content[start:end]))
		if w.Code != http.StatusOK {
			t.Fatalf("part %d (send %d) code = %d body=%s", i, i, w.Code, w.Body.String())
		}
		var res struct {
			Written int64 `json:"written"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if i == 0 {
			// The retry's response must report the same total.
			if res.Written != 1024 {
				t.Fatalf("retried part wrote = %d, want 1024 (no double count)", res.Written)
			}
		}
	}
	fw := sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusCreated {
		t.Fatalf("finalize code = %d body=%s, want 201", fw.Code, fw.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(folder, "r.bin")); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the retried upload did not land intact (err = %v, len = %d)", err, len(got))
	}
}

// TestUploadSessionInitCaps — the init checks BOTH caps before any part
// is sent: the per-file cap (shrunken here) and the workspace budget.
func TestUploadSessionInitCaps(t *testing.T) {
	a, cfg, _ := twoModelApp(t)
	oldCap := wsMaxUploadBytes
	wsMaxUploadBytes = 4096
	t.Cleanup(func() { wsMaxUploadBytes = oldCap })

	wsID, _ := createBobWorkspace(t, a, "caps")
	// Per-file cap: 5 KiB > 4 KiB.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces/"+wsID+"/files/upload", "tok-bob", map[string]any{"name": "big.bin", "size": 5120}))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-cap init code = %d body=%s, want 413", w.Code, w.Body.String())
	}
	// Budget: the workspace's limit is lower than the file's size.
	cfg.MaxWorkspaceSize = 1024
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces/"+wsID+"/files/upload", "tok-bob", map[string]any{"name": "big.bin", "size": 2048}))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-budget init code = %d body=%s, want 413", w.Code, w.Body.String())
	}
	// A refused init leaves no session dir behind.
	entries, err := os.ReadDir(sessionRoot(a, "bob"))
	if err == nil {
		for _, e := range entries {
			t.Fatalf("a refused init left a session: %s", e.Name())
		}
	}
}

// TestUploadSessionPartGuards — a part index beyond the file is 400; a
// body over the part's max is 413; a part to an unknown session is 404.
func TestUploadSessionPartGuards(t *testing.T) {
	a, _, _ := twoModelApp(t)
	oldPart := wsUploadPartMax
	wsUploadPartMax = 1024
	t.Cleanup(func() { wsUploadPartMax = oldPart })

	wsID, _ := createBobWorkspace(t, a, "guards")
	uploadID := sessionInit(t, a, wsID, "g.bin", "", 3000)

	w := httptest.NewRecorder()
	a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id="+uploadID+"&part=5", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("beyond-extent part code = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id="+uploadID+"&part=0", bytes.Repeat([]byte("x"), 2048)))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized part code = %d, want 413", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id=nope&part=0", []byte("y")))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown session part code = %d, want 404", w.Code)
	}
}

// TestUploadSessionIncompleteFinalize — finalize with a missing part is a
// 400 that KEEPS the session (the client can resend the part and retry —
// that is the whole point of chunking); resending then finalizes.
func TestUploadSessionIncompleteFinalize(t *testing.T) {
	a, _, _ := twoModelApp(t)
	oldPart := wsUploadPartMax
	wsUploadPartMax = 1024
	t.Cleanup(func() { wsUploadPartMax = oldPart })

	wsID, folder := createBobWorkspace(t, a, "incomplete")
	content := bytes.Repeat([]byte("q"), 2500)
	uploadID := sessionInit(t, a, wsID, "incomplete.bin", "", int64(len(content)))
	// Send only part 0, skip part 1, send part 2.
	for _, i := range []int{0, 2} {
		start, end := i*1024, (i+1)*1024
		if end > len(content) {
			end = len(content)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id="+uploadID+"&part="+strconv.Itoa(i), content[start:end]))
		if w.Code != http.StatusOK {
			t.Fatalf("part %d code = %d", i, w.Code)
		}
	}
	fw := sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusBadRequest {
		t.Fatalf("incomplete finalize code = %d body=%s, want 400", fw.Code, fw.Body.String())
	}
	if _, err := os.Stat(sessionDir(a, "bob", uploadID)); err != nil {
		t.Fatalf("a failed finalize must keep the session for a retry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, "incomplete.bin")); !os.IsNotExist(err) {
		t.Fatalf("an incomplete upload must not land a file (err = %v)", err)
	}
	// Resend the missing part and finalize: it lands.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, rawPartRequest(t, "/api/workspaces/"+wsID+"/files/upload/chunk?upload_id="+uploadID+"&part=1", content[1024:2048]))
	if w.Code != http.StatusOK {
		t.Fatalf("resend part 1 code = %d", w.Code)
	}
	fw = sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusCreated {
		t.Fatalf("retry finalize code = %d body=%s, want 201", fw.Code, fw.Body.String())
	}
}

// TestUploadSessionCancelAndZeroByte — cancel removes the session (and
// finalize afterwards is a 404); a 0-byte file goes init -> finalize with
// no parts.
func TestUploadSessionCancelAndZeroByte(t *testing.T) {
	a, _, _ := twoModelApp(t)
	wsID, folder := createBobWorkspace(t, a, "cancel")

	uploadID := sessionInit(t, a, wsID, "cancel.bin", "", 2048)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/workspaces/"+wsID+"/files/upload?upload_id="+uploadID, "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cancel code = %d", w.Code)
	}
	if _, err := os.Stat(sessionDir(a, "bob", uploadID)); !os.IsNotExist(err) {
		t.Fatalf("cancel must remove the session (err = %v)", err)
	}
	fw := sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusNotFound {
		t.Fatalf("finalize after cancel code = %d, want 404", fw.Code)
	}

	// 0-byte: no parts at all.
	zID := sessionInit(t, a, wsID, "empty.txt", "", 0)
	fw = sessionFinalize(t, a, wsID, zID)
	if fw.Code != http.StatusCreated {
		t.Fatalf("0-byte finalize code = %d body=%s, want 201", fw.Code, fw.Body.String())
	}
	if st, err := os.Stat(filepath.Join(folder, "empty.txt")); err != nil || st.Size() != 0 {
		t.Fatalf("the 0-byte file did not land (err = %v, size = %v)", err, st)
	}
}

// TestUploadSessionStalePurge — a session older than the TTL is reaped by
// the next init (the client died mid-upload); a fresh one is kept.
func TestUploadSessionStalePurge(t *testing.T) {
	a, _, _ := twoModelApp(t)
	wsID, _ := createBobWorkspace(t, a, "purge")

	oldID := sessionInit(t, a, wsID, "old.bin", "", 1024)
	// Backdate the session past the TTL.
	s, err := loadSession(a, "bob", oldID)
	if err != nil {
		t.Fatal(err)
	}
	s.CreatedAt = time.Now().Add(-2 * time.Hour)
	if err := saveSession(a, "bob", s); err != nil {
		t.Fatal(err)
	}
	keepID := sessionInit(t, a, wsID, "keep.bin", "", 1024)
	// The init above ran the purge: old is gone, keep remains.
	if _, err := os.Stat(sessionDir(a, "bob", oldID)); !os.IsNotExist(err) {
		t.Fatalf("the stale session must be purged (err = %v)", err)
	}
	if _, err := os.Stat(sessionDir(a, "bob", keepID)); err != nil {
		t.Fatalf("the fresh session must survive (err = %v)", err)
	}
}

// TestUploadSessionBudgetAtFinalize — the budget gate that matters is
// the one at FINALIZE (the init's walk can go stale to a concurrent
// upload): a file that would cross the limit is refused there — nothing
// lands, and the session survives so the client can retry once space
// frees up.
func TestUploadSessionBudgetAtFinalize(t *testing.T) {
	a, cfg, _ := twoModelApp(t)
	oldPart := wsUploadPartMax
	wsUploadPartMax = 1024
	t.Cleanup(func() { wsUploadPartMax = oldPart })
	cfg.MaxWorkspaceSize = 2500

	wsID, folder := createBobWorkspace(t, a, "finalizecap")
	// Empty workspace at init: 2500 bytes fits the 2500 budget.
	uploadID := sessionInit(t, a, wsID, "cap.bin", "", 2500)
	content := bytes.Repeat([]byte("m"), 2500)
	sessionSendParts(t, a, wsID, uploadID, content)
	// A concurrent upload (any path — the agent, another tab) eats 1000
	// bytes of the budget after the init's walk.
	if err := os.WriteFile(filepath.Join(folder, "concurrent.bin"), bytes.Repeat([]byte("c"), 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	fw := sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-budget finalize code = %d body=%s, want 413", fw.Code, fw.Body.String())
	}
	if _, err := os.Stat(filepath.Join(folder, "cap.bin")); !os.IsNotExist(err) {
		t.Fatalf("a refused finalize must not land the file (err = %v)", err)
	}
	if _, err := os.Stat(sessionDir(a, "bob", uploadID)); err != nil {
		t.Fatalf("a refused finalize must keep the session for a retry: %v", err)
	}
	// Space frees up (the concurrent file goes away) -> the retry lands.
	if err := os.Remove(filepath.Join(folder, "concurrent.bin")); err != nil {
		t.Fatal(err)
	}
	fw = sessionFinalize(t, a, wsID, uploadID)
	if fw.Code != http.StatusCreated {
		t.Fatalf("retry finalize code = %d body=%s, want 201", fw.Code, fw.Body.String())
	}
}
