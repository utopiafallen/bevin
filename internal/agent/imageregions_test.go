package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
)

// realPNG is a decodable PNG of the given size — the dimension line under
// test (the standing pngBytes test fixture is 12 undecodable bytes, so the
// dimension-line assertions need a real header).
func realPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestImageRegionsWireOffer pins the offer contract: image_regions is
// registered always (a slipped-through call must not 404) but offered on
// the wire ONLY while the live config has a vision-capable aux model —
// the same gate as image_analyze, both riding one admin save.
func TestImageRegionsWireOffer(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()

	// Registered by default (the wire may hide it, never unregister).
	if _, ok := a.tools.Get("image_regions"); !ok {
		t.Fatal("image_regions must be registered by default")
	}

	// No aux: not offered.
	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if names["image_regions"] {
		t.Fatal("image_regions must not be offered without a vision aux")
	}

	// A vision aux: both perception tools offered.
	setVisionAux(t, a, config.AuxModel{Kinds: []string{"vision"}, Provider: "openai", BaseURL: "http://u", ModelID: "llava", Slots: 1})
	names, _ = wireToolNames(a.wireTools(nil, nil, ""))
	if !names["image_regions"] {
		t.Fatal("image_regions must be offered with a vision aux")
	}
	if !names["image_analyze"] {
		t.Fatal("image_analyze must ride the same gate")
	}

	// Admin removes the aux: both drop off the wire (live, no restart).
	clearAuxes(t, a)
	names, _ = wireToolNames(a.wireTools(nil, nil, ""))
	if names["image_regions"] {
		t.Fatal("image_regions must drop off the wire once the aux is removed")
	}
	_ = cfg
}

// TestImageRegionsPromptConstruction pins the regions-mode prompt: the
// dimension line carries the header's TRUE size (png + jpeg — the decoders
// registered at the consumer), an unsupported format omits the line (the
// model guesses — a fallback, not a failure), and the box contract + the
// containment framing + the echoed regions are present.
func TestImageRegionsPromptConstruction(t *testing.T) {
	png := realPNG(t, 320, 200)
	p := regionsPerceptionPrompt(TurnImage{MimeType: "image/png", Data: png}, "the main product image")
	if !strings.Contains(p, "This image is exactly 320 x 200 pixels.") {
		t.Errorf("png dimension line = %q", p)
	}

	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, image.NewRGBA(image.Rect(0, 0, 64, 48)), nil); err != nil {
		t.Fatal(err)
	}
	if jp := regionsPerceptionPrompt(TurnImage{MimeType: "image/jpeg", Data: jbuf.Bytes()}, "x"); !strings.Contains(jp, "This image is exactly 64 x 48 pixels.") {
		t.Errorf("jpeg dimension line = %q", jp)
	}

	// A webp (no registered decoder here): the line is omitted.
	if wp := regionsPerceptionPrompt(TurnImage{MimeType: "image/webp", Data: []byte{0x52, 0x49, 0x46, 0x46, 1, 2, 3, 4}}, "x"); strings.Contains(wp, "exactly") {
		t.Errorf("unsupported format must omit the dimension line: %q", wp)
	}

	// The box contract, the containment framing, the echoed regions.
	for _, want := range []string{
		`REGION LABEL: {"x": <int>, "y": <int>, "width": <int>, "height": <int>}`,
		"SINGLE JSON object",
		"TOP-LEFT",
		"FULLY CONTAIN",
		"over-estimating is acceptable, under-estimating is not",
		"The requested regions: the main product image",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q: %q", want, p)
		}
	}
}

