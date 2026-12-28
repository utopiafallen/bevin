package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMessagesCarryClientTokenForQueuedDelivery(t *testing.T) {
	a, _, _ := twoModelApp(t)

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", "tok-bob", map[string]string{"title": "token messages"}))
	if w.Code != http.StatusOK {
		t.Fatalf("create conversation code = %d body=%s", w.Code, w.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	convID := created["id"].(string)

	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatalf("UserStoreFor: %v", err)
	}
	q, err := us.EnqueueUserMessage(convID, "queued delivery", nil, nil, "")
	if err != nil {
		t.Fatalf("EnqueueUserMessage: %v", err)
	}
	wantToken := fmt.Sprintf("queue-%d", q.ID)

	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/queue", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("queue list code = %d body=%s", w.Code, w.Body.String())
	}
	var queuePayload struct {
		Queue []struct {
			ID          int64  `json:"id"`
			ClientToken string `json:"client_token"`
		} `json:"queue"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &queuePayload); err != nil {
		t.Fatal(err)
	}
	if len(queuePayload.Queue) != 1 || queuePayload.Queue[0].ClientToken != wantToken {
		t.Fatalf("queue list token = %+v, want %s (body=%s)", queuePayload.Queue, wantToken, w.Body.String())
	}

	if _, err := us.AppendMessageWithClientToken(convID, "user", "queued delivery", "", "", nil, q.DeliveryToken()); err != nil {
		t.Fatalf("AppendMessageWithClientToken: %v", err)
	}
	if err := us.MarkQueuedUserMessageDelivered(q.ID); err != nil {
		t.Fatalf("MarkQueuedUserMessageDelivered: %v", err)
	}

	for _, path := range []string{
		"/api/conversations/" + convID + "/messages",
		"/api/conversations/" + convID + "/messages?limit=20",
	} {
		w = httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, path, "tok-bob", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s code = %d body=%s", path, w.Code, w.Body.String())
		}
		var payload struct {
			Messages []struct {
				Role        string `json:"role"`
				ClientToken string `json:"client_token"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Messages) != 1 {
			t.Fatalf("GET %s returned %d messages, want 1", path, len(payload.Messages))
		}
		if payload.Messages[0].ClientToken != wantToken {
			t.Fatalf("GET %s client_token = %q, want %s (body=%s)", path, payload.Messages[0].ClientToken, wantToken, w.Body.String())
		}
	}
}
