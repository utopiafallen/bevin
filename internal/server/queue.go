package server

// The user message queue's HTTP surface (the P27 rows are the store's, the
// delivery is the agent's seam — see internal/store/userqueue.go and
// internal/agent/queue.go). The rules: every send ENQUEUEs first; a turn
// starts only from an idle conversation (the busy conversation's send
// replies with the queue state — no hanging stream); any queued row is
// editable/deletable from any client while it is queued, and a held row
// (an in-progress edit) is never delivered. The "queue" nudge is the
// multi-device sync for the strip (doSync-style reconcile: the clients
// re-pull the queue + the conversation on it).

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/store"
)

// queueNudge broadcasts the "queue" nudge: the conversation's queue
// changed (an enqueue, an edit, a hold flip, a delete, a delivery) — the
// clients re-pull the strip (and the conversation — a delivery is new
// history; the "message" nudge for the delivered P3 row fires separately
// through the store's AfterAppend hook). Non-blocking, like the other
// nudges.
func (a *App) queueNudge(handle, convID string) {
	a.events.broadcast(handle, event{Type: "queue", ConversationID: convID})
}

// turnQueueRows lists the conversation's QUEUED rows (the delivered/canceled
// states are terminal — the strip shows the live queue only). A store
// failure returns an empty list (the strip degrades to empty, like the
// pending-agent-messages read in getMessages — a read never 500s a view).
// The rows' PATH-form images get their SERVED URL here (the API layer's
// job, like the attachment URLs in getMessages): the queued row carries
// the user-environment path — an address the browser cannot resolve —
// and the grid renders from the workspace's raw file endpoint instead.
func (a *App) turnQueueRows(handle, convID string) []store.QueuedUserMessage {
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return nil
	}
	rows, err := us.ListQueuedUserMessages(convID)
	if err != nil {
		log.Printf("queue list %s %s: %v", handle, convID, err)
		return nil
	}
	for i := range rows {
		rows[i].ClientToken = rows[i].DeliveryToken()
		for j := range rows[i].Images {
			im := &rows[i].Images[j]
			if im.Path == "" || im.URL != "" {
				continue
			}
			if wsID, rel := a.ag.ChatImageWorkspacePath(handle, im.Path); wsID != "" {
				im.URL = "/api/workspaces/" + wsID + "/files/raw?path=" + url.QueryEscape(rel)
			}
		}
	}
	return rows
}

// enqueueChatMessage persists a POSTed chat message as a P27 queue row
// (the turn's input is read from the row at the turn's start — an edit
// or delete that lands while the turn waits for its slot wins). The
// images ride the row as their PATH (the image-path standard — the file
// is in the workspace, the bytes are read on demand at perception; a
// bytes-form image would ride its base64 instead) — the P20 attachment
// rows are keyed by the MESSAGE row, which exists only at delivery. The
// "queue" nudge fires on every enqueue — the sender's other clients see
// the chip appear. clientToken is the client's name for the row (the
// ROW-IDENTITY contract — the optimistic row's data-pid; "" when the
// client sent none).
func (a *App) enqueueChatMessage(handle, convID, content string, images []agent.TurnImage, loc *agent.TurnLocation, clientToken string) (*store.QueuedUserMessage, error) {
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return nil, err
	}
	qimgs := make([]store.QueuedImage, 0, len(images))
	for _, im := range images {
		qimgs = append(qimgs, store.QueuedImage{Name: im.Name, MimeType: im.MimeType, Path: im.Path, Data: base64.StdEncoding.EncodeToString(im.Data), Source: im.Source})
	}
	var qloc *store.QueuedLocation
	if loc != nil {
		qloc = &store.QueuedLocation{Lat: loc.Lat, Lon: loc.Lon, AccuracyM: loc.AccuracyM}
	}
	row, err := us.EnqueueUserMessage(convID, content, qloc, qimgs, clientToken)
	if err != nil {
		return nil, err
	}
	// A user post reopens a closed (archived) conversation: the archive is
	// the list's visibility state (no send path checks it), so the post IS
	// the restore — the row landed in a stamped conversation, clear the
	// stamp and nudge the list (every tab of the user moves the row back
	// to the active section). A stamp-clear failure never fails the send
	// (the row is in; the chat just stays listed as archived until the
	// next restore).
	if conv, cerr := us.GetConversation(convID); cerr == nil && conv.ArchivedAt != nil {
		if aerr := us.SetConversationArchived(convID, false); aerr != nil {
			log.Printf("reopen on send %s %s: %v", handle, convID, aerr)
		} else {
			a.events.broadcast(handle, event{Type: "conversation", ConversationID: convID, Action: "updated"})
		}
	}
	a.queueNudge(handle, convID)
	return row, nil
}

// queueGetRow loads a queue row and verifies it belongs to the NAMED
// conversation (a row id from another conversation is a 404 — the strip
// is per conversation, and a cross-conversation id is not a state
// change). ok=false is the 404 (not found or wrong conversation);
// busy=true is the 409 (the row is no longer queued — it was delivered
// or canceled by the time the edit landed).
func (a *App) queueGetRow(handle, convID string, qid int64) (row *store.QueuedUserMessage, notFound, busy bool) {
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return nil, false, false
	}
	row, err = us.GetQueuedUserMessage(qid)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || row == nil {
			return nil, true, false
		}
		return nil, false, false
	}
	if row.ConversationID != convID || row.State != store.QueuedUserQueued {
		if row.ConversationID != convID {
			return nil, true, false
		}
		return row, false, true
	}
	return row, false, false
}

