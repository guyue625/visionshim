package adapter

import (
	"fmt"
	"strings"
)

// OpenAI handles /v1/chat/completions bodies.
type OpenAI struct{}

// Format implements Adapter.
func (OpenAI) Format() string { return "openai" }

// LocateMedia walks messages[].content[] for image_url parts. In OpenAI format
// the system prompt is an ordinary entry in messages, so one pass covers it.
func (OpenAI) LocateMedia(body map[string]any) ([]MediaRef, error) {
	messages, ok := body["messages"].([]any)
	if !ok {
		return nil, nil
	}

	var refs []MediaRef
	for _, rawMessage := range messages {
		message, isObject := rawMessage.(map[string]any)
		if !isObject {
			continue
		}
		// A string content holds no media.
		parts, isArray := message["content"].([]any)
		if !isArray {
			continue
		}
		for _, rawPart := range parts {
			part, isPartObject := rawPart.(map[string]any)
			if !isPartObject {
				continue
			}
			// Match the declared type only. Sniffing for image-shaped objects
			// would rewrite business fields that happen to look similar.
			if partType, _ := part["type"].(string); partType != "image_url" {
				continue
			}
			imageURL, hasImageURL := part["image_url"].(map[string]any)
			if !hasImageURL {
				continue
			}
			rawURL, _ := imageURL["url"].(string)
			if rawURL == "" {
				continue
			}
			refs = append(refs, newImageRef(rawURL, part))
		}
	}
	return refs, nil
}

// ReplaceMedia implements Adapter. Only image_url is removed; unknown sibling
// keys such as cache_control survive.
func (OpenAI) ReplaceMedia(ref MediaRef, text string) error {
	if err := replaceWithText(ref.container, text, "image_url"); err != nil {
		return fmt.Errorf("openai replace media: %w", err)
	}
	return nil
}

// newImageRef builds a ref from a URL string in either inline or remote form.
// An unusable URL yields a flagged ref rather than no ref, so the caller can
// substitute a placeholder instead of forwarding a part the model would reject.
func newImageRef(rawURL string, container map[string]any) MediaRef {
	switch {
	case strings.HasPrefix(rawURL, "data:"):
		mimeType, data, err := parseDataURL(rawURL)
		return MediaRef{
			Kind:      KindImage,
			MIMEType:  mimeType,
			Data:      data,
			DecodeErr: err,
			container: container,
		}
	case strings.HasPrefix(rawURL, "http://"), strings.HasPrefix(rawURL, "https://"):
		return MediaRef{Kind: KindImage, URL: rawURL, container: container}
	default:
		return MediaRef{
			Kind:      KindImage,
			DecodeErr: fmt.Errorf("unsupported image url scheme"),
			container: container,
		}
	}
}
