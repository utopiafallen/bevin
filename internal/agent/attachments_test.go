package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestImageExt pins the mime → extension map (the stored file is named
// <seq>-<ord>.<ext>; the mime stays on the P20 row, so this is a display
// nicety — but the common types must map to their canonical names).
func TestImageExt(t *testing.T) {
	cases := map[string]string{
		"image/png":                "png",
		"image/jpeg":               "jpg",
		"image/gif":                "gif",
		"image/webp":               "webp",
		"image/avif":               "avif",
		"image/bmp":                "bmp",
		"image/svg+xml":            "svg",
		"image/x-icon":             "ico",
		"image/vnd.microsoft.icon": "ico",
		"image/unknown":            "img",
		"":                         "img",
	}
	for mime, want := range cases {
		if got := imageExt(mime); got != want {
			t.Errorf("imageExt(%q) = %q, want %q", mime, got, want)
		}
	}
}

// TestPersistTurnAttachments pins the IMAGE PERSISTENCE contract at the
// agent level: the image bytes land on disk at the deterministic path
// (<user data dir>/users/<handle>/attachments/<conv-id>/<seq>-<ord>.<ext>,
// exact bytes) with a P20 metadata row per image, and a shared location
// gets its P20 location row (the payload JSON is the record — no disk
// file). The marker text in the user row is untouched by this step (it is
// the model-wire contract).
func TestPersistTurnAttachments(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()

	const handle = "u1"
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("t", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// The user row the marker lives in (the persist step takes the stored
	// row — its seq drives the file names).
	msg, err := us.AppendMessage(conv.ID, roleUser, "what is this?\n"+locationMarker(&TurnLocation{Lat: 47.62, Lon: -122.35, AccuracyM: 10}), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	images := []TurnImage{
		{Name: "a.png", MimeType: "image/png", Data: []byte("AAA")},
		{Name: "b.jpg", MimeType: "image/jpeg", Data: []byte("BBB")},
	}
	loc := &TurnLocation{Lat: 47.62, Lon: -122.35, AccuracyM: 10}
	a.persistTurnAttachments(handle, conv.ID, msg, images, loc, 0)

	// The files: deterministic path, EXACT bytes.
	for i, im := range images {
		rel := filepath.Join(conv.ID, fmt.Sprintf("%d-%d.%s", msg.Seq, i+1, imageExt(im.MimeType)))
		abs := filepath.Join(dir, "users", handle, "attachments", rel)
		data, err := os.ReadFile(abs)
		if err != nil {
			t.Fatalf("image %d not stored at %s: %v", i+1, abs, err)
		}
		if !reflect.DeepEqual(data, im.Data) {
			t.Fatalf("stored bytes = %q, want %q", data, im.Data)
		}
	}

	// The rows: two images (ord order, full metadata) + one location.
	rows, err := us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3: %+v", len(rows), rows)
	}
	var imgs, locs []struct {
		kind string
		ord  int
		row  int
	}
	for i, r := range rows {
		switch r.Kind {
		case "image":
			imgs = append(imgs, struct {
				kind string
				ord  int
				row  int
			}{r.Kind, r.Ord, i})
			if r.Name != images[r.Ord-1].Name || r.Mime != images[r.Ord-1].MimeType ||
				r.Size != int64(len(images[r.Ord-1].Data)) || r.RelPath == "" || r.SHA256 == "" {
				t.Fatalf("image row %d metadata = %+v", r.Ord, r)
			}
			sum := sha256.Sum256(images[r.Ord-1].Data)
			if r.SHA256 != hex.EncodeToString(sum[:]) {
				t.Fatalf("image row %d sha256 = %s, want %s", r.Ord, r.SHA256, hex.EncodeToString(sum[:]))
			}
		case "location":
			locs = append(locs, struct {
				kind string
				ord  int
				row  int
			}{r.Kind, r.Ord, i})
			var p struct {
				Lat       float64 `json:"lat"`
				Lon       float64 `json:"lon"`
				AccuracyM float64 `json:"accuracy_m"`
			}
			if err := json.Unmarshal([]byte(r.Payload), &p); err != nil {
				t.Fatalf("location payload does not parse: %v (%q)", err, r.Payload)
			}
			if p.Lat != loc.Lat || p.Lon != loc.Lon || p.AccuracyM != loc.AccuracyM {
				t.Fatalf("location payload = %+v, want lat=%v lon=%v acc=%v", p, loc.Lat, loc.Lon, loc.AccuracyM)
			}
			sum := sha256.Sum256([]byte(r.Payload))
			if r.SHA256 != hex.EncodeToString(sum[:]) {
				t.Fatalf("location row sha256 = %s, want %s", r.SHA256, hex.EncodeToString(sum[:]))
			}
		default:
			t.Fatalf("unknown attachment kind %q", r.Kind)
		}
	}
	if len(imgs) != 2 || imgs[0].ord != 1 || imgs[1].ord != 2 {
		t.Fatalf("image rows = %+v, want ord 1 + 2", imgs)
	}
	if len(locs) != 1 || locs[0].ord != 1 {
		t.Fatalf("location rows = %+v, want one at ord 1", locs)
	}

	// A no-attachment turn persists nothing (the early return).
	msg2, err := us.AppendMessage(conv.ID, roleUser, "plain", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	a.persistTurnAttachments(handle, conv.ID, msg2, nil, nil, 0)
	rows2, err := us.AttachmentsForMessage(msg2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows2) != 0 {
		t.Fatalf("a plain turn persisted %d rows", len(rows2))
	}
}

// TestPersistTurnAttachmentsDeviceCapture pins the BEVIN NODE
// adaptation: a device_screen capture that joins the turn MID-turn
// (source "device") persists with the turn's other attachments — ord
// after the uploads, P20 row provenance, exact bytes on disk. The
// conversation is replayable, not just inspectable: the capture is part
// of the turn that took it.
func TestPersistTurnAttachmentsDeviceCapture(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()

	const handle = "u1"
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("t", "m1")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := us.AppendMessage(conv.ID, roleUser, "look at my screen", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// The turn's set the way runTurn builds it: the user's upload at
	// turn start, the capture joining mid-turn via addTurnImage (the
	// device_screen path).
	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, newTurnImageSet([]TurnImage{
		{Name: "a.png", MimeType: "image/png", Data: []byte("AAA")},
	}))

	// The runTurn persist seam, TWO PASSES: the turn-start snapshot (the
	// user's message — the tool calls haven't run, so the set is the
	// upload), then the tail at turn end (the mid-turn additions).
	a.persistTurnAttachments(handle, conv.ID, msg, turnImagesFromContext(ctx), nil, 0)

	n, ok := addTurnImage(ctx, TurnImage{Name: "screenshot-studio", MimeType: "image/png", Data: []byte("SCREEN"), Source: "device"})
	if !ok || n != 2 {
		t.Fatalf("mid-turn capture: n=%d ok=%v, want 2/true", n, ok)
	}

	a.persistMidTurnAttachments(ctx, handle, conv.ID, msg, 1)
	full := turnImagesFromContext(ctx)
	if len(full) != 2 {
		t.Fatalf("full set = %d, want 2 (upload + capture)", len(full))
	}

	rows, err := us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2: %+v", len(rows), rows)
	}
	for _, r := range rows {
		switch r.Ord {
		case 1:
			if r.Source != "upload" {
				t.Fatalf("upload row source = %q, want upload", r.Source)
			}
		case 2:
			if r.Source != "device" || r.Name != "screenshot-studio" {
				t.Fatalf("capture row = %+v, want source=device name=screenshot-studio", r)
			}
		}
	}
	// The capture's bytes on disk (exact).
	rel := filepath.Join(conv.ID, fmt.Sprintf("%d-2.png", msg.Seq))
	data, err := os.ReadFile(filepath.Join(dir, "users", handle, "attachments", rel))
	if err != nil {
		t.Fatalf("capture file missing at %s: %v", rel, err)
	}
	if string(data) != "SCREEN" {
		t.Fatalf("capture bytes = %q, want SCREEN", data)
	}
}

// TestPersistMidTurnAttachmentsNoop pins the tail pass's no-op path: a
// turn with NO mid-turn additions (the common case — most turns never
// capture) persists nothing on the tail, and the turn-start rows are
// untouched (a double-persist would show up as a duplicate file or row).
func TestPersistMidTurnAttachmentsNoop(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()

	const handle = "u1"
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("t", "m1")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := us.AppendMessage(conv.ID, roleUser, "hi", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, newTurnImageSet([]TurnImage{
		{Name: "a.png", MimeType: "image/png", Data: []byte("AAA")},
	}))

	a.persistTurnAttachments(handle, conv.ID, msg, turnImagesFromContext(ctx), nil, 0)
	a.persistMidTurnAttachments(ctx, handle, conv.ID, msg, 1)

	rows, err := us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (the turn-start upload only): %+v", len(rows), rows)
	}
	rel := filepath.Join(conv.ID, fmt.Sprintf("%d-1.png", msg.Seq))
	data, err := os.ReadFile(filepath.Join(dir, "users", handle, "attachments", rel))
	if err != nil {
		t.Fatalf("turn-start file missing: %v", err)
	}
	if string(data) != "AAA" {
		t.Fatalf("turn-start bytes = %q, want AAA (untouched by the no-op tail)", data)
	}
}

// TestDeleteConversationRemovesAttachments pins the delete sweep: removing
// the conversation removes its attachment directory (the disk half) — the
// P20 rows go with the conversation via the cascade (store test).
func TestDeleteConversationRemovesAttachments(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()

	const handle = "u1"
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("t", "m1")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := us.AppendMessage(conv.ID, roleUser, attachedImagesMarker(1), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	a.persistTurnAttachments(handle, conv.ID, msg, []TurnImage{{Name: "a.png", MimeType: "image/png", Data: []byte("AAA")}}, nil, 0)

	convDir := filepath.Join(dir, "users", handle, "attachments", conv.ID)
	if _, err := os.Stat(convDir); err != nil {
		t.Fatalf("attachment dir missing before delete: %v", err)
	}

	if err := a.DeleteConversation(context.Background(), handle, conv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatalf("attachment dir survived the delete (stat err = %v)", err)
	}
}
