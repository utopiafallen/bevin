package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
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

	// The box contract, the containment framing, the echoed regions —
	// and the concrete example that replaced the literal
	// "REGION LABEL: {...}" template (the model echoed the template
	// text as the label — the 2026-12-10 field run).
	for _, want := range []string{
		`MAIN PRODUCT IMAGE: {"x": 40, "y": 120, "width": 900, "height": 700}`,
		`never the literal text "REGION LABEL"`,
		"SINGLE JSON box object",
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
// missing regions, no attachments, a missing path, and a resolved call
// after the aux was removed are all RESULTS (the model adapts within the
// turn), while malformed arguments are an error.
func TestImageRegionsExecutorResults(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tl, ok := a.tools.Get("image_regions")
	if !ok {
		t.Fatal("image_regions must resolve")
	}

	// Missing the regions argument: a result naming what is needed (the
	// regions check precedes the path check — an empty call is the
	// listing, but a regions-only call is still refused for the missing
	// regions).
	out, err := tl.Execute(context.Background(), "u1", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("missing-regions must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "needs a regions argument") {
		t.Fatalf("missing-regions result = %q", out)
	}

	// No attachments: a result, not an error (the no-path listing on an
	// empty set).
	out, err = tl.Execute(context.Background(), "u1", json.RawMessage(`{"regions":"the product"}`))
	if err != nil {
		t.Fatalf("no-attachments must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "no images are attached") {
		t.Fatalf("no-attachments result = %q", out)
	}

	// A missing path: a result naming the failure.
	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, []TurnImage{{Name: "a.png", MimeType: "image/png", Data: pngBytes, Path: "a.png"}})
	out, err = tl.Execute(ctx, "u1", json.RawMessage(`{"path":"nope.png","regions":"x"}`))
	if err != nil {
		t.Fatalf("missing path must be a result, not an error: %v", err)
	}
	if !strings.Contains(out, "does not exist") {
		t.Fatalf("missing-path result = %q", out)
	}

	// No vision aux configured: a result, not an error (the set image
	// resolves by its path — the bytes ride the entry, no disk read).
	out, err = tl.Execute(ctx, "u1", json.RawMessage(`{"path":"a.png","regions":"x"}`))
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
// attached image (the pointer form), the model calling image_regions
// with its path, the regions-mode perception request reaching the vision
// aux (the wire assertions — its model id, the regions prompt WITH the
// dimension line of the real attachment, the box contract, and the
// image's EXACT bytes as a data-URL part, read from the file on demand),
// and the model's box lines coming back as the P7 result.
func TestImageRegionsTurnEndToEnd(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fv, vision := newFakeVisionServer(t, `MAIN PRODUCT IMAGE: {"x": 40, "y": 120, "width": 300, "height": 260}

A product page: the main image shows a gray laptop bag; price and title sit to the right.`)
	setVisionAux(t, a, config.AuxModel{Kinds: []string{"vision"}, Provider: "openai", BaseURL: vision.URL + "/v1", APIKey: "k", ModelID: "llava", Slots: 1})

	// The attached image (the pointer form: the file is on disk, the
	// turn carries its path — the bytes are read from the file on
	// demand, at perception time).
	shot := realPNG(t, 320, 200)
	file := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(file, shot, 0o644); err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]string{"path": file, "regions": "the main product image"})
	if err != nil {
		t.Fatal(err)
	}
	fp := &scriptedProvider{script: []provider.Result{
		{Text: "let me box it", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "image_regions", Arguments: string(args)}}},
		{Text: "Boxed."},
	}}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	_, reply, err := a.Turn(context.Background(), "u1", convID, "box the product image", []TurnImage{
		{Name: "shot.png", MimeType: "image/png", Path: file},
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

// TestParseRegionLines pins the v2 harness-side parse — the test vectors
// ARE the 2026-12-10 field-run shapes: the stray "}}" (dropped, it falls
// outside the balanced object), the incomplete box (PARSE FAILED + the
// original line, so the assistant can re-prompt), prose passthrough
// (including a balanced object without region fields), the labelless
// line (a generic label), and the bounds notes (flagged, never clamped).
func TestParseRegionLines(t *testing.T) {
	cases := []struct {
		line, want string
	}{
		{"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30, \"height\": 40}",
			"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30, \"height\": 40}"},
		// The field-run shape: a stray "}}" after the object — dropped.
		{"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30, \"height\": 40}}}",
			"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30, \"height\": 40}"},
		// Loose whitespace inside the JSON — canonicalized.
		{"PRICE TAG: {  \"x\" : 10 ,\"y\":20,\"width\":30, \"height\":40 }",
			"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30, \"height\": 40}"},
		// Incomplete box (width missing) — PARSE FAILED + the original line.
		{"PRICE TAG: {\"x\": 10, \"y\": 20, \"height\": 40}",
			"PARSE FAILED (no complete integer x, y, width, height box): PRICE TAG: {\"x\": 10, \"y\": 20, \"height\": 40}"},
		// Non-integer extent — PARSE FAILED.
		{"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30.5, \"height\": 40}",
			"PARSE FAILED (no complete integer x, y, width, height box): PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 30.5, \"height\": 40}"},
		// A zero-width box is not a box — PARSE FAILED.
		{"PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 0, \"height\": 40}",
			"PARSE FAILED (no complete integer x, y, width, height box): PRICE TAG: {\"x\": 10, \"y\": 20, \"width\": 0, \"height\": 40}"},
		// Prose passes through unchanged.
		{"The image shows a product page with a price at the bottom.",
			"The image shows a product page with a price at the bottom."},
		// A balanced object WITHOUT region fields is prose, not a failed box.
		{"The page has {\"a\": 1} column.",
			"The page has {\"a\": 1} column."},
		// A box starting the line (no label) gets a generic label.
		{"{\"x\": 1, \"y\": 2, \"width\": 3, \"height\": 4}",
			"REGION: {\"x\": 1, \"y\": 2, \"width\": 3, \"height\": 4}"},
	}
	for _, tc := range cases {
		if got := parseRegionLines(tc.line, 0, 0); got != tc.want {
			t.Errorf("parseRegionLines(%q) =\n%q\nwant\n%q", tc.line, got, tc.want)
		}
	}
	// Multi-line: the region lines canonicalize, the prose survives.
	multi := parseRegionLines("PRICE TAG: {\"x\": 1, \"y\": 2, \"width\": 3, \"height\": 4}\nA product photo with a red label.", 0, 0)
	if want := "PRICE TAG: {\"x\": 1, \"y\": 2, \"width\": 3, \"height\": 4}\nA product photo with a red label."; multi != want {
		t.Errorf("multi-line parse =\n%q\nwant\n%q", multi, want)
	}
	// Bounds notes against a 100 x 50 image (flagged, never clamped):
	// an overflow box keeps its numbers + the note; a negative-start box
	// gets its own note.
	overflow := parseRegionLines("PRICE TAG: {\"x\": 80, \"y\": 40, \"width\": 40, \"height\": 20}", 100, 50)
	if !strings.Contains(overflow, "\"width\": 40") || !strings.Contains(overflow, "extends past the image edge") {
		t.Errorf("an overflow box must keep its numbers + carry the bounds note: %q", overflow)
	}
	negative := parseRegionLines("PRICE TAG: {\"x\": -5, \"y\": 2, \"width\": 30, \"height\": 40}", 100, 50)
	if !strings.Contains(negative, "negative coordinate") {
		t.Errorf("a negative-start box must carry the note: %q", negative)
	}
}