// TestImageRegionsExecutorResults pins the executor's result contract:
// missing regions, no attachments, an out-of-range attachment number, and
// a call after the aux was removed are all RESULTS (the model adapts
// within the turn), while malformed arguments are an error.
func TestImageRegionsExecutorResults(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tl, ok := a.tools.Get("image_regions")
	if !ok {
		t.Fatal("image_regions must resolve")
	}

	// Missing the regions argument: a result naming what is needed.
	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, []TurnImage{{Name: "a.png", MimeType: "image/png", Data: pngBytes}})
	out, err := tl.Execute(ctx, "u1", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("missing-regions must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "needs a regions argument") {
		t.Fatalf("missing-regions result = %q", out)
	}

	// No attachments: a result, not an error.
	out, err = tl.Execute(context.Background(), "u1", json.RawMessage(`{"regions":"the product"}`))
	if err != nil {
		t.Fatalf("no-attachments must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "no images are attached") {
		t.Fatalf("no-attachments result = %q", out)
	}

	// An out-of-range attachment: a result naming what exists.
	out, err = tl.Execute(ctx, "u1", json.RawMessage(`{"image":5,"regions":"x"}`))
	if err != nil {
		t.Fatalf("out-of-range must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "attachment 5 does not exist") || !strings.Contains(out, "1 image") {
		t.Fatalf("out-of-range result = %q", out)
	}

	// No vision aux configured: a result, not an error.
	out, err = tl.Execute(ctx, "u1", json.RawMessage(`{"regions":"x"}`))
	if err != nil {
		t.Fatalf("no-aux must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "no vision model is configured") {
		t.Fatalf("no-aux result = %q", out)
	}

	// Malformed arguments: an error (the failure row's text).
	if _, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{`)); err == nil {
		t.Fatal("malformed arguments must be an error")
	}
}

// TestImageRegionsTurnEndToEnd drives the full loop: a message with an
// attached image, the model calling image_regions, the regions-mode
// perception request reaching the vision aux (the wire assertions — its
// model id, the regions prompt WITH the dimension line of the real
// attachment, the box contract, and the image's EXACT bytes as a data-URL
// part), and the model's box lines coming back as the P7 result.
func TestImageRegionsTurnEndToEnd(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fv, vision := newFakeVisionServer(t, `MAIN PRODUCT IMAGE: {"x": 40, "y": 120, "width": 300, "height": 260}

A product page: the main image shows a gray laptop bag; price and title sit to the right.`)
	setVisionAux(t, a, config.AuxModel{Kinds: []string{"vision"}, Provider: "openai", BaseURL: vision.URL + "/v1", APIKey: "k", ModelID: "llava", Slots: 1})

	shot := realPNG(t, 320, 200)
	fp := &scriptedProvider{script: []provider.Result{
		{Text: "let me box it", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "image_regions", Arguments: `{"regions":"the main product image"}`}}},
		{Text: "Boxed."},
	}}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	_, reply, err := a.Turn(context.Background(), "u1", convID, "box the product image", []TurnImage{
		{Name: "shot.png", MimeType: "image/png", Data: shot},
	}, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "Boxed." {
		t.Fatalf("reply = %q, want the final call's text", reply)
	}

	// The wire offered image_regions (a vision aux is live).
	if len(fp.allCalls()) != 2 {
		t.Fatalf("main model calls = %d, want 2", len(fp.allCalls()))
	}
	offered := false
	for _, tl := range fp.allCalls()[0].Tools {
		if tl.Name == "image_regions" {
			offered = true
		}
	}
	if !offered {
		t.Fatal("the first call must offer image_regions")
	}

	// The perception wire: the aux's model id, the REGIONS-MODE system
	// prompt (dimension line of the real attachment + the box contract),
	// and the image's exact bytes.
	body := fv.lastBody(t)
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("perception request is not JSON: %v", err)
	}
	if req.Model != "llava" {
		t.Fatalf("perception model = %q, want the aux's model id", req.Model)
	}
	sys, _ := req.Messages[0].Content.(string)
	if !strings.Contains(sys, "This image is exactly 320 x 200 pixels.") {
		t.Fatalf("perception system prompt lacks the dimension line: %q", sys)
	}
	if !strings.Contains(sys, "FULLY CONTAIN") || !strings.Contains(sys, "The requested regions: the main product image") {
		t.Fatalf("perception system prompt lacks the contract or the echoed regions: %q", sys)
	}
	user, ok := req.Messages[1].Content.([]any)
	if !ok {
		t.Fatalf("perception user content = %T, want the structured part list", req.Messages[1].Content)
	}
	var sawImage bool
	for _, part := range user {
		pm, _ := part.(map[string]any)
		if pm["type"] == "image_url" {
			sawImage = true
			iu, _ := pm["image_url"].(map[string]any)
			iuurl, _ := iu["url"].(string)
			const prefix = "data:image/png;base64,"
			if !strings.HasPrefix(iuurl, prefix) {
				t.Fatalf("image_url = %q, want the data: URL of the attachment's bytes", iuurl)
			}
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(iuurl, prefix))
			if err != nil {
				t.Fatalf("image_url payload is not base64: %v", err)
			}
			if string(decoded) != string(shot) {
				t.Fatalf("perceived %d bytes, want the attachment's exact %d bytes", len(decoded), len(shot))
			}
		}
	}
	if !sawImage {
		t.Fatalf("perception user parts lack the image: %v", user)
	}

	// The P7 row: one successful image_regions row carrying the box lines.
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var p7 string
	for _, msg := range msgs {
		if msg.Role != roleAssistant {
			continue
		}
		rows, err := us.ToolCallsForMessage(msg.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Tool == "image_regions" {
				if !row.Success {
					t.Fatalf("image_regions P7 row failed: %q", row.Result)
				}
				p7 = row.Result
			}
		}
	}
	if !strings.Contains(p7, "Regions of shot.png") || !strings.Contains(p7, `{"x": 40, "y": 120, "width": 300, "height": 260}`) {
		t.Fatalf("P7 result = %q, want the named attachment's box lines", p7)
	}

	// The second call's wire carried the box lines back to the model.
	if !strings.Contains(fp.allCalls()[1].Messages[2].Text, "MAIN PRODUCT IMAGE") {
		t.Fatalf("second main-model call lacks the perception result: %+v", fp.allCalls()[1].Messages)
	}
}
