// IMAGE PERSISTENCE (the design log's BEVIN NODE section): every image that
// arrives in a conversation is persisted with it — the bytes land on disk
// under the user's data dir (users/<handle>/attachments/<conv-id>/
// <seq>-<ord>.<ext>) with a P20 metadata row, and a shared location gets
// its P20 location row. The stored user row's marker text
// (attachedImagesMarker / locationMarker) is the MODEL-facing form and is
// unchanged — the P20 rows serve the PERSISTENT UI preview (the history
// restore path: reopen the conversation, another tab, another device), so
// the image grid and the location chip survive a reload the way the
// assistant's tool-call rows already do.
//
// Best-effort by design: an attachment failure (disk full, ...) is logged
// and skipped — the turn, the model wire, and the marker row are never
// affected (the marker is persisted before this runs, in the same turn
// step). The server's GET endpoint scopes each attachment to its
// conversation's owner (the messages route's auth), and the conversation
// delete sweeps the per-conversation directory (DeleteConversation).
package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/utopiafallen/bevin/internal/store"
)

// attachmentDir is one conversation's attachment files under the user's
// attachments root (the disk half of P20).
func (a *Agent) attachmentDir(handle, convID string) string {
	return filepath.Join(a.dataDir, "users", handle, "attachments", convID)
}

// imageExt maps an image mime type to a file extension (the stored file is
// named <seq>-<ord>.<ext>; the mime stays on the P20 row, so the extension
// is a display nicety, not a contract).
func imageExt(mime string) string {
	switch mime {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	case "image/avif":
		return "avif"
	case "image/bmp":
		return "bmp"
	case "image/svg+xml":
		return "svg"
	case "image/x-icon", "image/vnd.microsoft.icon":
		return "ico"
	default:
		return "img"
	}
}

// persistTurnAttachments commits the turn's attachments to the
// conversation's persistent store: each image's bytes (stage + rename — a
// crash must not leave a partial file posing as a stored attachment) under
// the user's attachments dir with its P20 row, and a shared location's P20
// location row (the payload JSON {lat, lon, accuracy_m} IS the record —
// there is no disk file for a location, and the store sits in the user's
// data dir; the marker line in the user row's content is the model-facing
// form). Files are named <seq>-<ord>.<ext>: the user row's conversation
// sequence + the image's 1-based position in the message.
func (a *Agent) persistTurnAttachments(handle, convID string, msg *store.Message, images []TurnImage, loc *TurnLocation) {
	if len(images) == 0 && loc == nil {
		return
	}
	us, err := a.userStore(handle)
	if err != nil {
		log.Printf("bevin: persist attachments: user store: %v", err)
		return
	}
	for i, im := range images {
		ord := i + 1
		rel := filepath.Join(convID, fmt.Sprintf("%d-%d.%s", msg.Seq, ord, imageExt(im.MimeType)))
		abs := filepath.Join(a.dataDir, "users", handle, "attachments", rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			log.Printf("bevin: persist attachment: %v", err)
			continue
		}
		tmp := abs + ".tmp"
		if err := os.WriteFile(tmp, im.Data, 0o644); err != nil {
			log.Printf("bevin: persist attachment: %v", err)
			continue
		}
		if err := os.Rename(tmp, abs); err != nil {
			_ = os.Remove(tmp)
			log.Printf("bevin: persist attachment: %v", err)
			continue
		}
		sum := sha256.Sum256(im.Data)
		row, perr := us.PutAttachment(msg.ID, store.Attachment{
			Kind:    "image",
			Ord:     ord,
			Name:    im.Name,
			Mime:    im.MimeType,
			Size:    int64(len(im.Data)),
			SHA256:  hex.EncodeToString(sum[:]),
			RelPath: rel,
			Source:  im.Source, // "" → the store's "upload" default; device captures carry "device"
			Node:    im.Node,
		})
		if perr != nil {
			// The file is on disk but the row never landed: remove the
			// file (an orphan with no row is unreachable and would leak).
			_ = os.Remove(abs)
			log.Printf("bevin: persist attachment: %v", perr)
			continue
		}
		_ = row
	}
	if loc != nil {
		payload, _ := json.Marshal(map[string]any{
			"lat":        loc.Lat,
			"lon":        loc.Lon,
			"accuracy_m": loc.AccuracyM,
		})
		sum := sha256.Sum256(payload)
		if _, err := us.PutAttachment(msg.ID, store.Attachment{
			Kind:    "location",
			Ord:     1,
			Payload: string(payload),
			SHA256:  hex.EncodeToString(sum[:]),
		}); err != nil {
			log.Printf("bevin: persist location attachment: %v", err)
		}
	}
}
