package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxErrorBodyBytes bounds how much of a failing response we read for the error
// message. Never log the whole body: it can contain the echoed image payload.
const maxErrorBodyBytes = 512

// Client calls a vision-capable model over the OpenAI chat-completions API.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient builds a Client.
//
// The http.Client deliberately has NO Timeout. The vision phase budget arrives
// through the context and is shared by all concurrent calls; a per-client
// timeout would let latency stack across batches.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{}}
}

// Describe returns a text description of img.
func (c *Client) Describe(ctx context.Context, img Image) (string, error) {
	payload, err := c.buildPayload(img)
	if err != nil {
		return "", fmt.Errorf("build vision request: %w", err)
	}

	endpoint := strings.TrimRight(c.cfg.BaseURL, "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build vision request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("call vision model: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			_ = errClose // nothing useful to do on a response close failure
		}
	}()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return "", fmt.Errorf("vision model returned %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if errDecode := json.NewDecoder(resp.Body).Decode(&parsed); errDecode != nil {
		return "", fmt.Errorf("decode vision response: %w", errDecode)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("vision model returned no choices")
	}

	description := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if description == "" {
		// An empty description would become a text part that says nothing while
		// the model believes it saw the image. Treat it as a failure.
		return "", fmt.Errorf("vision model returned an empty description")
	}
	return description, nil
}

// buildPayload assembles a non-streaming chat-completions request carrying the
// configured prompt and the image.
func (c *Client) buildPayload(img Image) ([]byte, error) {
	imageURL := img.URL
	if imageURL == "" {
		if len(img.Data) == 0 {
			return nil, fmt.Errorf("image has neither data nor url")
		}
		mimeType := img.MIMEType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		imageURL = "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
	}

	body := map[string]any{
		"model":  c.cfg.Model,
		"stream": false,
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": c.cfg.Prompt},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": imageURL}},
				},
			},
		},
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal vision request: %w", err)
	}
	return payload, nil
}
