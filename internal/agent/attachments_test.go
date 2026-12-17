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
	"strings"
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

// TestPersistMidTurnAttachmentsCarrierAttribution pins the STORAGE
// ATTRIBUTION: a mid-turn capture's P20 rows ride the assistant CARRIER
// row that generated it (stamped by addTurnImage from the round's ctx),
// not the turn's user row — the user row keeps only the user's own
// uploads, and the history render shows each capture under the
// generating round's tool rows. Global turn ordinals are kept (the file
// names + the P20 Ord), across several carriers; a capture with no
// carrier in the ctx falls back to the user row (TestPersistTurn
// AttachmentsDeviceCapture pins that path).
func TestPersistMidTurnAttachmentsCarrierAttribution(t *testing.T) {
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
	msg, err := us.AppendMessage(conv.ID, roleUser, "take screenshots", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Two rounds: one assistant carrier row each (the rows a capture's
	// P20 rows must land under).
	carrier1, err := us.AppendMessage(conv.ID, roleAssistant, "checking the first page", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	carrier2, err := us.AppendMessage(conv.ID, roleAssistant, "now the second", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// The turn's set the way runTurn builds it: the upload at turn start
	// (no carrier — the user's own), then one capture per round, each
	// while ITS round's carrier rides the ctx.
	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, newTurnImageSet([]TurnImage{
		{Name: "a.png", MimeType: "image/png", Data: []byte("AAA")},
	}))
	a.persistTurnAttachments(handle, conv.ID, msg, turnImagesFromContext(ctx), nil, 0)

	ctx = context.WithValue(ctx, ctxCarrierMsgIDKey, carrier1.ID)
	if n, ok := addTurnImage(ctx, TurnImage{Name: "shot-1.png", MimeType: "image/png", Data: []byte("CAP1"), Source: "browser"}); !ok || n != 2 {
		t.Fatalf("capture 1: n=%d ok=%v, want 2/true", n, ok)
	}
	ctx = context.WithValue(ctx, ctxCarrierMsgIDKey, carrier2.ID)
	if n, ok := addTurnImage(ctx, TurnImage{Name: "shot-2.png", MimeType: "image/png", Data: []byte("CAP2"), Source: "browser"}); !ok || n != 3 {
		t.Fatalf("capture 2: n=%d ok=%v, want 3/true", n, ok)
	}

	// The stamp: each mid-turn image carries the carrier it was taken
	// under (the explicit field would have won; these came from the ctx).
	full := turnImagesFromContext(ctx)
	if len(full) != 3 {
		t.Fatalf("full set = %d, want 3 (upload + 2 captures)", len(full))
	}
	if full[0].CarrierMsgID != 0 || full[1].CarrierMsgID != carrier1.ID || full[2].CarrierMsgID != carrier2.ID {
		t.Fatalf("carrier stamps = [%d %d %d], want [0 %d %d]", full[0].CarrierMsgID, full[1].CarrierMsgID, full[2].CarrierMsgID, carrier1.ID, carrier2.ID)
	}

	// The TAIL pass (the turn-end defer): attributes each capture to its
	// carrier row.
	a.persistMidTurnAttachments(ctx, handle, conv.ID, msg, 1)

	check := func(rowID int64, want string) {
		rows, err := us.AttachmentsForMessage(rowID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("row %d: %d attachment rows, want 1: %+v", rowID, len(rows), rows)
		}
		r := rows[0]
		if r.Kind != "image" || r.Name != want {
			t.Fatalf("row %d: image = %+v, want name %s", rowID, r, want)
		}
		rel := filepath.Join(conv.ID, filepath.Base(r.RelPath))
		data, err := os.ReadFile(filepath.Join(dir, "users", handle, "attachments", rel))
		if err != nil {
			t.Fatalf("row %d: file missing at %s: %v", rowID, r.RelPath, err)
		}
		switch want {
		case "a.png":
			if r.Ord != 1 || string(data) != "AAA" || !strings.Contains(r.RelPath, fmt.Sprintf("%d-1.png", msg.Seq)) {
				t.Fatalf("row %d: upload = ord %d rel %s bytes %q, want ord 1 <seq>-1.png AAA", rowID, r.Ord, r.RelPath, data)
			}
		case "shot-1.png":
			if r.Ord != 2 || string(data) != "CAP1" || !strings.Contains(r.RelPath, fmt.Sprintf("%d-2.png", msg.Seq)) {
				t.Fatalf("row %d: capture 1 = ord %d rel %s bytes %q, want ord 2 <seq>-2.png CAP1", rowID, r.Ord, r.RelPath, data)
			}
		case "shot-2.png":
			if r.Ord != 3 || string(data) != "CAP2" || !strings.Contains(r.RelPath, fmt.Sprintf("%d-3.png", msg.Seq)) {
				t.Fatalf("row %d: capture 2 = ord %d rel %s bytes %q, want ord 3 <seq>-3.png CAP2", rowID, r.Ord, r.RelPath, data)
			}
		}
	}
	check(msg.ID, "a.png") // the user row keeps ONLY the upload
	check(carrier1.ID, "shot-1.png")
	check(carrier2.ID, "shot-2.png")

	// The display path: the carrier rows' captures ride their
	// ConversationMessage (the UI renders the grid under the round's
	// tool rows), the user row's attachment is its upload.
	msgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	out := displayMessages(us, msgs)
	byID := map[int64]ConversationMessage{}
	for _, cm := range out {
		byID[cm.ID] = cm
	}
	if got := len(byID[msg.ID].Attachments); got != 1 || byID[msg.ID].Attachments[0].Name != "a.png" {
		t.Fatalf("display user row attachments = %+v, want the upload only", byID[msg.ID].Attachments)
	}
	for cid, want := range map[int64]string{carrier1.ID: "shot-1.png", carrier2.ID: "shot-2.png"} {
		cm := byID[cid]
		if len(cm.Attachments) != 1 || cm.Attachments[0].Name != want {
			t.Fatalf("display carrier %d attachments = %+v, want %s", cid, cm.Attachments, want)
		}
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

// TestPersistMidTurnAttachmentsScratchPointer pins the capture half of
// the tail pass's path standard: a Path-set capture (the .device-shots
// file written at capture time) persists as a ROW-ONLY pointer — the
// user-dir-relative scratch path (dot-prefixed), no workspace, and no
// byte copy into the conversation's attachments dir.
func TestPersistMidTurnAttachmentsScratchPointer(t *testing.T) {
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

	// The scratch file as device_screen would have written it (any
	// bytes — the pointer row does not sniff content).
	shot := filepath.Join(dir, "users", handle, ".device-shots", conv.ID, "1700000000-1.png")
	if err := os.MkdirAll(filepath.Dir(shot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shot, []byte("SHOT"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, newTurnImageSet([]TurnImage{
		{Name: "screenshot-studio", MimeType: "image/png", Path: shot, Source: "device"},
	}))

	// startCount 0: the snapshot is empty, so the capture is a
	// mid-turn addition (the tail pass's whole job).
	a.persistMidTurnAttachments(ctx, handle, conv.ID, msg, 0)

	rows, err := us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1: %+v", len(rows), rows)
	}
	r := rows[0]
	wantRel := ".device-shots/" + conv.ID + "/1700000000-1.png"
	if r.Kind != "image" || r.RelPath != wantRel || r.WorkspaceID != "" || r.Ord != 1 {
		t.Fatalf("row = %+v, want the row-only pointer (rel %s, no workspace, ord 1)", r, wantRel)
	}

	// No byte copy: the conversation's attachments dir is untouched.
	if _, err := os.Stat(filepath.Join(dir, "users", handle, "attachments", conv.ID)); !os.IsNotExist(err) {
		t.Fatalf("the scratch pointer must not copy the file into the conversation's attachments dir")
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
	msg, err := us.AppendMessage(conv.ID, roleUser, attachedImagesMarker([]TurnImage{{Name: "a.png"}}), "", "", nil)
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

// TestPersistPointerAttachment pins the POINTER-row contract (the
// image-path standard): a chat upload (Path set, Data empty) persists a
// P20 row that POINTS at the workspace file (workspace_id + the
// workspace-relative rel_path, the size from a stat, no sha — the content
// is the workspace file's to fingerprint) and copies NO bytes into the
// conversation's attachments dir (the file is the user's workspace file —
// a conversation delete does not take it).
func TestPersistPointerAttachment(t *testing.T) {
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

	// The upload's landing: the active (harness-seed) workspace's
	// attachments/ dir. No container backend in the test — the server
	// path IS the user-environment path.
	wsID, ok := harnessWorkspaceID(us)
	if !ok {
		t.Fatal("no harness workspace seeded")
	}
	ws, err := us.GetWorkspace(wsID)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(ws.FolderPath, "attachments", "cat.png")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// The user row carries the marker the upload response's path names.
	msg, err := us.AppendMessage(conv.ID, roleUser, storedUserText("", []TurnImage{{Name: "cat.png", MimeType: "image/png", Path: file}}, nil), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	a.persistTurnAttachments(handle, conv.ID, msg, []TurnImage{{Name: "cat.png", MimeType: "image/png", Path: file}}, nil, 0)

	rows, err := us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1: %+v", len(rows), rows)
	}
	r := rows[0]
	if r.Kind != "image" || r.WorkspaceID != wsID || r.RelPath != "attachments/cat.png" {
		t.Fatalf("pointer row = %+v, want the workspace pointer (workspace_id + the workspace-relative rel_path)", r)
	}
	if r.Name != "cat.png" || r.Mime != "image/png" {
		t.Fatalf("pointer row name/mime = %q/%q", r.Name, r.Mime)
	}
	if r.Size != int64(len(pngBytes)) {
		t.Fatalf("pointer row size = %d, want the stat size %d", r.Size, len(pngBytes))
	}
	if r.SHA256 != "" {
		t.Fatalf("pointer row sha = %q, want empty (the content is the workspace file's to fingerprint)", r.SHA256)
	}
	// No byte copy in the conversation's attachments dir.
	convDir := filepath.Join(dir, "users", handle, "attachments", conv.ID)
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatalf("a pointer row must not copy bytes (conv attachment dir stat err = %v)", err)
	}
}
