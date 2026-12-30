package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// setImageAux swaps the live config's aux set to one aux at the fake
// endpoint, deriving the pool id the way Validate does.
func setImageAux(t *testing.T, a *Agent, aux config.AuxModel) {
	t.Helper()
	a.cfgMu.Lock()
	aux.PoolID = ""
	a.cfg.Aux = []config.AuxModel{aux}
	config.AssignAuxPoolIDs(a.cfg)
	a.cfgMu.Unlock()
}

// fakeImageServer answers /v1/images/generations and /v1/images/edits
// with n copies of pngBytes.
type fakeImageServer struct {
	t       *testing.T
	paths   []string
	multies int
}

func newFakeImageServer(t *testing.T) (*fakeImageServer, *httptest.Server) {
	t.Helper()
	f := &fakeImageServer{t: t}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.paths = append(f.paths, r.URL.Path)
		if r.URL.Path == "/v1/images/edits" {
			f.multies++
		}
		n := 1
		if r.URL.Path == "/v1/images/generations" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if v, ok := body["n"].(float64); ok && v > 0 {
				n = int(v)
			}
		}
		data := make([]any, 0, n)
		for i := 0; i < n; i++ {
			data = append(data, map[string]any{"b64_json": base64.StdEncoding.EncodeToString(pngBytes)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func TestImageGenWireOffer(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	if _, ok := a.tools.Get("image_generate"); !ok {
		t.Fatal("image_generate must be registered by default")
	}
	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if names["image_generate"] || names["image_edit"] {
		t.Fatal("image tools must not be offered without an image aux")
	}
	setImageAux(t, a, config.AuxModel{Kinds: []string{"image-generation"}, Provider: "openai", BaseURL: "http://u", ModelID: "flux3", Slots: 1})
	names, _ = wireToolNames(a.wireTools(nil, nil, ""))
	if !names["image_generate"] || names["image_edit"] {
		t.Fatalf("generation aux must offer only image_generate: %v", names)
	}
	setImageAux(t, a, config.AuxModel{Kinds: []string{"image-generation", "image-edit"}, Provider: "openai", BaseURL: "http://u", ModelID: "flux3", Slots: 1})
	names, _ = wireToolNames(a.wireTools(nil, nil, ""))
	if !names["image_generate"] || !names["image_edit"] {
		t.Fatalf("both kinds must offer both tools: %v", names)
	}
}

func TestImageGenerateNoAuxAndValidation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tl, _ := a.tools.Get("image_generate")
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{"prompt":"a cat"}`))
	if err != nil || !strings.Contains(out, "no image generation model is configured") {
		t.Fatalf("no-aux = %q (%v)", out, err)
	}
	setImageAux(t, a, config.AuxModel{Kinds: []string{"image-generation"}, Provider: "openai", BaseURL: "http://u", ModelID: "m", Slots: 1})
	for _, args := range []string{`{"prompt":""}`, `{"prompt":"x","size":"big"}`, `{"prompt":"x","n":11}`, `{"prompt":"x","output_format":"gif"}`} {
		out, err := tl.Execute(context.Background(), "u1", json.RawMessage(args))
		if err != nil || out == "" {
			t.Fatalf("validation %s = %q (%v), want a structured refusal", args, out, err)
		}
	}
}

func TestImageGenerateWritesWorkspaceFiles(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	_, srv := newFakeImageServer(t)
	setImageAux(t, a, config.AuxModel{Kinds: []string{"image-generation"}, Provider: "openai", BaseURL: srv.URL + "/v1", ModelID: "flux3", License: "Apache 2.0", Slots: 1})
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, convID)
	ctx = context.WithValue(ctx, ctxTurnImagesKey, []TurnImage{})
	tl, _ := a.tools.Get("image_generate")
	out, err := tl.Execute(ctx, "u1", json.RawMessage(`{"prompt":"two cats","n":2,"size":"512x512"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Generated 2 image(s) with flux3 (Apache 2.0) at 512x512") {
		t.Fatalf("result = %q", out)
	}
	// One file per image, both on disk under the conversation's
	// workspace generated/.
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := us.GetWorkspace(ActiveWorkspaceID(us, conv.WorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(ws.FolderPath, "generated"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("generated/ = %v (%v), want 2 files", entries, err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(ws.FolderPath, "generated", e.Name()))
		if err != nil || string(b) != string(pngBytes) {
			t.Fatalf("generated file %s = %v (%v)", e.Name(), b, err)
		}
	}
}

func TestImageEditResolvesInputs(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	f, srv := newFakeImageServer(t)
	setImageAux(t, a, config.AuxModel{Kinds: []string{"image-edit"}, Provider: "openai", BaseURL: srv.URL + "/v1", ModelID: "qwen-edit", Slots: 1})
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	in := filepath.Join(t.TempDir(), "ref.png")
	if err := os.WriteFile(in, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, convID)
	ctx = context.WithValue(ctx, ctxTurnImagesKey, []TurnImage{})
	tl, _ := a.tools.Get("image_edit")
	inJSON, _ := json.Marshal(in)
	out, err := tl.Execute(ctx, "u1", json.RawMessage(`{"prompt":"make it rain","image":`+string(inJSON)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Generated 1 image(s) with qwen-edit") {
		t.Fatalf("result = %q", out)
	}
	if len(f.paths) != 1 || f.paths[0] != "/v1/images/edits" || f.multies != 1 {
		t.Fatalf("fake server saw %v (multies %d), want one /v1/images/edits", f.paths, f.multies)
	}
	// A missing input is a structured result, not an error.
	missingJSON, _ := json.Marshal(filepath.Join(t.TempDir(), "nope.png"))
	out, err = tl.Execute(ctx, "u1", json.RawMessage(`{"prompt":"x","image":`+string(missingJSON)+`}`))
	if err != nil || !strings.Contains(out, "does not exist") {
		t.Fatalf("missing input = %q (%v)", out, err)
	}
}