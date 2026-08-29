package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/config"
	"github.com/guyue625/visionshim/internal/shim"
	"github.com/guyue625/visionshim/internal/vision"
)

// stubDescriber returns a fixed description without any network access.
type stubDescriber struct{}

func (stubDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	return "a description", nil
}

// newTestProxy wires a server against a fake upstream that records what it got.
func newTestProxy(t *testing.T, tune ...func(*config.Config)) (*httptest.Server, *upstreamRecorder) {
	t.Helper()

	rec := &upstreamRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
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
			Model: "vision-model", Prompt: "describe",
			Timeout: 5 * time.Second, MaxImages: 8, Concurrency: 4,
		},
		Cache: config.CacheConfig{MaxEntries: 64},
	}
	for _, fn := range tune {
		fn(cfg)
	}

	sh := shim.New(shim.Options{
		Describer:   stubDescriber{},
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

type upstreamRecorder struct {
	path    string
	body    []byte
	headers http.Header
	hits    int
}

func (u *upstreamRecorder) record(r *http.Request) {
	u.hits++
	u.path = r.URL.Path
	u.headers = r.Header.Clone()
	u.body, _ = io.ReadAll(r.Body)
}

func post(t *testing.T, url, key string, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

func TestAuthCoversPassThroughRoutes(t *testing.T) {
	proxy, rec := newTestProxy(t)

	// /v1/models is pure pass-through. Without auth here it is an
	// unauthenticated way to enumerate the upstream's models.
	resp, err := http.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if rec.hits != 0 {
		t.Error("an unauthenticated request must not reach upstream")
	}
}

func TestAuthAcceptsBearerAndXAPIKey(t *testing.T) {
	proxy, _ := newTestProxy(t)

	resp := post(t, proxy.URL+"/v1/models", "client-key", nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("bearer: status = %d, want 200", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/v1/models", nil)
	req.Header.Set("x-api-key", "client-key")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("x-api-key: status = %d, want 200", resp2.StatusCode)
	}
}

func TestAuthRejectsWrongKey(t *testing.T) {
	proxy, rec := newTestProxy(t)
	resp := post(t, proxy.URL+"/v1/chat/completions", "wrong-key", []byte(`{"model":"deepseek-chat"}`))
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if rec.hits != 0 {
		t.Error("a bad key must not reach upstream")
	}
}

func TestAuthDisabledWhenNoKeysConfigured(t *testing.T) {
	proxy, rec := newTestProxy(t, func(c *config.Config) { c.APIKeys = nil })

	resp, err := http.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 when auth is disabled", resp.StatusCode)
	}
	if rec.hits != 1 {
		t.Error("the request should have been forwarded")
	}
}

func TestNoImagesPassesThroughByteIdentical(t *testing.T) {
	proxy, rec := newTestProxy(t)

	// Deliberately quirky: unusual field order, an unknown extension, exotic
	// spacing, a large integer and literal < >. All of it must survive.
	original := []byte(`{"logprobs":true,"model":"deepseek-chat",` +
		`"x-client-ext":{"nested":[1,2,3]},"seed":9007199254740993,` +
		`"messages":[{"role":"user","content":"a < b && c > d"}]  ,"top_p":0.95}`)

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", original)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(rec.body, original) {
		t.Errorf("upstream got:\n%s\nwant byte-identical:\n%s", rec.body, original)
	}
}

func TestNonTextOnlyModelPassesThroughByteIdentical(t *testing.T) {
	proxy, rec := newTestProxy(t)

	// A vision-capable model needs no help from us, even with an image present.
	original := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,SU1H"}}]}]}`)

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", original)
	defer func() { _ = resp.Body.Close() }()

	if !bytes.Equal(rec.body, original) {
		t.Errorf("upstream got:\n%s\nwant byte-identical", rec.body)
	}
}

func TestInvalidJSONPassesThroughByteIdentical(t *testing.T) {
	proxy, rec := newTestProxy(t)
	original := []byte(`{"model":"deepseek-chat", this is not json`)

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", original)
	defer func() { _ = resp.Body.Close() }()

	if !bytes.Equal(rec.body, original) {
		t.Errorf("upstream got:\n%s\nwant byte-identical", rec.body)
	}
}

func TestRewriteReplacesImageAndFixesContentLength(t *testing.T) {
	proxy, rec := newTestProxy(t)

	original := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"look"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,SU1H"}}]}]}`)

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", original)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if bytes.Contains(rec.body, []byte("image_url")) {
		t.Error("no image_url may reach the text-only model")
	}
	if !bytes.Contains(rec.body, []byte("a description")) {
		t.Error("the description must reach upstream")
	}

	// Content-Length must describe the body actually sent, or upstream truncates.
	declared := rec.headers.Get("Content-Length")
	if declared == "" {
		t.Fatal("Content-Length missing")
	}
	if declared != strconv.Itoa(len(rec.body)) {
		t.Errorf("Content-Length = %s, but body is %d bytes", declared, len(rec.body))
	}

	// The body must still be valid JSON.
	var parsed map[string]any
	if err := json.Unmarshal(rec.body, &parsed); err != nil {
		t.Errorf("rewritten body is not valid JSON: %v", err)
	}
}

func TestOversizeBodyStreamsThroughUntouched(t *testing.T) {
	proxy, rec := newTestProxy(t, func(c *config.Config) { c.MaxBodyBytes = 64 })

	// Over the cap and it contains an image: we must NOT buffer it, and we must
	// not rewrite it either. Forwarded untouched is the correct degradation.
	big := `{"model":"deepseek-chat","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` +
		strings.Repeat("A", 200) + `"}}]}]}`

	resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", []byte(big))
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: an oversize body must not be rejected", resp.StatusCode)
	}
	if string(rec.body) != big {
		t.Error("an oversize body must reach upstream unchanged")
	}
}

func TestMissingOrNonStringModelPassesThrough(t *testing.T) {
	tests := map[string]string{
		"missing model":    `{"messages":[{"role":"user","content":"hi"}]}`,
		"non-string model": `{"model":123,"messages":[{"role":"user","content":"hi"}]}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			proxy, rec := newTestProxy(t)
			resp := post(t, proxy.URL+"/v1/chat/completions", "client-key", []byte(body))
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want 200", resp.StatusCode)
			}
			if string(rec.body) != body {
				t.Errorf("upstream got %s, want it unchanged", rec.body)
			}
		})
	}
}

func TestUnknownRouteIsPassedThrough(t *testing.T) {
	proxy, rec := newTestProxy(t)
	resp := post(t, proxy.URL+"/v1/embeddings", "client-key", []byte(`{"model":"deepseek-chat"}`))
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if rec.path != "/v1/embeddings" {
		t.Errorf("upstream path = %q, want /v1/embeddings", rec.path)
	}
}

func TestClaudeRouteUsesClaudeAdapter(t *testing.T) {
	proxy, rec := newTestProxy(t)

	original := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":[` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"SU1H"}}]}]}`)

	resp := post(t, proxy.URL+"/v1/messages", "client-key", original)
	defer func() { _ = resp.Body.Close() }()

	if bytes.Contains(rec.body, []byte(`"source"`)) {
		t.Error("the Claude image source must be gone")
	}
	if !bytes.Contains(rec.body, []byte("a description")) {
		t.Error("the description must reach upstream")
	}
}
