package adapter

import (
	"encoding/base64"
	"testing"
)

func TestParseDataURL(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString([]byte("PNGDATA"))

	mime, data, err := parseDataURL("data:image/png;base64," + raw)
	if err != nil {
		t.Fatalf("parseDataURL: %v", err)
	}
	if mime != "image/png" {
		t.Errorf("mime = %q, want image/png", mime)
	}
	if string(data) != "PNGDATA" {
		t.Errorf("data = %q, want PNGDATA", data)
	}
}

func TestParseDataURLUnpadded(t *testing.T) {
	// Some clients strip base64 padding. That is not a broken image.
	unpadded := base64.RawStdEncoding.EncodeToString([]byte("abcde"))
	_, data, err := parseDataURL("data:image/jpeg;base64," + unpadded)
	if err != nil {
		t.Fatalf("parseDataURL on unpadded input: %v", err)
	}
	if string(data) != "abcde" {
		t.Errorf("data = %q, want abcde", data)
	}
}

func TestParseDataURLDefaultsMIME(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString([]byte("x"))
	mime, _, err := parseDataURL("data:;base64," + raw)
	if err != nil {
		t.Fatalf("parseDataURL: %v", err)
	}
	if mime != "application/octet-stream" {
		t.Errorf("mime = %q, want application/octet-stream", mime)
	}
}

func TestParseDataURLErrors(t *testing.T) {
	tests := []string{
		"https://example.com/a.png",       // not a data URL
		"data:image/png;base64",           // no comma
		"data:image/png;base64,!!!not!!!", // undecodable payload
	}
	for _, in := range tests {
		t.Run(in, func(t *testing.T) {
			if _, _, err := parseDataURL(in); err == nil {
				t.Errorf("parseDataURL(%q) should have failed", in)
			}
		})
	}
}

func TestReplaceWithTextPreservesSiblings(t *testing.T) {
	part := map[string]any{
		"type":          "image",
		"source":        map[string]any{"type": "base64"},
		"cache_control": map[string]any{"type": "ephemeral"},
		"x-client-ext":  "keep-me",
	}

	replaceWithText(part, "a description", "source")

	if part["type"] != "text" {
		t.Errorf("type = %v, want text", part["type"])
	}
	if part["text"] != "a description" {
		t.Errorf("text = %v, want the description", part["text"])
	}
	if _, present := part["source"]; present {
		t.Error("the media-specific key must be removed")
	}
	// Lossless forwarding: we were asked to replace the image, nothing else.
	if _, present := part["cache_control"]; !present {
		t.Error("cache_control must survive replacement")
	}
	if part["x-client-ext"] != "keep-me" {
		t.Error("unknown client extensions must survive replacement")
	}
}

func TestReplaceWithTextNilContainer(t *testing.T) {
	// Must not panic; a ref with no container is a bug elsewhere, not a crash here.
	if err := replaceWithText(nil, "text", "source"); err == nil {
		t.Error("expected an error for a nil container")
	}
}
