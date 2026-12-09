package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
)

// Clip is a viewport capture region in CSS pixels (Page.captureScreenshot's
// clip coordinates — relative to the current viewport, so an element-scoped
// capture is always what is on screen after the scroll-into-view).
type Clip struct {
	X, Y, Width, Height float64
}

// ScreenshotOptions selects the capture: zero value = the current viewport;
// Clip scopes it to a region (a Clip wins over FullPage — a clip is already
// a specific region); FullPage extends it to the whole scrollable page.
type ScreenshotOptions struct {
	Clip     *Clip
	FullPage bool
}

// ScreenshotCapture is one capture: the lossless PNG bytes + the true file
// dimensions, read from the decoded header (not clip x scale — that rounds,
// and the host DPR can differ from any assumed scale).
//
// ViewportW/Scale ride along so the caller can report the capture's frame
// of reference ("W x H px (viewport VW px @ DPR)") from the ONE
// layout-metrics call Screenshot already makes (a second round trip per
// capture would be pure waste).
type ScreenshotCapture struct {
	Data   []byte
	Width  int
	Height int
	// ViewportW: layout viewport width in CSS px (0 = metrics unavailable,
	// a degraded host — the caller then omits the frame). Scale: DPR times
	// visual zoom (file px = CSS px * Scale; 1 when unavailable — the
	// correct answer at 100% scaling, PageInputScale's degraded value).
	ViewportW float64
	Scale     float64
}

// Screenshot captures the tab as a lossless PNG (CDP Page.captureScreenshot).
// This is the AGENT-FACING capture — the file half of the screenshot
// pipeline (the bytes end up attached to an email); Snapshot keeps its JPEG
// q60 for the flow card, whose preview is low-stakes, because compression
// artifacts break the white-margin trim the crop step applies at the
// subject's edges.
//
// The capture settles first (a screenshot of an unsettled page lies — the
// same rule as Read), clamps a Clip to the layout viewport (a clip past the
// edge would otherwise be captured as a smaller region with no signal), and
// verifies the bytes decode as PNG up front (a CDP failure shape or a blank
// target must not reach the agent as an image).
func (i *Instance) Screenshot(ctx context.Context, tabID string, opts ScreenshotOptions) (*ScreenshotCapture, error) {
	if _, _, err := i.Settle(ctx, tabID, ""); err != nil {
		return nil, err
	}
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return nil, err
	}
	vpW, vpH, scale := i.viewportCSS(ctx, session)
	params := map[string]any{
		"format":                "png",
		"captureBeyondViewport": opts.FullPage && opts.Clip == nil,
	}
	if opts.Clip != nil {
		c := *opts.Clip
		if vpW > 0 {
			if c.X < 0 {
				c.X = 0
			}
			if c.Y < 0 {
				c.Y = 0
			}
			if c.Width > vpW-c.X {
				c.Width = vpW - c.X
			}
			if c.Height > vpH-c.Y {
				c.Height = vpH - c.Y
			}
			if c.Width <= 0 || c.Height <= 0 {
				return nil, fmt.Errorf("the clip does not intersect the viewport (the element is off-screen beyond scroll)")
			}
		}
		params["clip"] = map[string]any{
			"x":      c.X,
			"y":      c.Y,
			"width":  c.Width,
			"height": c.Height,
			"scale":  1,
		}
	}
	res, err := i.cdp.Call(ctx, session, "Page.captureScreenshot", params)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.Data == "" {
		return nil, fmt.Errorf("Page.captureScreenshot returned no image data")
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, fmt.Errorf("decoding the screenshot: %w", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("the screenshot is not a decodable image: %w", err)
	}
	return &ScreenshotCapture{Data: raw, Width: cfg.Width, Height: cfg.Height, ViewportW: vpW, Scale: scale}, nil
}

// viewportCSS returns the layout viewport in CSS pixels + the capture scale
// (DPR times visual zoom — the same quantity PageInputScale reports, parsed
// from the SAME Page.getLayoutMetrics response, so Screenshot needs one
// round trip for both the clamp and the frame report); (0, 0, 1) when the
// metrics are unavailable — the clamp is then skipped (a degraded host, not
// a new failure).
func (i *Instance) viewportCSS(ctx context.Context, session string) (float64, float64, float64) {
	raw, err := i.cdp.Call(ctx, session, "Page.getLayoutMetrics", map[string]any{})
	if err != nil {
		return 0, 0, 1
	}
	var m struct {
		CSSLayoutViewport struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"cssLayoutViewport"`
		CSSVisualViewport struct {
			DevicePixelRatio float64 `json:"devicePixelRatio"`
			Scale            float64 `json:"scale"`
		} `json:"cssVisualViewport"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.CSSLayoutViewport.Width <= 0 {
		return 0, 0, 1
	}
	s := m.CSSVisualViewport.DevicePixelRatio * m.CSSVisualViewport.Scale
	if s <= 0 {
		s = 1
	}
	return m.CSSLayoutViewport.Width, m.CSSLayoutViewport.Height, s
}

// elementBoxJS is the fixed snippet behind ElementBox (the model supplies the
// SELECTOR as a JSON string — never JS itself; the same trust class as the
// read cleaner). behavior "instant" is mandatory: a page's
// scroll-behavior:smooth CSS would otherwise animate the scroll, and the
// rect would be measured mid-animation.
const elementBoxJS = `(function () {
	var el = document.querySelector(%s);
	if (!el) {
		return JSON.stringify({err: "selector not found"});
	}
	el.scrollIntoView({block: "center", behavior: "instant"});
	void el.offsetHeight;
	var r = el.getBoundingClientRect();
	if (r.width === 0 || r.height === 0) {
		return JSON.stringify({err: "element has no visible box (hidden, or zero size)"});
	}
	return JSON.stringify({x: r.left, y: r.top, w: r.width, h: r.height});
})()`

// ElementBox resolves a CSS selector to the Clip of its current on-screen
// box: the element is scrolled into view (centered), then measured in
// viewport CSS pixels — the input Screenshot's Clip wants.
func (i *Instance) ElementBox(ctx context.Context, tabID, selector string) (*Clip, error) {
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return nil, err
	}
	sel, _ := json.Marshal(selector)
	body, err := i.evaluateString(ctx, session, fmt.Sprintf(elementBoxJS, sel))
	if err != nil {
		return nil, err
	}
	var b struct {
		Err string  `json:"err"`
		X   float64 `json:"x"`
		Y   float64 `json:"y"`
		W   float64 `json:"w"`
		H   float64 `json:"h"`
	}
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		return nil, fmt.Errorf("parsing the element box: %w", err)
	}
	if b.Err != "" {
		return nil, fmt.Errorf("%s", b.Err)
	}
	return &Clip{X: b.X, Y: b.Y, Width: b.W, Height: b.H}, nil
}
