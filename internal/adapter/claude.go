package adapter

import "fmt"

// Claude handles /v1/messages bodies.
type Claude struct{}

// Format implements Adapter.
func (Claude) Format() string { return "claude" }

// LocateMedia walks messages[].content[] for image parts.
//
// Claude's system prompt is a TOP-LEVEL field, not an entry in messages, and it
// carries text only — so it is deliberately not walked here.
func (Claude) LocateMedia(body map[string]any) ([]MediaRef, error) {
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
		parts, isArray := message["content"].([]any)
		if !isArray {
			continue
		}
		for _, rawPart := range parts {
			part, isPartObject := rawPart.(map[string]any)
			if !isPartObject {
				continue
			}
			if partType, _ := part["type"].(string); partType != "image" {
				continue
			}
			source, hasSource := part["source"].(map[string]any)
			if !hasSource {
				continue
			}
			refs = append(refs, claudeRefFromSource(source, part))
		}
	}
	return refs, nil
}

// ReplaceMedia implements Adapter. Only source is removed; unknown sibling keys
// such as cache_control survive.
func (Claude) ReplaceMedia(ref MediaRef, text string) error {
	if err := replaceWithText(ref.container, text, "source"); err != nil {
		return fmt.Errorf("claude replace media: %w", err)
	}
	return nil
}

// claudeRefFromSource builds a ref from a Claude source object. Unlike OpenAI,
// the MIME type is a field rather than part of a data URL.
func claudeRefFromSource(source, container map[string]any) MediaRef {
	sourceType, _ := source["type"].(string)

	switch sourceType {
	case "url":
		rawURL, _ := source["url"].(string)
		if rawURL == "" {
			return MediaRef{
				Kind:      KindImage,
				DecodeErr: fmt.Errorf("image source of type url has no url"),
				container: container,
			}
		}
		return MediaRef{Kind: KindImage, URL: rawURL, container: container}

	case "base64":
		mimeType, _ := source["media_type"].(string)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		encoded, _ := source["data"].(string)
		data, err := decodeBase64(encoded)
		return MediaRef{
			Kind:      KindImage,
			MIMEType:  mimeType,
			Data:      data,
			DecodeErr: err,
			container: container,
		}

	default:
		return MediaRef{
			Kind:      KindImage,
			DecodeErr: fmt.Errorf("unsupported image source type %q", sourceType),
			container: container,
		}
	}
}
