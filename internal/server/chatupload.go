package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/store"
)

// chatAttachment is one chat image landed in the workspace: the final
// name, the workspace-relative path, the user-environment spelling
// (C:\data\... on windows, /data/... on linux — the address the model
// and the transcript marker use), the size, the sniffed mime. The upload
// response is the NAME AUTHORITY — the message's marker and the image
// tools address the image by these paths, nothing else.
type chatAttachment struct {
	Name     string `json:"name"`
	Path     string `json:"path"` // workspace-relative: "attachments/<name>"
	UserPath string `json:"user_path"`
	Size     int64  `json:"size"`
	Mime     string `json:"mime"`
}

// The typed failures of saveChatImage: the endpoint maps them to 400s on
// the upload, the base64 message fallback maps them to 400s on the
// message itself. errChatImageName marks a name the sanitizing could not
// make usable (the underlying error — e.g. a ':' on windows — rides
// through for the client's error line).
var (
	errChatImageExt  = errors.New("only image files are accepted (png jpg jpeg gif webp avif bmp svg ico)")
	errChatImageKind = errors.New("the file is not an image")
)

// saveChatImage lands chat-image bytes in the workspace's attachments/
// dir. The server owns the destination and the name: the original name
// sanitized (no client path, no traversal) + a collision suffix when the
// name is taken (a chat upload NEVER replaces an existing file — unlike
// the workspace upload endpoint, which replaces by design; the files in
// attachments/ are the user's). The write is atomic (temp + rename); the
// P12 metadata row goes with it (source=user — the sweep indexes the
// file like any other workspace file: uploaded images enter the index,
// which message attachments could not before). Shared by the upload
// endpoint and the unadvertised base64 message fallback — one landing,
// one validation point.
func (a *App) saveChatImage(u *store.User, us *store.UserStore, wsID, origName string, data []byte) (*chatAttachment, error) {
	ws, err := us.GetWorkspace(wsID)
	if err != nil {
		return nil, err
	}
	// ToSlash first: on windows the raw name may carry backslashes, and
	// path.Base (the slash package) must see a slash path — Clean alone
	// normalizes to backslashes there and Base would keep the leading
	// separator in the name.
	name := path.Base(filepath.ToSlash(origName))
	if name == "" || name == "." || name == ".." {
		return nil, errors.New("the file has no name")
	}
	if err := windowsPathOK(name); err != nil {
		return nil, err
	}
	if !agent.IsChatImageExt(name) {
		return nil, errChatImageExt
	}
	// Content is the authority (a .png of text is not an image); the
	// extension is the fallback only for the sniff-less formats (svg,
	// ico — shared with the message fallback and the perception tools'
	// disk read, one content check for the whole image path).
	mime := agent.SniffImageMime(name, data)
	if mime == "" {
		return nil, errChatImageKind
	}
	dir := filepath.Join(ws.FolderPath, "attachments")
	final, err := uniqueNameInDir(dir, name)
	if err != nil {
		log.Printf("chat upload stat: %v", err)
		return nil, err
	}
	target := filepath.Join(dir, final)
	if err := resolveInside(ws.FolderPath, target); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("chat upload mkdir: %v", err)
		return nil, err
	}
	tmp := target + ".upload"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.Printf("chat upload write: %v", err)
		return nil, err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		log.Printf("chat upload rename: %v", err)
		return nil, err
	}
	sum := sha256.Sum256(data)
	rel := "attachments/" + final
	kind := agent.ClassifyFileType(final).RowKind()
	if _, err := us.AddWorkspaceFile(wsID, final, rel, mime, int64(len(data)), hex.EncodeToString(sum[:]), "user", kind, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		log.Printf("chat upload metadata: %v", err) // the file is on disk; metadata is best-effort
	}
	refreshWorkspaceSize(us, ws)
	return &chatAttachment{
		Name:     final,
		Path:     rel,
		UserPath: a.ag.UserPathForServerPath(u.Handle, target),
		Size:     int64(len(data)),
		Mime:     mime,
	}, nil
}

// uniqueNameInDir returns the given name when it is free at dir,
// otherwise a collision suffix before the extension (shot.png →
// shot-1.png → shot-2.png). The check is a plain stat: whatever exists
// at the candidate name (file or directory) pushes to the next suffix.
func uniqueNameInDir(dir, name string) (string, error) {
	base, ext := name, ""
	if i := strings.LastIndex(name, "."); i > 0 {
		base, ext = name[:i], name[i:]
	}
	for n := 0; ; n++ {
		cand := name
		if n > 0 {
			cand = fmt.Sprintf("%s-%d%s", base, n, ext)
		}
		_, err := os.Stat(filepath.Join(dir, cand))
		if errors.Is(err, os.ErrNotExist) {
			return cand, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// uploadChatAttachment is POST /api/conversations/{id}/attachments — the
// chat UI's explicit workspace upload. The picked image goes to the
// conversation's ACTIVE workspace's attachments/ dir BEFORE the message
// can be sent (the UI gates send on every upload finishing — a failure
// surfaces with retry, never as a degraded message). Auth is the
// conversation's owner (the per-handle store: a foreign conversation id
// is a 404, the messages route's scoping). The server owns the
// destination and the name; the response's file.user_path is the name
// authority the message's marker is composed from. The unadvertised
// base64 message fallback lands its images through saveChatImage at
// build time — the same landing, so the marker composition is one path.
func (a *App) uploadChatAttachment(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		log.Printf("chat upload store: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	conv, err := us.GetConversation(id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	if err != nil {
		log.Printf("chat upload conversation: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	wsID := agent.ActiveWorkspaceID(us, conv.WorkspaceID)
	if wsID == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "no active workspace for this conversation"})
		return
	}
	if r.ContentLength > maxImageBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("image over the size limit (max %d MiB)", maxImageBytes>>20)})
		return
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field (multipart form: file)"})
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
	if err != nil {
		log.Printf("chat upload read: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if len(data) > maxImageBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("image over the size limit (max %d MiB)", maxImageBytes>>20)})
		return
	}
	if len(data) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the file is empty"})
		return
	}
	att, err := a.saveChatImage(u, us, wsID, fh.Filename, data)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"file": att})
}
