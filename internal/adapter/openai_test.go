package adapter

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func mustParse(t *testing.T, raw string) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	return body
}

func TestOpenAILocateNoImages(t *testing.T) {
	// The gate-keeping case: nothing to do means no refs, so the caller
	// forwards the ORIGINAL bytes and cannot pollute the request.
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [
	    {"role": "system", "content": "You are helpful."},
	    {"role": "user", "content": "hello"},
	    {"role": "user", "content": [{"type": "text", "text": "still no images"}]}
	  ],
	  "logprobs": true,
	  "tool_choice": {"type": "function", "function": {"name": "f"}}
	}`)

	refs, err := OpenAI{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("len(refs) = %d, want 0", len(refs))
	}
}

func TestOpenAILocateInlineImage(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("IMG"))
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "text", "text": "what is this"},
	    {"type": "image_url", "image_url": {"url": "data:image/png;base64,`+encoded+`"}}
	  ]}]
	}`)

	refs, err := OpenAI{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("len(refs) = %d, want 1", len(refs))
	}
	if refs[0].Kind != KindImage {
		t.Errorf("Kind = %q, want image", refs[0].Kind)
	}
	if refs[0].MIMEType != "image/png" {
		t.Errorf("MIMEType = %q, want image/png", refs[0].MIMEType)
	}
	if string(refs[0].Data) != "IMG" {
		t.Errorf("Data = %q, want IMG", refs[0].Data)
	}
	if refs[0].DecodeErr != nil {
		t.Errorf("DecodeErr = %v, want nil", refs[0].DecodeErr)
	}
}

func TestOpenAILocateRemoteImage(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "image_url", "image_url": {"url": "https://example.com/a.png"}}
	  ]}]
	}`)

	refs, err := OpenAI{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("len(refs) = %d, want 1", len(refs))
	}
	if refs[0].URL != "https://example.com/a.png" {
		t.Errorf("URL = %q, want the remote URL", refs[0].URL)
	}
	if len(refs[0].Data) != 0 {
		t.Error("a remote image must not be downloaded")
	}
}

func TestOpenAILocateBrokenBase64IsFlaggedNotDropped(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "image_url", "image_url": {"url": "data:image/png;base64,!!!"}}
	  ]}]
	}`)

	refs, err := OpenAI{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	// Dropping it would leave the broken image part in the upstream request and
	// the text-only model would reject it.
	if len(refs) != 1 {
		t.Fatalf("len(refs) = %d, want 1", len(refs))
	}
	if refs[0].DecodeErr == nil {
		t.Error("DecodeErr must be set for an undecodable payload")
	}
}

func TestOpenAILocateDocumentOrder(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [
	    {"role": "user", "content": [{"type": "image_url", "image_url": {"url": "https://x/1.png"}}]},
	    {"role": "assistant", "content": "ok"},
	    {"role": "user", "content": [
	      {"type": "image_url", "image_url": {"url": "https://x/2.png"}},
	      {"type": "image_url", "image_url": {"url": "https://x/3.png"}}
	    ]}
	  ]
	}`)

	refs, err := OpenAI{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	want := []string{"https://x/1.png", "https://x/2.png", "https://x/3.png"}
	if len(refs) != len(want) {
		t.Fatalf("len(refs) = %d, want %d", len(refs), len(want))
	}
	for i, url := range want {
		if refs[i].URL != url {
			t.Errorf("refs[%d].URL = %q, want %q", i, refs[i].URL, url)
		}
	}
}

func TestOpenAIReplaceMedia(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "text", "text": "look at this"},
	    {"type": "image_url", "image_url": {"url": "https://x/1.png"}}
	  ]}]
	}`)

	ad := OpenAI{}
	refs, err := ad.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if errReplace := ad.ReplaceMedia(refs[0], "a red square"); errReplace != nil {
		t.Fatalf("ReplaceMedia: %v", errReplace)
	}

	out, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if errUnmarshal := json.Unmarshal(out, &got); errUnmarshal != nil {
		t.Fatalf("unmarshal result: %v", errUnmarshal)
	}

	part := got.Messages[0].Content[1]
	if part["type"] != "text" {
		t.Errorf("type = %v, want text", part["type"])
	}
	if part["text"] != "a red square" {
		t.Errorf("text = %v, want the description", part["text"])
	}
	if _, present := part["image_url"]; present {
		t.Error("image_url must be gone after replacement")
	}
	// Position is preserved, so "look at this" still refers to the right thing.
	if got.Messages[0].Content[0]["text"] != "look at this" {
		t.Error("the sibling text part must keep its position and content")
	}
}
