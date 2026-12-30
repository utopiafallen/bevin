package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAIGenerateImageGenerations(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			t.Errorf("path = %q, want /v1/images/generations", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("auth header = %q", r.Header.Get("Authorization"))
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
			map[string]any{"b64_json": base64.StdEncoding.EncodeToString(png)},
		}})
	}))
	defer srv.Close()
	o := NewOpenAI(srv.URL+"/v1", "k")
	res, err := o.GenerateImage(context.Background(), "flux3-klein", ImageGenRequest{Prompt: "a cat", Size: "512x512", N: 1, OutputFormat: "png"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || string(res.Images[0]) != string(png) || res.MimeType != "image/png" {
		t.Fatalf("result = %+v", res)
	}
	if gotBody["model"] != "flux3-klein" || gotBody["prompt"] != "a cat" || gotBody["size"] != "512x512" {
		t.Fatalf("request body = %v", gotBody)
	}
}

func TestOpenAIGenerateImageEditsMultipart(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 9, 9}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/edits" {
			t.Errorf("path = %q, want /v1/images/edits", r.URL.Path)
		}
		mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "multipart/form-data" {
			t.Fatalf("content type = %q (%v)", r.Header.Get("Content-Type"), err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		var order []string
		var maskBytes []byte
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(part)
			switch part.FormName() {
			case "image[]":
				order = append(order, part.FileName())
			case "mask":
				maskBytes = b
			}
		}
		if len(order) != 2 || order[0] != "image-0.png" || order[1] != "image-1.png" {
			t.Fatalf("image[] order = %v", order)
		}
		if string(maskBytes) != "mask-bytes" {
			t.Fatalf("mask = %q", maskBytes)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
			map[string]any{"b64_json": base64.StdEncoding.EncodeToString(png)},
		}})
	}))
	defer srv.Close()
	o := NewOpenAI(srv.URL+"/v1", "")
	res, err := o.GenerateImage(context.Background(), "qwen-edit", ImageGenRequest{
		Prompt: "make it rain", Images: [][]byte{[]byte("first"), []byte("second")}, Mask: []byte("mask-bytes"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || string(res.Images[0]) != string(png) {
		t.Fatalf("result = %+v", res)
	}
}

func TestGenerateImageEmptyDataIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer srv.Close()
	o := NewOpenAI(srv.URL+"/v1", "")
	if _, err := o.GenerateImage(context.Background(), "m", ImageGenRequest{Prompt: "x"}); err == nil {
		t.Fatal("empty data accepted")
	}
}