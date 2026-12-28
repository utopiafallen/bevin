package agent

// The user message queue's DELIVERY side (the P27 rows are the store's;
// this is the agent's seam that turns a queued row into a P3 message row
// at the right moment). See internal/store/userqueue.go for the queue
// itself and the design log's USER MESSAGE QUEUE section for the rules.
//
// The one delivery rule: at every assistant-message boundary of a running
// turn (the tool-batch tail, the final-answer decision point, the
// no-progress stop decision point), the head of the conversation's queue
// is delivered unless it is held (an in-progress edit); each MID-TURN
// delivery is preceded by the steering header row (midTurnSteerHeader —
// the harness's own instruction to respond to the steering message and
// continue the work). A turn start also delivers the queue's head (the
// interactive turns — strict FIFO, so a survivor row from an earlier
// errored/aborted turn leads and the just-sent row rides the first
// boundary) — with no header (the row is the turn's input, not steering
// of in-flight work). The next request build
// re-reads history from the store, so a delivered row rides the next model
// call with no builder change — the wire is a strict prefix extension and
// the KV cache holds.

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"strings"

	"github.com/utopiafallen/bevin/internal/store"
)

// errQueuedCanceled is returned by a turn whose queued message was
// deleted (or already delivered) while the turn waited for its slot — the
// turn carries no user message and ends before anything runs.
var errQueuedCanceled = errors.New("queued message canceled before the turn started")

// IsQueuedCanceled reports whether err is the turn-start delivery's
// canceled sentinel (the server maps it to a quiet no-op reply).
func IsQueuedCanceled(err error) bool { return errors.Is(err, errQueuedCanceled) }

// SetQueueDeliveryHook wires the server's nudge seam (a queued user
// message's DELIVERY — the field above). Production wires it in
// NewNormal (the "queue" nudge broadcast); tests may capture it.
func (a *Agent) SetQueueDeliveryHook(fn func(handle, convID string)) {
	a.onQueueDelivery = fn
}

// storedUserText is the transcript text of a user message: the content
// plus the attachment/location markers. The transcript must carry the
// attached images on EVERY turn the user attached them (the marker names
// each by its path — the perception tools' addressing argument — or its
// name for a bytes-only legacy row), and the precise location rides as
// its marker line (the geo tools use the exact coordinates). The queue's
// turn-start delivery and the mid-loop injection both build the row's
// text here, so the two paths persist byte-identical rows.
func storedUserText(content string, images []TurnImage, loc *TurnLocation) string {
	storedText := content
	if len(images) > 0 {
		if strings.TrimSpace(storedText) == "" {
			storedText = attachedImagesMarker(images)
		} else {
			storedText += "\n" + attachedImagesMarker(images)
		}
	}
	if loc != nil {
		if strings.TrimSpace(storedText) == "" {
			storedText = locationMarker(loc)
		} else {
			storedText += "\n" + locationMarker(loc)
		}
	}
	return storedText
}

// queuedImagesToTurnImages lifts a queue row's images into the turn's
// image set. The PATH form (current — the file is in the workspace, the
// bytes are read on demand at perception) is a plain lift; the BASE64
// form (a row an older build enqueued mid-flight) is decoded the legacy
// way — its marker falls back to the name (the image is no longer
// addressable by path, a graceful upgrade edge, not a bridge). The P20
// attachment rows are written from these at delivery — the same
// persistTurnAttachments path as a direct send. A corrupt legacy row's
// image is dropped, not a turn failure.
func queuedImagesToTurnImages(imgs []store.QueuedImage) []TurnImage {
	out := make([]TurnImage, 0, len(imgs))
	for _, im := range imgs {
		if im.Path != "" {
			out = append(out, TurnImage{Name: im.Name, MimeType: im.MimeType, Path: im.Path, Source: im.Source})
			continue
		}
		data, err := base64.StdEncoding.DecodeString(im.Data)
		if err != nil {
			continue
		}
		out = append(out, TurnImage{Name: im.Name, MimeType: im.MimeType, Data: data, Source: im.Source})
	}
	return out
}

// queuedLocationToTurnLocation lifts a queue row's location into the
// agent's type (nil passes through).
func queuedLocationToTurnLocation(l *store.QueuedLocation) *TurnLocation {
	if l == nil {
		return nil
	}
	return &TurnLocation{Lat: l.Lat, Lon: l.Lon, AccuracyM: l.AccuracyM}
}

