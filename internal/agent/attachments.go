// IMAGE PERSISTENCE: every image that
// arrives in a conversation is persisted with it, in one of two shapes,
// each with its P20 metadata row: the POINTER row (the image-path
// standard — a chat upload whose file already lives in the workspace's
// attachments/ dir, or a capture saved to a scratch root at capture
// time) points at the file with no byte copy: the upload row carries
// workspace_id + the workspace-relative rel_path (the file is the
// user's workspace file, and a conversation delete does not take it);
// the capture row carries the user-dir-relative scratch path (the
// dot-prefixed .device-shots form — the serving route roots there for
// such rows). The COPIED row (bytes-only images — browser screenshots,
// legacy rows) has the bytes on disk under the user's data dir
// (users/<handle>/attachments/<conv-id>/<seq>-<ord>.<ext>). A shared
// location gets its P20 location row. The
// stored user row's marker text (attachedImagesMarker / locationMarker)
// is the MODEL-facing form (each image named by its path) — the P20 rows
// serve the PERSISTENT UI preview (the history restore path: reopen the
// conversation, another tab, another device), so the image grid and the
// location chip survive a reload the way the assistant's tool-call rows
// already do.
//
// Best-effort by design: an attachment failure (disk full,...) is logged
// and skipped — the turn, the model wire, and the marker row are never
// affected (the marker is persisted before this runs, in the same turn
// step). The server's GET endpoint scopes each attachment to its
// conversation's owner (the messages route's auth), and the conversation
// delete sweeps the per-conversation directory (DeleteConversation).
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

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

// chatImageExts is the image-extension allowlist under the path standard —
// imageExt's values (png jpg gif webp avif bmp svg ico) plus the jpeg alias
// of jpg. The chat upload and the path tools share it: what goes in must
// come back out (a .jpeg upload keeps its name, so the tool must read it).
var chatImageExts = map[string]bool{
	"png": true, "jpg": true, "jpeg": true, "gif": true,
	"webp": true, "avif": true, "bmp": true, "svg": true, "ico": true,
}

// IsChatImageExt reports whether the file name's extension is an image
// extension the path standard accepts (case-insensitive).
func IsChatImageExt(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext != "" && chatImageExts[strings.TrimPrefix(ext, ".")]
}

