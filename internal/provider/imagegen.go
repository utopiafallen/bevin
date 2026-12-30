package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
)

// ImageGenRequest is a provider-neutral image-generation request. Images
// empty = text-to-image generation; non-empty = reference edit (in
// order). Mask is an edit mask, optional.
type ImageGenRequest struct {
	Prompt        string
	Size          string // "WIDTHxHEIGHT"; "" = provider default
	N             int    // 0 = provider default (1)
	OutputFormat  string // png | jpeg | webp; "" = provider default
	Seed          *int
	Images        [][]byte
	Mask          []byte
}

// ImageGenResult is one or more generated images (one per requested n).
type ImageGenResult struct {
	Images   [][]byte
	MimeType string
	Seeds    []int
}

// ImageGenerator is the OPTIONAL image-generation capability, following
// the MediaEmbedder precedent: only backends whose wire serves image
// endpoints implement it (the OpenAI-shaped /v1/images/* surface —
// OpenAI itself and drop-ins such as stable-diffusion.cpp). Callers
// assert the interface; a provider without it is a config error for
// image kinds, caught at Validate.
type ImageGenerator interface {
	Provider
	GenerateImage(ctx context.Context, model string, req ImageGenRequest) (*ImageGenResult, error)
}

func (o *OpenAI) GenerateImage(ctx context.Context, model string, req ImageGenRequest) (*ImageGenResult, error) {
	var resp oaiImageResponse
	if len(req.Images) == 0 {
		body := map[string]any{"model": model, "prompt": req.Prompt}
		if req.Size != "" {
			body["size"] = req.Size
		}
		if req.N > 0 {
			body["n"] = req.N
		}
		if req.OutputFormat != "" {
			body["output_format"] = req.OutputFormat
		}
		if req.Seed != nil {
			body["seed"] = *req.Seed
		}
		b, _ := json.Marshal(body)
		if err := o.doImage(ctx, http.MethodPost, "/images/generations", "application/json", bytes.NewReader(b), &resp); err != nil {
			return nil, err
		}
	} else {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		writeField := func(key, val string) {
			_ = mw.WriteField(key, val)
		}
		writeField("model", model)
		writeField("prompt", req.Prompt)
		if req.Size != "" {
			writeField("size", req.Size)
		}
		if req.N > 0 {
			writeField("n", fmt.Sprint(req.N))
		}
		if req.OutputFormat != "" {
			writeField("output_format", req.OutputFormat)
		}
		for i, img := range req.Images {
			hdr := textproto.MIMEHeader{}
			hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image[]"; filename="image-%d.png"`, i))
			hdr.Set("Content-Type", "image/png")
			pw, err := mw.CreatePart(hdr)
			if err != nil {
				return nil, err
			}
			if _, err := pw.Write(img); err != nil {
				return nil, err
			}
		}
		if len(req.Mask) > 0 {
			hdr := textproto.MIMEHeader{}
			hdr.Set("Content-Disposition", `form-data; name="mask"; filename="mask.png"`)
			hdr.Set("Content-Type", "image/png")
			pw, err := mw.CreatePart(hdr)
			if err != nil {
				return nil, err
			}
			if _, err := pw.Write(req.Mask); err != nil {
				return nil, err
			}
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		if err := o.doImage(ctx, http.MethodPost, "/images/edits", mw.FormDataContentType(), bytes.NewReader(buf.Bytes()), &resp); err != nil {
			return nil, err
		}
	}
	return decodeImageResponse(ctx, o, resp, req.OutputFormat)
}

// doImage posts to an image endpoint. It uses StreamHTTP (no client-level
// timeout): the caller's context is the only lifecycle, so a generous
// generation timeout (the agent's 20 minutes) is not cut by the shared
// 10-minute defaultHTTP bound.
func (o *OpenAI) doImage(ctx context.Context, method, path, contentType string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, o.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	if o.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.APIKey)
	}
	resp, err := o.StreamHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s: %s", o.Name(), resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type oaiImageResponse struct {
	Data []struct {
		B64JSON string `json:"b64_json"`
		URL     string `json:"url"`
	} `json:"data"`
}

func decodeImageResponse(ctx context.Context, o *OpenAI, resp oaiImageResponse, outputFormat string) (*ImageGenResult, error) {
	if len(resp.Data) == 0 {
		return nil, fmt.Errorf("%s: image response carried no images", o.Name())
	}
	out := &ImageGenResult{MimeType: mimeForFormat(outputFormat)}
	for _, d := range resp.Data {
		var b []byte
		var err error
		switch {
		case d.B64JSON != "":
			b, err = base64.StdEncoding.DecodeString(d.B64JSON)
			if err != nil {
				return nil, fmt.Errorf("%s: decoding image: %w", o.Name(), err)
			}
		case d.URL != "":
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, d.URL, nil)
			if rerr != nil {
				return nil, rerr
			}
			res, derr := o.StreamHTTP.Do(req)
			if derr != nil {
				return nil, derr
			}
			b, err = io.ReadAll(io.LimitReader(res.Body, 64<<20))
			res.Body.Close()
			if err != nil {
				return nil, err
			}
			if res.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("%s: fetching image URL: %s", o.Name(), res.Status)
			}
		default:
			return nil, fmt.Errorf("%s: image entry carried neither b64_json nor url", o.Name())
		}
		if out.MimeType == "" {
			out.MimeType = http.DetectContentType(b)
		}
		out.Images = append(out.Images, b)
	}
	return out, nil
}

func mimeForFormat(format string) string {
	switch strings.ToLower(format) {
	case "png":
		return "image/png"
	case "jpeg", "jpg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	}
	return ""
}