package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/vision"
)

// Describer turns one image into text. Implementations MUST honor ctx: the
// shared vision-phase budget depends on it.
type Describer interface {
	Describe(ctx context.Context, img vision.Image) (string, error)
}

// Cache stores descriptions by cache key.
type Cache interface {
	Get(key string) (string, bool)
	Put(key, value string)
}

// Options configures a Shim.
type Options struct {
	Describer   Describer
	Cache       Cache
	Model       string // part of the cache key
	Prompt      string // part of the cache key
	MaxImages   int    // cap on vision CALLS, not images
	Concurrency int
	Timeout     time.Duration // budget for the WHOLE vision phase
	Logger      *slog.Logger
}

// Shim rewrites image parts into text descriptions.
type Shim struct {
	opts Options
}

// Result carries the body to forward.
//
// Rewritten == false means the caller MUST forward the original bytes it already
// holds. Body is only meaningful when Rewritten is true.
type Result struct {
	Body      []byte
	Rewritten bool
}

// New builds a Shim.
func New(opts Options) *Shim {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 1
	}
	if opts.MaxImages <= 0 {
		opts.MaxImages = 1
	}
	return &Shim{opts: opts}
}

// Process rewrites raw so no image parts remain.
//
// It returns no error on purpose: there is no failure the caller could act on
// differently. Every problem yields Rewritten == false, meaning "forward the
// bytes you already have".
func (s *Shim) Process(ctx context.Context, ad adapter.Adapter, raw []byte) Result {
	body, err := decodeBody(raw)
	if err != nil {
		s.opts.Logger.Debug("body is not parseable json, forwarding unchanged",
			"format", ad.Format(), "error", err)
		return Result{Rewritten: false}
	}

	refs, err := ad.LocateMedia(body)
	if err != nil {
		s.opts.Logger.Warn("locate media failed, forwarding unchanged",
			"format", ad.Format(), "error", err)
		return Result{Rewritten: false}
	}
	if len(refs) == 0 {
		// The common case: no images, so nothing to do. The caller forwards the
		// original bytes and the request cannot be polluted.
		return Result{Rewritten: false}
	}

	descriptions := s.describeAll(ctx, refs)

	for i, ref := range refs {
		if errReplace := ad.ReplaceMedia(ref, descriptions[i]); errReplace != nil {
			s.opts.Logger.Warn("replace media failed, forwarding unchanged",
				"format", ad.Format(), "error", errReplace)
			return Result{Rewritten: false}
		}
	}

	rewritten, err := encodeBody(body)
	if err != nil {
		s.opts.Logger.Warn("re-serialize failed, forwarding unchanged",
			"format", ad.Format(), "error", err)
		return Result{Rewritten: false}
	}

	s.opts.Logger.Info("rewrote image parts",
		"format", ad.Format(), "images", len(refs))
	return Result{Body: rewritten, Rewritten: true}
}

// decodeBody parses raw with UseNumber so numeric literals round-trip exactly.
// Without it, a client's int64 seed would be mangled by float64 conversion.
func decodeBody(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, err
	}
	return body, nil
}

// encodeBody serializes body without HTML escaping. json.Marshal would rewrite
// < > & into < style escapes in text we were never asked to touch.
func encodeBody(body map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(body); err != nil {
		return nil, err
	}
	// Encode appends a newline; drop it so the body is exactly the JSON value.
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