// listQueue is GET /api/conversations/{id}/queue: the conversation's
// live queue (the strip's data — FIFO order, head first).
func (a *App) listQueue(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	if _, err := us.GetConversation(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	version, verr := a.ag.ConversationStateVersion(u.Handle, r.PathValue("id"))
	if verr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": verr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queue": a.turnQueueRows(u.Handle, r.PathValue("id")), "state_version": version})
}

// editQueueRow is PATCH /api/conversations/{id}/queue/{qid}: the full
// row body (content + attachments + location — the client's edit box
// sends what it holds). A row that stopped being queued in the meantime
// (delivered to a turn's boundary, or deleted) is a 409: the edit lost
// the race, and the strip's re-pull shows why.
func (a *App) editQueueRow(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	qid, err := strconv.ParseInt(r.PathValue("qid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid queue row id"})
		return
	}
	var req struct {
		Content  string        `json:"content"`
		Images   []chatImage   `json:"images"`
		Location *chatLocation `json:"location"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChatBodyBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Content == "" && len(req.Images) == 0 && req.Location == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a message, an image attachment, or a location is required"})
		return
	}
	row, notFound, busy := a.queueGetRow(u.Handle, r.PathValue("id"), qid)
	if notFound {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "queue row not found"})
		return
	}
	if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this message already left the queue"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	images, err := a.resolveChatImages(u, us, r.PathValue("id"), req.Images)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errImageTooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	loc, err := decodeChatLocation(req.Location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	qimgs := make([]store.QueuedImage, 0, len(images))
	for _, im := range images {
		qimgs = append(qimgs, store.QueuedImage{Name: im.Name, MimeType: im.MimeType, Path: im.Path, Data: base64.StdEncoding.EncodeToString(im.Data), Source: im.Source})
	}
	var qloc *store.QueuedLocation
	if loc != nil {
		qloc = &store.QueuedLocation{Lat: loc.Lat, Lon: loc.Lon, AccuracyM: loc.AccuracyM}
	}
	if err := us.EditQueuedUserMessage(qid, req.Content, qloc, qimgs); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "queue row not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.queueNudge(u.Handle, r.PathValue("id"))
	_ = row
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queue": a.turnQueueRows(u.Handle, r.PathValue("id"))})
}

// holdQueueRow is POST /api/conversations/{id}/queue/{qid}/hold
// {held: bool}: the in-progress-edit marker. The client holds a row when
// it opens the edit box and un-holds it when the edit commits or
// cancels. Only the HEAD's held state gates delivery (editing a later
// row never blocks its head), and the hold is per-row (a second client
// un-holding its own row cannot release the first client's edit — last
// writer wins is the documented contract; the race is a cosmetic one).
func (a *App) holdQueueRow(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	qid, err := strconv.ParseInt(r.PathValue("qid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid queue row id"})
		return
	}
	var req struct {
		Held bool `json:"held"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "held (bool) is required"})
		return
	}
	if _, notFound, busy := a.queueGetRow(u.Handle, r.PathValue("id"), qid); notFound {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "queue row not found"})
		return
	} else if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this message already left the queue"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	if err := us.SetQueuedUserMessageHeld(qid, req.Held); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "queue row not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.queueNudge(u.Handle, r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queue": a.turnQueueRows(u.Handle, r.PathValue("id"))})
}

// deleteQueueRow is DELETE /api/conversations/{id}/queue/{qid}: the row
// is canceled (its queued images die with it — they were never persisted
// to P20, which happens at delivery). A delivery that beat the delete is
// a 409 (the message is in the transcript — it cannot be unsent).
func (a *App) deleteQueueRow(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	qid, err := strconv.ParseInt(r.PathValue("qid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid queue row id"})
		return
	}
	if _, notFound, busy := a.queueGetRow(u.Handle, r.PathValue("id"), qid); notFound {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "queue row not found"})
		return
	} else if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this message already left the queue"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	if err := us.CancelQueuedUserMessage(qid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "queue row not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.queueNudge(u.Handle, r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queue": a.turnQueueRows(u.Handle, r.PathValue("id"))})
}

// deleteQueueRowByToken is DELETE /api/conversations/{id}/queue/token/{token}:
// the UNCONFIRMED send's remove. The client's optimistic row never learned
// the row's queue id (the turn-start POST opens a stream — no id in the
// response), so the client removes with the name it generated. Same
// semantics as the id form (canceled lifecycle record; the "queue" nudge
// follows); 404 when no queued row carries the token (the send never
// reached the server, or the row already left the queue — the message is
// in the transcript and cannot be unsent). The client treats the 404 as
// "nothing to remove server-side" — it drops its local row either way.
func (a *App) deleteQueueRowByToken(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	token := r.PathValue("token")
	if token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty client token"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	if err := us.CancelQueuedUserMessageByToken(r.PathValue("id"), token); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no queued row carries this token (not in the queue)"})
		return
	}
	a.queueNudge(u.Handle, r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queue": a.turnQueueRows(u.Handle, r.PathValue("id"))})
}
