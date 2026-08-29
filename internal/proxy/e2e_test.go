package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/config"
	"github.com/guyue625/visionshim/internal/shim"
	"github.com/guyue625/visionshim/internal/vision"
)

// newE2E wires the real vision client against a fake vision endpoint and a fake
// upstream. visionHandler decides how the vision model behaves.
func newE2E(t *testing.T, visionHandler http.HandlerFunc) (*httptest.Server, *upstreamRecorder) {
	t.Helper()

	visionSrv := httptest.NewServer(visionHandler)
	t.Cleanup(visionSrv.Close)

	rec := &upstreamRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		Listen:         "127.0.0.1:0",
		APIKeys:        []string{"client-key"},
		MaxBodyBytes:   1 << 20,
		Upstream:       config.UpstreamConfig{BaseURL: upstream.URL},
		TextOnlyModels: []string{"deepseek-chat"},
		Vision: config.VisionConfig{
			Model:   "vision-model",
			Prompt:  "transcribe everything",
			BaseURL: visionSrv.URL,
			APIKey:  "vision-key",
			Timeout: 3 * time.Second,
			// Deliberately small so the cap is exercised end to end.
			MaxImages:   2,
			Concurrency: 2,
		},
		Cache: config.CacheConfig{MaxEntries: 64},
	}

	sh := shim.New(shim.Options{
		Describer: vision.NewClient(vision.Config{
			BaseURL: cfg.Vision.BaseURL,
			APIKey:  cfg.Vision.APIKey,
			Model:   cfg.Vision.Model,
			Prompt:  cfg.Vision.Prompt,
		}),
		Cache:       cache.New(cfg.Cache.MaxEntries),
		Model:       cfg.Vision.Model,
		Prompt:      cfg.Vision.Prompt,
		MaxImages:   cfg.Vision.MaxImages,
		Concurrency: cfg.Vision.Concurrency,
		Timeout:     cfg.Vision.Timeout,
		Logger:      discardLogger(),
	})

	proxy := httptest.NewServer(NewServer(cfg, sh, discardLogger()).Handler())
	t.Cleanup(proxy.Close)
	return proxy, rec
}

// imageBody builds an OpenAI body with one inline image per payload.
func imageBody(payloads ...string) []byte {
	parts := []any{map[string]any{"type": "text", "text": "explain these"}}
	for _, p := range payloads {
		parts = append(parts, map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				// "SU1H" is base64 for "IMG"; vary the payload per image.
				"url": "data:image/png;base64," + p,
			},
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

func TestE2EImageBecomesDescription(t *testing.T) {
	var visionCalls int
	var sawPrompt, sawDataURL bool

	proxy, rec := newE2E(t, func(w http.ResponseWriter, r *http.Request) {
		visionCalls++
		raw, _ := io.ReadAll(r.Body)
		sawPrompt = bytes.Contains(raw, []byte("transcribe everything"))
		sawDataURL = bytes.Contains(raw, []byte("data:image/png;base64,"))
		if r.Header.Get("Authorization") != "Bearer vision-key" {
			t.Errorf("vision Authorization = %q, want the vision credential", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"a stack trace: NullPointerException at line 42"}}]}`))
	})

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", imageBody("SU1H"))
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if visionCalls != 1 {
		t.Errorf("vision calls = %d, want 1", visionCalls)
	}
	if !sawPrompt {
		t.Error("the configured prompt must reach the vision model")
	}
	if !sawDataURL {
		t.Error("the image must reach the vision model as a data URL")
	}
	if !bytes.Contains(rec.body, []byte("NullPointerException at line 42")) {
		t.Errorf("upstream body = %s\nwant the transcribed description", rec.body)
	}
	if bytes.Contains(rec.body, []byte("image_url")) {
		t.Error("no image_url may reach the text-only model")
	}
}

func TestE2EVisionFailureDegradesToPlaceholder(t *testing.T) {
	proxy, rec := newE2E(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"vision is down"}}`))
	})

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", imageBody("SU1H"))
	defer func() { _ = resp.Body.Close() }()

	// The user's request must still succeed. We are never the cause of failure.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 even when the vision model is down", resp.StatusCode)
	}
	if !bytes.Contains(rec.body, []byte("图片解析失败")) {
		t.Errorf("upstream body = %s\nwant a failure placeholder", rec.body)
	}
	if bytes.Contains(rec.body, []byte("image_url")) {
		t.Error("the image part must be gone even on failure")
	}
}

func TestE2ECapProducesSkippedPlaceholderForOldestImages(t *testing.T) {
	proxy, rec := newE2E(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"described"}}]}`))
	})

	// Four distinct images, max_images = 2. The two oldest get skipped.
	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key",
		imageBody("QQ", "QkI", "Q0ND", "REREUg"))
	defer func() { _ = resp.Body.Close() }()

	body := string(rec.body)
	if strings.Count(body, "图片未解析") != 2 {
		t.Errorf("upstream body = %s\nwant exactly 2 skipped placeholders", body)
	}
	if strings.Count(body, "described") != 2 {
		t.Errorf("upstream body = %s\nwant exactly 2 real descriptions", body)
	}
	// A skipped image is not a failure and must not claim to be one.
	if strings.Contains(body, "图片解析失败") {
		t.Error("skipped images must not be reported as failures")
	}

	// Order check: the skipped ones come first, the described ones last.
	firstSkipped := strings.Index(body, "图片未解析")
	firstDescribed := strings.Index(body, "described")
	if firstSkipped > firstDescribed {
		t.Error("the cap must keep the LAST images; the skipped ones belong earlier in the body")
	}
}

func TestE2ESecondRequestHitsCache(t *testing.T) {
	var visionCalls int
	proxy, _ := newE2E(t, func(w http.ResponseWriter, r *http.Request) {
		visionCalls++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"described"}}]}`))
	})

	for i := 0; i < 3; i++ {
		resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", imageBody("SU1H"))
		_ = resp.Body.Close()
	}

	// This is what makes multi-turn conversations usable: the same image in the
	// history is described once, not once per turn.
	if visionCalls != 1 {
		t.Errorf("vision calls = %d across three turns, want 1", visionCalls)
	}
}
