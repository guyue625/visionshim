// Package adapter locates media parts in request bodies and replaces them with
// text, per request format. It never makes network calls and knows nothing about
// vision models.
package adapter

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
)

// MediaKind classifies a media part. Only KindImage exists in v1; PDF and audio
// extend from here.
type MediaKind string

// KindImage is a still image part.
const KindImage MediaKind = "image"

// MediaRef points at one media part inside a parsed request body.
type MediaRef struct {
	Kind     MediaKind
	MIMEType string
	Data     []byte // decoded bytes, for inline data URLs
	URL      string // set instead of Data for remote images

	// DecodeErr is set when the part was located but its payload could not be
	// decoded. The ref is still returned so the caller can substitute a
	// placeholder: leaving a broken image part in the body would make the
	// text-only model reject the request, which is what we exist to prevent.
	DecodeErr error

	// container is the JSON object for this part. Replacement rewrites it in
	// place, which is why MediaRef can be passed by value.
	container map[string]any
}

// Adapter locates and replaces media parts in one request format.
type Adapter interface {
	// Format names the request format, for logs.
	Format() string
	// LocateMedia returns every media part found in body, in document order.
	LocateMedia(body map[string]any) ([]MediaRef, error)
	// ReplaceMedia rewrites ref's part into a text part carrying text.
	ReplaceMedia(ref MediaRef, text string) error
}

// parseDataURL decodes a data: URL into its MIME type and bytes.
func parseDataURL(raw string) (string, []byte, error) {
	if !strings.HasPrefix(raw, "data:") {
		return "", nil, fmt.Errorf("not a data URL")
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return "", nil, fmt.Errorf("data URL has no comma separator")
	}

	meta := raw[len("data:"):comma]
	payload := raw[comma+1:]

	mimeType := "application/octet-stream"
	isBase64 := false
	for i, segment := range strings.Split(meta, ";") {
		if strings.EqualFold(segment, "base64") {
			isBase64 = true
			continue
		}
		if i == 0 && segment != "" {
			mimeType = segment
		}
	}

	if !isBase64 {
		decoded, err := url.PathUnescape(payload)
		if err != nil {
			return "", nil, fmt.Errorf("decode percent-encoded data URL: %w", err)
		}
		return mimeType, []byte(decoded), nil
	}

	data, err := decodeBase64(payload)
	if err != nil {
		return "", nil, fmt.Errorf("decode base64 data URL: %w", err)
	}
	return mimeType, data, nil
}

// decodeBase64 decodes standard base64, falling back to the unpadded encoding
// because some clients strip padding.
func decodeBase64(encoded string) ([]byte, error) {
	if encoded == "" {
		return nil, fmt.Errorf("empty base64 payload")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err == nil {
		return data, nil
	}
	data, rawErr := base64.RawStdEncoding.DecodeString(encoded)
	if rawErr != nil {
		return nil, fmt.Errorf("decode base64: %w", err)
	}
	return data, nil
}

// replaceWithText turns a media part into a text part in place. It deletes only
// the named media-specific keys, so unknown sibling keys survive untouched.
func replaceWithText(container map[string]any, text string, mediaKeys ...string) error {
	if container == nil {
		return fmt.Errorf("media ref has no container")
	}
	for _, key := range mediaKeys {
		delete(container, key)
	}
	container["type"] = "text"
	container["text"] = text
	return nil
}
