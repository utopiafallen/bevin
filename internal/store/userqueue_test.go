package store

import (
	"strings"
	"testing"
)

// TestUserMessageQueue is the store-level half of the user message queue
// (P27): FIFO enqueue/peek/list, the head's held flag gates nothing at the
// store level (delivery policy is the agent's), edit/cancel/mark-delivered
// only touch QUEUED rows, and the delivered/canceled rows survive as
// lifecycle records (the P23 idiom) without leaving the FIFO.
func TestUserMessageQueue(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()

	conv, err := us.CreateConversation("queued conv", "m")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// An empty message (no content, images, or location) is rejected.
	if _, err := us.EnqueueUserMessage(conv.ID, "", nil, nil, ""); err == nil {
		t.Fatal("an empty queued message must be rejected")
	}
	// Enqueue into an unknown conversation is rejected.
	if _, err := us.EnqueueUserMessage("nope", "hi", nil, nil, ""); err == nil {
		t.Fatal("enqueue into an unknown conversation must fail")
	}

	// FIFO: three plain rows, then one with a location, one with images.
	m1, err := us.EnqueueUserMessage(conv.ID, "first", nil, nil, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if m1.State != QueuedUserQueued {
		t.Fatalf("a fresh row must be queued: %+v", m1)
	}
	m2, err := us.EnqueueUserMessage(conv.ID, "second", nil, nil, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	m3, err := us.EnqueueUserMessage(conv.ID, "third", nil, nil, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	loc := &QueuedLocation{Lat: 37.7, Lon: -122.4, AccuracyM: 12.4}
	m4, err := us.EnqueueUserMessage(conv.ID, "with loc", loc, nil, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	imgs := []QueuedImage{{Name: "a.png", MimeType: "image/png", Data: "aGVsbG8="}}
	m5, err := us.EnqueueUserMessage(conv.ID, "with img", nil, imgs, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// The head is the oldest; the list is FIFO.
	head, err := us.PeekQueuedUserMessage(conv.ID)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if head == nil || head.ID != m1.ID || head.Content != "first" {
		t.Fatalf("head must be the oldest row: %+v", head)
	}
	list, err := us.ListQueuedUserMessages(conv.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 5 {
		t.Fatalf("the list must have 5 rows: %+v", list)
	}
	for i, want := range []string{"first", "second", "third", "with loc", "with img"} {
		if list[i].Content != want {
			t.Fatalf("list[%d] = %q, want %q", i, list[i].Content, want)
		}
	}

	// The location + images round-trip.
	if m4.Location == nil || m4.Location.Lat != 37.7 || m4.Location.AccuracyM != 12.4 {
		t.Fatalf("location round-trip: %+v", m4.Location)
	}
	if len(m5.Images) != 1 || m5.Images[0].Data != "aGVsbG8=" {
		t.Fatalf("images round-trip: %+v", m5.Images)
	}

	// Edit only rewrites QUEUED rows (content/location/images replace).
	if err := us.EditQueuedUserMessage(m2.ID, "second (edited)", nil, nil); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	edited, err := us.GetQueuedUserMessage(m2.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if edited.Content != "second (edited)" {
		t.Fatalf("edit not applied: %+v", edited)
	}
	// An empty edit is rejected.
	if err := us.EditQueuedUserMessage(m2.ID, "", nil, nil); err == nil {
		t.Fatal("an empty edit must be rejected")
	}

	// held: set + read back; only QUEUED rows can be held.
	if err := us.SetQueuedUserMessageHeld(m1.ID, true); err != nil {
		t.Fatalf("SetHeld: %v", err)
	}
	head2, _ := us.PeekQueuedUserMessage(conv.ID)
	if head2 == nil || !head2.Held {
		t.Fatalf("the head must be held: %+v", head2)
	}
	if err := us.SetQueuedUserMessageHeld(m1.ID, false); err != nil {
		t.Fatalf("SetHeld release: %v", err)
	}
	head3, _ := us.PeekQueuedUserMessage(conv.ID)
	if head3 == nil || head3.Held {
		t.Fatalf("the hold must be released: %+v", head3)
	}

	// Mark-delivered only touches QUEUED rows and stamps delivered_at; the
	// row LEAVES the FIFO (the peek skips to the next row) but stays in the
	// table as a lifecycle record.
	if err := us.MarkQueuedUserMessageDelivered(m1.ID); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	got, err := us.GetQueuedUserMessage(m1.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != QueuedUserDelivered || got.DeliveredAt == "" {
		t.Fatalf("delivered stamp: %+v", got)
	}
	head4, err := us.PeekQueuedUserMessage(conv.ID)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if head4 == nil || head4.ID != m2.ID {
		t.Fatalf("after delivery the head must advance to the next row: %+v", head4)
	}
	if err := us.MarkQueuedUserMessageDelivered(m1.ID); err == nil {
		t.Fatal("marking an already-delivered row must fail")
	}

	// Cancel drops a QUEUED row from the FIFO (canceled lifecycle record).
	if err := us.CancelQueuedUserMessage(m3.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	list2, err := us.ListQueuedUserMessages(conv.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	// m1 delivered, m3 canceled -> the live FIFO is m2, m4, m5.
	if len(list2) != 3 || list2[0].ID != m2.ID || list2[1].ID != m4.ID || list2[2].ID != m5.ID {
		t.Fatalf("the live FIFO must skip delivered/canceled rows: %+v", list2)
	}
	if err := us.CancelQueuedUserMessage(m3.ID); err == nil {
		t.Fatal("canceling a canceled row must fail")
	}

	// A deleted conversation cascades the queue rows.
	delConv, err := us.CreateConversation("doomed", "m")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := us.EnqueueUserMessage(delConv.ID, "doomed msg", nil, nil, ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := us.DeleteConversation(delConv.ID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	if _, err := us.PeekQueuedUserMessage(delConv.ID); err != nil {
		t.Fatalf("Peek after delete: %v", err)
	}
}

// TestUserMessageQueueContentPrefix guards the marker-free contract: the
// queued content is stored verbatim (the image/location markers are built
// by the agent at delivery, not at enqueue).
func TestUserMessageQueueContentVerbatim(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()
	conv, err := us.CreateConversation("verbatim", "m")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	orig := "hello [location shared: 1.00000, 2.00000] world"
	m, err := us.EnqueueUserMessage(conv.ID, orig, nil, nil, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if m.Content != orig || !strings.Contains(m.Content, "[location shared:") {
		t.Fatalf("content must be stored verbatim: %q", m.Content)
	}
}

// TestUserMessageQueueClientToken is the store-level half of the row-
// identity contract: the client token the send POST names rides the P27
// row (the key the UNCONFIRMED send's remove cancels by), survives an
// edit (the identity outlives the content), and is scoped to the
// conversation (a token names nothing in another conversation's queue).
func TestUserMessageQueueClientToken(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()

	conv, err := us.CreateConversation("token conv", "m")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	conv2, err := us.CreateConversation("token conv 2", "m")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	tok := "p-abc-123"
	m, err := us.EnqueueUserMessage(conv.ID, "with token", nil, nil, tok)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if m.ClientToken != tok {
		t.Fatalf("token round-trip: %q, want %q", m.ClientToken, tok)
	}

	// A tokenless row (an old client) carries the empty string.
	m2, err := us.EnqueueUserMessage(conv.ID, "no token", nil, nil, "")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if m2.ClientToken != "" {
		t.Fatalf("a tokenless row must have an empty token: %q", m2.ClientToken)
	}

	// An edit rewrites the content but NOT the token (the row's identity
	// outlives its text).
	if err := us.EditQueuedUserMessage(m.ID, "with token (edited)", nil, nil); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	edited, err := us.GetQueuedUserMessage(m.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if edited.ClientToken != tok {
		t.Fatalf("the edit must keep the token: %q", edited.ClientToken)
	}

	// Cancel by token drops the queued row (canceled lifecycle record).
	if err := us.CancelQueuedUserMessageByToken(conv.ID, tok); err != nil {
		t.Fatalf("CancelByToken: %v", err)
	}
	got, err := us.GetQueuedUserMessage(m.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != QueuedUserCanceled {
		t.Fatalf("cancel by token must mark the row canceled: %+v", got)
	}
	// The row is out of the live FIFO (the survivor is the only row left).
	list, err := us.ListQueuedUserMessages(conv.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != m2.ID {
		t.Fatalf("the live FIFO must hold only the survivor: %+v", list)
	}

	// A second cancel of the same token (it named nothing still queued)
	// fails — the caller treats it as "nothing to remove".
	if err := us.CancelQueuedUserMessageByToken(conv.ID, tok); err == nil {
		t.Fatal("canceling the same token twice must fail")
	}
	if err := us.CancelQueuedUserMessageByToken(conv.ID, "nope"); err == nil {
		t.Fatal("an unknown token must fail")
	}
	if err := us.CancelQueuedUserMessageByToken(conv.ID, ""); err == nil {
		t.Fatal("an empty token must fail")
	}

	// Conversation scope: a row in another conversation under the same
	// token is invisible to this conversation's cancel.
	m3, err := us.EnqueueUserMessage(conv2.ID, "elsewhere", nil, nil, tok)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := us.CancelQueuedUserMessageByToken(conv.ID, tok); err == nil {
		t.Fatal("a token must not reach another conversation's queue")
	}
	if err := us.CancelQueuedUserMessageByToken(conv2.ID, tok); err != nil {
		t.Fatalf("cancel in the row's own conversation: %v", err)
	}
	got3, err := us.GetQueuedUserMessage(m3.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got3.State != QueuedUserCanceled {
		t.Fatalf("the own-conversation cancel must land: %+v", got3)
	}
}
