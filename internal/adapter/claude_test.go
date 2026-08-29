package adapter

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestClaudeLocateNoImages(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "system": "You are helpful.",
	  "messages": [
	    {"role": "user", "content": "hello"},
	    {"role": "user", "content": [{"type": "text", "text": "no images"}]}
	  ],
	  "metadata": {"user_id": "abc"}
	}`)

	refs, err := Claude{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("len(refs) = %d, want 0", len(refs))
	}
}

func TestClaudeLocateBase64Image(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("IMG"))
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "text", "text": "what is this"},
	    {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "`+encoded+`"}}
	  ]}]
	}`)

	refs, err := Claude{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("len(refs) = %d, want 1", len(refs))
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

func TestClaudeLocateURLSource(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "image", "source": {"type": "url", "url": "https://example.com/a.png"}}
	  ]}]
	}`)

	refs, err := Claude{}.LocateMedia(body)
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

func TestClaudeLocateBrokenBase64IsFlaggedNotDropped(t *testing.T) {
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "!!!"}}
	  ]}]
	}`)

	refs, err := Claude{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("len(refs) = %d, want 1", len(refs))
	}
	if refs[0].DecodeErr == nil {
		t.Error("DecodeErr must be set for an undecodable payload")
	}
}

func TestClaudeIgnoresTopLevelSystem(t *testing.T) {
	// system is top-level in Claude and carries text only. Walking it as if it
	// were an OpenAI message array must not produce refs or panic.
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "system": [{"type": "text", "text": "be brief"}],
	  "messages": [{"role": "user", "content": [{"type": "text", "text": "hi"}]}]
	}`)

	refs, err := Claude{}.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("len(refs) = %d, want 0", len(refs))
	}
}

func TestClaudeReplaceMedia(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("IMG"))
	body := mustParse(t, `{
	  "model": "deepseek-chat",
	  "messages": [{"role": "user", "content": [
	    {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "`+encoded+`"},
	     "cache_control": {"type": "ephemeral"}},
	    {"type": "text", "text": "and this code below"}
	  ]}]
	}`)

	ad := Claude{}
	refs, err := ad.LocateMedia(body)
	if err != nil {
		t.Fatalf("LocateMedia: %v", err)
	}
	if errReplace := ad.ReplaceMedia(refs[0], "a screenshot of a stack trace"); errReplace != nil {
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

	part := got.Messages[0].Content[0]
	if part["type"] != "text" {
		t.Errorf("type = %v, want text", part["type"])
	}
	if part["text"] != "a screenshot of a stack trace" {
		t.Errorf("text = %v, want the description", part["text"])
	}
	if _, present := part["source"]; present {
		t.Error("source must be gone after replacement")
	}
	if _, present := part["cache_control"]; !present {
		t.Error("cache_control must survive replacement")
	}
	if got.Messages[0].Content[1]["text"] != "and this code below" {
		t.Error("the following text part must keep its position, so references still line up")
	}
}
