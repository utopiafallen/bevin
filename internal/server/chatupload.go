package server

import (
	"bufio"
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
	"github.com/utopiafallen/bevin/internal/config"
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
	errChatFileExt   = errors.New("unsupported file type (txt md doc jpg jpeg png gif webp avif bmp svg ico mp3 m4a wav flac ogg mp4 mkv mov pdf docx)")
	errChatFileLarge = errors.New("file over the chat attachment size limit")
)

// chatFileName is the server-owned name authority shared by image and
// general-file uploads: a bare, Windows-safe basename with no client path.
func chatFileName(origName string) (string, error) {
	name := path.Base(filepath.ToSlash(origName))
	if name == "" || name == "." || name == ".." {
		return "", errors.New("the file has no name")
	}
	if err := windowsPathOK(name); err != nil {
		return "", err
	}
	return name, nil
}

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
	name, err := chatFileName(origName)
	if err != nil {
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

// saveChatFile lands a non-image chat attachment by streaming it into the
// workspace's attachments/ dir. Image extensions stay on saveChatImage (the
// perception path needs content sniffing and the 64 MiB turn cap); every
// other allowlisted workspace type uses this streaming path, capped by the
// same per-file and per-workspace budgets as the workspace upload API.
func (a *App) saveChatFile(u *store.User, us *store.UserStore, wsID, origName string, src io.Reader) (*chatAttachment, error) {
	ws, err := us.GetWorkspace(wsID)
	if err != nil {
		return nil, err
	}
	name, err := chatFileName(origName)
	if err != nil {
		return nil, err
	}
	if agent.IsChatImageExt(name) || agent.ClassifyFileType(name) == agent.FileUnknown {
		return nil, errChatFileExt
	}
	dir := filepath.Join(ws.FolderPath, "attachments")
	final, err := uniqueNameInDir(dir, name)
	if err != nil {
		log.Printf("chat file upload stat: %v", err)
		return nil, err
	}
	target := filepath.Join(dir, final)
	if err := resolveInside(ws.FolderPath, target); err != nil {
		return nil, err
	}
	_, currentTotal, err := walkWorkspace(ws.FolderPath)
	if err != nil {
		log.Printf("chat file upload walk: %v", err)
		return nil, err
	}
	maxSize := a.liveCfg().MaxWorkspaceSize
	if maxSize <= 0 {
		maxSize = config.DefaultMaxWorkspaceSize
	}
	if currentTotal >= maxSize {
		return nil, errUploadBudgetExceeded
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("chat file upload mkdir: %v", err)
		return nil, err
	}
	tmp := target + ".upload"
	out, err := os.Create(tmp)
	if err != nil {
		log.Printf("chat file upload create: %v", err)
		return nil, err
	}
	hasher := sha256.New()
	capW := &uploadCapWriter{w: out, limit: maxSize - currentTotal}
	mw := io.MultiWriter(capW, hasher)
	br := bufio.NewReader(io.LimitReader(src, wsMaxUploadBytes+1))
	head, peekErr := br.Peek(512)
	if peekErr != nil && peekErr != io.EOF {
		out.Close()
		os.Remove(tmp)
		log.Printf("chat file upload read: %v", peekErr)
		return nil, peekErr
	}
	mimeDet := http.DetectContentType(head)
	written, copyErr := io.Copy(mw, br)
	closeErr := out.Close()
	if copyErr != nil {
		os.Remove(tmp)
		return nil, copyErr
	}
	if closeErr != nil {
		os.Remove(tmp)
		log.Printf("chat file upload close: %v", closeErr)
		return nil, closeErr
	}
	if written > wsMaxUploadBytes {
		os.Remove(tmp)
		return nil, errChatFileLarge
	}
	if written == 0 {
		os.Remove(tmp)
		return nil, errors.New("the file is empty")
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		log.Printf("chat file upload rename: %v", err)
		return nil, err
	}
	rel := "attachments/" + final
	kind := agent.ClassifyFileType(final).RowKind()
	if _, err := us.AddWorkspaceFile(wsID, final, rel, mimeDet, written, hex.EncodeToString(hasher.Sum(nil)), "user", kind, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		log.Printf("chat file upload metadata: %v", err) // the file is on disk; metadata is best-effort
	}
	refreshWorkspaceSize(us, ws)
	return &chatAttachment{
		Name:     final,
		Path:     rel,
		UserPath: a.ag.UserPathForServerPath(u.Handle, target),
		Size:     written,
		Mime:     mimeDet,
	}, nil
}

// writeChatUploadError maps validation failures to 400, capacity failures to
// 413, and unexpected filesystem failures to 500. The endpoint validates the
// name and extension before calling either save path, so the known validation
// errors here are the content and type checks themselves.
func writeChatUploadError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, errUploadBudgetExceeded), errors.Is(err, errChatFileLarge):
		code = http.StatusRequestEntityTooLarge
	case errors.Is(err, errChatFileExt), errors.Is(err, errChatImageExt), errors.Is(err, errChatImageKind):
		code = http.StatusBadRequest
	default:
		if strings.Contains(err.Error(), "the file is empty") || strings.Contains(err.Error(), "the file has no name") {
			code = http.StatusBadRequest
		}
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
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
// chat UI's explicit workspace upload. The picked file goes to the
// conversation's ACTIVE workspace's attachments/ dir BEFORE the message
// can be sent (the UI gates send on every upload finishing — a failure
// surfaces with retry, never as a degraded message). Images keep the
// perception path's content check + 64 MiB cap; the other allowlisted
// workspace types stream through saveChatFile under the workspace upload
// budgets. Auth is the conversation's owner (the per-handle store: a
// foreign conversation id is a 404). The server owns the destination and
// the name; the response's file.user_path is the name authority the
// message's marker is composed from. The unadvertised base64 message
// fallback lands its images through saveChatImage at build time.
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
	f, fh, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field (multipart form: file)"})
		return
	}
	defer f.Close()
	name, err := chatFileName(fh.Filename)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var att *chatAttachment
	if agent.IsChatImageExt(name) {
		data, readErr := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
		if readErr != nil {
			log.Printf("chat upload read: %v", readErr)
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
		att, err = a.saveChatImage(u, us, wsID, name, data)
	} else if agent.ClassifyFileType(name) != agent.FileUnknown {
		att, err = a.saveChatFile(u, us, wsID, name, f)
	} else {
		err = errChatFileExt
	}
	if err != nil {
		writeChatUploadError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"file": att})
}