// persistTurnAttachments commits the turn's attachments to the
// conversation's persistent store: each image's P20 row (the POINTER
// shape — a chat upload, Path set + Data empty — points at the
// workspace file: workspace_id + workspace-relative rel_path, size from
// a stat, no byte copy; the COPIED shape — Data set — stages the bytes +
// renames under the user's attachments dir, so a crash must not leave a
// partial file posing as a stored attachment), and a shared location's
// P20 location row (the payload JSON {lat, lon, accuracy_m} IS the record
// — there is no disk file for a location, and the store sits in the
// user's data dir; the marker line in the user row's content is the
// model-facing form). Copied files are named <seq>-<ord>.<ext>: the USER
// row's conversation sequence (always — msg's id may be a carrier's, but
// the user row's seq is the file-name namespace: unique per turn) + the
// image's GLOBAL turn ordinal. ordOffset is that ordinal's origin: the
// turn-start pass passes 0 (the user's uploads are the turn's first
// images); the TAIL pass (persistMidTurnAttachments) passes the group's
// first image's ordinal minus 1 — so every image keeps its position in
// the turn's image set (the turn's third image is <seq>-3, never <seq>-1
// of a later group) and its P20 Ord stays unique under its row.
func (a *Agent) persistTurnAttachments(handle, convID string, msg *store.Message, images []TurnImage, loc *TurnLocation, ordOffset int) {
	if len(images) == 0 && loc == nil {
		return
	}
	us, err := a.userStore(handle)
	if err != nil {
		log.Printf("bevin: persist attachments: user store: %v", err)
		return
	}
	for i, im := range images {
		ord := ordOffset + i + 1
		if im.Path != "" {
			// The POINTER row (the image-path standard): the file is
			// already on disk — a chat upload in the workspace's
			// attachments/ dir (the upload response is the name
			// authority), or a capture saved at capture time under a
			// scratch root. No byte copy; the row points, the size
			// comes from a stat, and the sha stays empty (the content
			// is not the conversation's to fingerprint — a workspace
			// file is indexed on its own; a scratch file is the
			// producer's).
			serverPath := a.serverPathForUserPath(handle, im.Path)
			fi, serr := os.Stat(serverPath)
			if serr != nil {
				log.Printf("bevin: persist attachment: stat %s: %v", im.Path, serr)
				continue
			}
			wsID, rel := a.chatImagePathMeta(handle, im.Path)
			if wsID == "" {
				// A scratch capture: the row is USER-DIR-relative (the
				// dot-prefixed .device-shots path — the serving route
				// roots there for such rows; a conversation's
				// attachments dir otherwise).
				r, rerr := filepath.Rel(a.userDirPath(handle), serverPath)
				if rerr != nil || filepath.IsAbs(r) || strings.HasPrefix(string(r), "..") {
					log.Printf("bevin: persist attachment: %s is not addressable under the user dir — skipping the pointer row", im.Path)
					continue
				}
				rel = filepath.ToSlash(r)
			}
			if _, perr := us.PutAttachment(msg.ID, store.Attachment{
				Kind:        "image",
				Ord:         ord,
				Name:        im.Name,
				Mime:        im.MimeType,
				Size:        fi.Size(),
				RelPath:     rel,
				WorkspaceID: wsID,
				Source:      im.Source, // "" → the store's "upload" default
				Node:        im.Node,
			}); perr != nil {
				log.Printf("bevin: persist attachment: %v", perr)
				continue
			}
			continue
		}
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

// persistMidTurnAttachments is the TAIL pass (runTurn's turn-end defer):
// the turn image set's additions AFTER the turn-start snapshot — a
// device_screen capture, a browser screenshot (the model's own mid-turn
// captures; the turn-start pass ran before any tool call, so it could
// never see them) — commit to the persistent store so the conversation
// replays the whole turn (a capture is part of the turn; its P7 result
// line is the model-facing record, this is the durable one).
//
// STORAGE ATTRIBUTION: each capture carries the assistant CARRIER row
// that generated it (TurnImage.CarrierMsgID, stamped by addTurnImage
// from the round's ctx), and its P20 rows are written under THAT row —
// the history render then shows the capture under the generating round's
// tool rows, not under the user's bubble (the user row keeps only the
// user's own uploads + location). A capture with no carrier (0 — no
// such thing on the normal path, but a test fixture or a future path
// may produce one) falls back to the user row: a row that always
// exists, and an orphaned capture is worse than a mis-attributed one.
//
// The turn-start pass covered the first startCount images (the user's
// message); the tail covers the rest, with the GLOBAL turn ordinals (the
// P20 Ord is the image's position in the TURN's image set — the file
// name and the row order both use it, so a carrier's rows may start
// above 1). Captures of one carrier are consecutive in the set (the
// carrier ctx is set once per round and captures happen only inside the
// round's calls), so a group's ordinals are consecutive and its file
// names (ordOffset = first-1) can never collide with another group's.
// No-op when nothing joined; best effort, like the turn-start pass. A
// WAKE turn never runs it — its turn-start snapshot didn't either (there
// is no user row for a wake turn to ride on), so a wake turn's mid-turn
// captures stay with their P7 line.
func (a *Agent) persistMidTurnAttachments(ctx context.Context, handle, convID string, msg *store.Message, startCount int) {
	imgs := turnImagesFromContext(ctx)
	if len(imgs) <= startCount {
		return
	}
	type midGroup struct {
		carrier int64 // 0 = the user-row fallback
		first   int   // the group's first image's GLOBAL turn ordinal (1-based)
		imgs    []TurnImage
	}
	var groups []midGroup
	for gi, im := range imgs[startCount:] {
		ord := startCount + gi + 1 // the image's global turn ordinal
		cid := im.CarrierMsgID
		found := false
		for k := range groups {
			if groups[k].carrier == cid {
				groups[k].imgs = append(groups[k].imgs, im)
				found = true
				break
			}
		}
		if !found {
			// A new carrier (or the user-row fallback): open a group.
			groups = append(groups, midGroup{carrier: cid, first: ord, imgs: []TurnImage{im}})
		}
	}
	for _, g := range groups {
		target := msg
		if g.carrier != 0 {
			carrier := *msg
			carrier.ID = g.carrier // the row that generated the group
			target = &carrier
		}
		a.persistTurnAttachments(handle, convID, target, g.imgs, nil, g.first-1)
	}
}
