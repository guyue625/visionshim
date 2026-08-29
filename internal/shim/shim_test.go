package shim

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/vision"
)

// fakeDescriber returns a deterministic description and counts calls.
type fakeDescriber struct {
	calls atomic.Int64
	err   error
}

func (f *fakeDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	f.calls.Add(1)
	if f.err != nil {
		return "", f.err
	}
	if img.URL != "" {
		return "described:" + img.URL, nil
	}
	return "described:" + string(img.Data), nil
}

func newTestShim(d Describer, opts ...func(*Options)) *Shim {
	o := Options{
		Describer:   d,
		Cache:       cache.New(64),
		Model:       "vision-model",
		Prompt:      "describe",
		MaxImages:   8,
		Concurrency: 4,
		Timeout:     5 * 1000 * 1000 * 1000, // 5s
	}
	for _, fn := range opts {
		fn(&o)
	}
	return New(o)
}

// openAIBody builds a body whose user message holds the given inline images.
func openAIBody(payloads ...string) []byte {
	parts := []any{map[string]any{"type": "text", "text": "look"}}
	for _, p := range payloads {
		url := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(p))
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": url},
		})
	}
	raw, err := json.Marshal(map[string]any{
		"model":    "deepseek-chat",
		"messages": []any{map[string]any{"role": "user", "content": parts}},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// extractTexts returns every text part value in document order.
func extractTexts(t *testing.T, body []byte) []string {
	t.Helper()
	var parsed struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal result body: %v", err)
	}
	var out []string
	for _, message := range parsed.Messages {
		for _, part := range message.Content {
			if part["type"] == "text" {
				text, _ := part["text"].(string)
				out = append(out, text)
			}
		}
	}
	return out
}

func TestProcessNoMediaIsNotRewritten(t *testing.T) {
	raw := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hello"}],"logprobs":true}`)
	d := &fakeDescriber{}

	result := newTestShim(d).Process(context.Background(), adapter.OpenAI{}, raw)

	if result.Rewritten {
		t.Error("a body with no images must not be rewritten, so the caller forwards original bytes")
	}
	if d.calls.Load() != 0 {
		t.Errorf("describer calls = %d, want 0", d.calls.Load())
	}
}

func TestProcessInvalidJSONIsNotRewritten(t *testing.T) {
	result := newTestShim(&fakeDescriber{}).Process(context.Background(), adapter.OpenAI{}, []byte(`{not json`))
	if result.Rewritten {
		t.Error("an unparseable body must not be rewritten")
	}
}

func TestProcessReplacesImageWithDescription(t *testing.T) {
	d := &fakeDescriber{}
	result := newTestShim(d).Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	if !result.Rewritten {
		t.Fatal("a body with an image must be rewritten")
	}
	texts := extractTexts(t, result.Body)
	if len(texts) != 2 {
		t.Fatalf("texts = %v, want the original text plus one description", texts)
	}
	if texts[0] != "look" {
		t.Errorf("texts[0] = %q, want the original text to keep its position", texts[0])
	}
	if texts[1] != "described:IMG" {
		t.Errorf("texts[1] = %q, want described:IMG", texts[1])
	}
	if strings.Contains(string(result.Body), "image_url") {
		t.Error("no image_url may survive in the rewritten body")
	}
}

func TestProcessFailedDescriptionBecomesPlaceholder(t *testing.T) {
	d := &fakeDescriber{err: fmt.Errorf("upstream exploded")}
	result := newTestShim(d).Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	if !result.Rewritten {
		t.Fatal("a failed description still requires the image part to be replaced")
	}
	texts := extractTexts(t, result.Body)
	if len(texts) != 2 || !strings.Contains(texts[1], "图片解析失败") {
		t.Errorf("texts = %v, want a failure placeholder", texts)
	}
	if !strings.Contains(texts[1], "upstream exploded") {
		t.Errorf("texts[1] = %q, want it to carry the reason", texts[1])
	}
}

func TestProcessFailedDescriptionIsNotCached(t *testing.T) {
	c := cache.New(64)
	failing := &fakeDescriber{err: fmt.Errorf("transient blip")}
	sh := newTestShim(failing, func(o *Options) { o.Cache = c })
	sh.Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	// A network blip must not make this image permanently broken.
	working := &fakeDescriber{}
	sh2 := newTestShim(working, func(o *Options) { o.Cache = c })
	result := sh2.Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	texts := extractTexts(t, result.Body)
	if texts[1] != "described:IMG" {
		t.Errorf("texts[1] = %q, want a fresh successful description", texts[1])
	}
	if working.calls.Load() != 1 {
		t.Errorf("describer calls = %d, want 1 (the failure must not have been cached)", working.calls.Load())
	}
}

func TestProcessUndecodableImageBecomesPlaceholder(t *testing.T) {
	raw := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":[
	  {"type":"image_url","image_url":{"url":"data:image/png;base64,!!!"}}]}]}`)
	d := &fakeDescriber{}

	result := newTestShim(d).Process(context.Background(), adapter.OpenAI{}, raw)

	if !result.Rewritten {
		t.Fatal("an undecodable image must still be replaced, or the model would reject the request")
	}
	if d.calls.Load() != 0 {
		t.Errorf("describer calls = %d, want 0 for an undecodable image", d.calls.Load())
	}
	texts := extractTexts(t, result.Body)
	if len(texts) != 1 || !strings.Contains(texts[0], "图片解析失败") {
		t.Errorf("texts = %v, want a failure placeholder", texts)
	}
}

func TestProcessDeduplicatesWithinRequest(t *testing.T) {
	d := &fakeDescriber{}
	// The same image three times, as a multi-turn history would carry it.
	result := newTestShim(d).Process(context.Background(), adapter.OpenAI{}, openAIBody("SAME", "SAME", "SAME"))

	if d.calls.Load() != 1 {
		t.Errorf("describer calls = %d, want 1 for three copies of one image", d.calls.Load())
	}
	texts := extractTexts(t, result.Body)
	for i := 1; i < len(texts); i++ {
		if texts[i] != "described:SAME" {
			t.Errorf("texts[%d] = %q, want every copy to get the description", i, texts[i])
		}
	}
}

func TestProcessUsesCacheAcrossRequests(t *testing.T) {
	c := cache.New(64)
	d := &fakeDescriber{}
	sh := newTestShim(d, func(o *Options) { o.Cache = c })

	sh.Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))
	sh.Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	if d.calls.Load() != 1 {
		t.Errorf("describer calls = %d, want 1 across two requests", d.calls.Load())
	}
}

func TestProcessCacheKeyIncludesModelAndPrompt(t *testing.T) {
	c := cache.New(64)
	d := &fakeDescriber{}

	sh := newTestShim(d, func(o *Options) { o.Cache = c })
	sh.Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	// Same image, edited prompt: the old description must NOT be reused.
	sh2 := newTestShim(d, func(o *Options) {
		o.Cache = c
		o.Prompt = "transcribe everything verbatim"
	})
	sh2.Process(context.Background(), adapter.OpenAI{}, openAIBody("IMG"))

	if d.calls.Load() != 2 {
		t.Errorf("describer calls = %d, want 2: a prompt change must invalidate the cache", d.calls.Load())
	}
}

func TestProcessPreservesLargeNumbersExactly(t *testing.T) {
	// encoding/json decodes numbers into float64 by default, which cannot hold
	// a large int64. A client's seed would come out as 9007199254740992.
	raw := []byte(`{"model":"deepseek-chat","seed":9007199254740993,` +
		`"messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,SU1H"}}]}]}`)

	result := newTestShim(&fakeDescriber{}).Process(context.Background(), adapter.OpenAI{}, raw)
	if !result.Rewritten {
		t.Fatal("expected a rewrite")
	}
	if !strings.Contains(string(result.Body), "9007199254740993") {
		t.Errorf("body = %s\nwant seed preserved exactly", result.Body)
	}
}

func TestProcessDoesNotEscapeHTMLInUntouchedFields(t *testing.T) {
	// encoding/json escapes < > & into < etc. by default. We were asked to
	// replace an image, not to re-encode the user's other text.
	raw := []byte(`{"model":"deepseek-chat",` +
		`"messages":[{"role":"user","content":[` +
		`{"type":"text","text":"compare a < b && c > d"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,SU1H"}}]}]}`)

	result := newTestShim(&fakeDescriber{}).Process(context.Background(), adapter.OpenAI{}, raw)
	if !result.Rewritten {
		t.Fatal("expected a rewrite")
	}
	if !strings.Contains(string(result.Body), "a < b && c > d") {
		t.Errorf("body = %s\nwant literal < > & preserved", result.Body)
	}
}
