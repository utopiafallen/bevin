package store

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestAttachmentPutGetBatch pins the P20 CRUD contract: one row per
// attachment (image or location), the ord order on read, the batch form
// the display path uses, and the cascade — a conversation delete takes
// its attachments with it.
func TestAttachmentPutGetBatch(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer us.Close()

	conv, err := us.CreateConversation("t", "m1")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := us.AppendMessage(conv.ID, "user", "hi", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	a1, err := us.PutAttachment(msg.ID, Attachment{Kind: "image", Ord: 1, Name: "a.png", Mime: "image/png", Size: 12, SHA256: "aa", RelPath: conv.ID + "/0-1.png"})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := us.PutAttachment(msg.ID, Attachment{Kind: "image", Ord: 2, Name: "b.jpg", Mime: "image/jpeg", Size: 3, SHA256: "bb", RelPath: conv.ID + "/0-2.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"lat": 47.62, "lon": -122.35, "accuracy_m": 10.0})
	a3, err := us.PutAttachment(msg.ID, Attachment{Kind: "location", Ord: 1, Payload: string(payload), SHA256: "cc"})
	if err != nil {
		t.Fatal(err)
	}
	if a1.ID == 0 || a2.ID == a1.ID || a3.ID == a2.ID {
		t.Fatalf("ids not assigned: %d %d %d", a1.ID, a2.ID, a3.ID)
	}
	if a1.Source != "upload" {
		t.Fatalf("default source = %q, want upload", a1.Source)
	}

	// GetAttachment returns the row with its fields intact.
	g, err := us.GetAttachment(a1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if g.MessageID != msg.ID || g.Kind != "image" || g.Ord != 1 || g.Name != "a.png" ||
		g.Mime != "image/png" || g.Size != 12 || g.SHA256 != "aa" || g.RelPath != conv.ID+"/0-1.png" {
		t.Fatalf("GetAttachment = %+v", g)
	}

	// AttachmentsForMessage: all three, images in ord order first
	// (the display order — the client filters by kind).
	list, err := us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("list = %d rows, want 3", len(list))
	}
	var imageRows []Attachment
	for _, r := range list {
		if r.Kind == "image" {
			imageRows = append(imageRows, r)
		}
	}
	if len(imageRows) != 2 || imageRows[0].ID != a1.ID || imageRows[1].ID != a2.ID {
		t.Fatalf("image rows out of order: %+v", imageRows)
	}

	// The batch form: one query over several messages (a message with no
	// attachments is absent from the map, not an empty group).
	msg2, err := us.AppendMessage(conv.ID, "user", "more", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := us.AttachmentsForMessages([]int64{msg.ID, msg2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || len(m[msg.ID]) != 3 {
		t.Fatalf("batch = %d messages, want 1 with 3 rows", len(m))
	}
	if _, ok := m[msg2.ID]; ok {
		t.Fatal("a message without attachments must be absent from the batch result")
	}

	// Empty input: empty result, no query.
	if m, err := us.AttachmentsForMessages(nil); err != nil || len(m) != 0 {
		t.Fatalf("empty batch = %v, %v", m, err)
	}

	// The cascade: a conversation delete takes its attachments.
	if err := us.DeleteConversation(conv.ID); err != nil {
		t.Fatal(err)
	}
	list, err = us.AttachmentsForMessage(msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("rows survived the conversation delete: %d", len(list))
	}
}

// TestAttachmentUnknownID pins the ErrNotFound form (the API layer turns it
// into a 404).
func TestAttachmentUnknownID(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer us.Close()
	if _, err := us.GetAttachment(99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAttachment(99) err = %v, want ErrNotFound", err)
	}
	if _, err := us.GetAttachment(0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAttachment(0) err = %v, want ErrNotFound", err)
	}
}