// deliverableHead is the queue head if it can be delivered at this
// boundary: the head row, or nil (empty queue or held head — the turn
// continues as-is).
func deliverableHead(us *store.UserStore, convID string) (*store.QueuedUserMessage, error) {
	head, err := us.PeekQueuedUserMessage(convID)
	if err != nil {
		return nil, err
	}
	if head == nil || head.Held {
		return nil, nil
	}
	return head, nil
}

// midTurnSteerHeader is the MID-TURN STEERING row: the UI-hidden
// roleCheckin row that PRECEDES a queued user row delivered mid-turn. It
// tells the model the following user message is steering input that
// landed while work was in flight — respond to it and CONTINUE the work,
// stopping only when the user explicitly asked (stop or pause). The
// user's text is never rewritten (the header is its own harness row,
// exactly the no-progress check-in's shape: a user-role wire message,
// filtered from the chat display, visible on the forensics page). It is
// appended ONLY through persistDeliveredHead — the mid-turn delivery
// seam (the tool-batch tail, the final-answer extension, the stop
// rescind): the turn-start path (a queued row that IS the turn's input)
// persists the user row inline and gets no header (there is no in-flight
// work to continue — the turn is the response to that message).
const midTurnSteerHeader = "Mid-turn steering message received from the user: a new user message follows. Respond to it and continue your work — stop your work only if the user explicitly asked you to stop or pause."

// persistDeliveredHead turns an already-SELECTED queue row into the P3
// user row, PRECEDED by the mid-turn steering header (the
// midTurnSteerHeader roleCheckin row — see its comment): the
// marker-carrying transcript text, the image attachments (the same
// persistTurnAttachments path as a direct send — the P20 rows live under
// this message row), then the delivered mark and the client nudge. The
// rows are durable at this point; a mark failure only risks a
// re-delivery later, so it is logged, not returned.
func (a *Agent) persistDeliveredHead(ctx context.Context, us *store.UserStore, handle, convID string, conv *store.Conversation, head *store.QueuedUserMessage) error {
	if _, err := us.AppendMessage(convID, roleCheckin, midTurnSteerHeader, "", "", nil); err != nil {
		return err
	}
	loc := queuedLocationToTurnLocation(head.Location)
	images := queuedImagesToTurnImages(head.Images)
	// AppendMessageWithClientToken: the row-identity contract the
	// turn-start path already honors (see there) — the mid-turn row
	// carries the send's client token, so the client's pull binds the
	// commit to the queued row's element by key. A content match cannot:
	// the persisted text carries the attachment/location marker lines the
	// chip's raw content doesn't, so image and location sends never
	// solidified in place and their pulled rows mis-placed (stuck in the
	// queue area until a later sync).
	userMsg, err := us.AppendMessageWithClientToken(convID, roleUser, storedUserText(head.Content, images, loc), "", "", nil, head.DeliveryToken())
	if err != nil {
		return err
	}
	a.indexMessage(ctx, handle, userMsg, conv.Title)
	a.persistTurnAttachments(handle, convID, userMsg, images, loc, 0)
	if err := us.MarkQueuedUserMessageDelivered(head.ID); err != nil {
		// The row is durable (the transcript is consistent); the mark
		// failing would re-deliver the row next time — log, don't fail
		// the turn.
		log.Printf("bevin: queue delivered-mark %s %d: %v", convID, head.ID, err)
	}
	if a.onQueueDelivery != nil {
		a.onQueueDelivery(handle, convID)
	}
	return nil
}

// deliverQueuedHead delivers the head of the conversation's queued user
// messages (P27) at this boundary — the tool-batch tail and the
// no-progress stop point. Returns false when the queue is empty or the
// head is held — the turn continues as-is. The next request build
// re-reads history from the store, so the row rides the next model call
// with no builder change. (The final-answer boundary uses
// deliverableHead + persistDeliveredHead separately — the answer row must
// be persisted BEFORE the injected row, or the wire prefix stops being a
// strict extension and the KV cache drops.)
func (a *Agent) deliverQueuedHead(ctx context.Context, us *store.UserStore, handle, convID string, conv *store.Conversation) (bool, error) {
	head, err := deliverableHead(us, convID)
	if err != nil || head == nil {
		return false, err
	}
	return true, a.persistDeliveredHead(ctx, us, handle, convID, conv, head)
}
