# visionshim Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build an HTTP shim that lets text-only models (DeepSeek, GLM) answer questions about images, by replacing image parts with vision-model descriptions before forwarding upstream.

**Architecture:** A reverse proxy in front of CLIProxyAPI. Per-format adapters locate and replace image parts in the parsed JSON body; a vision client turns image bytes into text; a shim orchestrates the two behind a cache. Anything that needs no rewrite is forwarded as the ORIGINAL bytes — never re-serialized.

**Tech Stack:** Go 1.26, stdlib only except `gopkg.in/yaml.v3`. Tests use `net/http/httptest` and fake describers; no test may touch the real network.

---

## Read first

- `docs/superpowers/specs/2026-08-27-visionshim-design.md` — the approved design and the rationale behind every decision.
- `AGENTS.md` — conventions plus the eight **Invariants**. Breaking an invariant is a bug even when tests pass.

Non-obvious rules that this plan depends on, repeated here so you do not have to hold the whole spec in your head:

- **Lossless forwarding.** A request with no images must reach upstream byte-identical. When nothing needs rewriting, send the original `[]byte` — do not marshal a parsed map back out.
- **Never be the cause of failure.** Every internal error degrades to transparent forwarding or a placeholder. Never return 5xx from our own logic. The only request we reject is one that fails client auth. Startup validation is exempt — it may refuse to boot.
- **The vision budget is shared across the whole phase**, not per call. One context with one deadline covers all concurrent vision calls.
- **`max_images` caps vision CALLS, not images.** Cache hits are free. When the uncached set exceeds the cap, keep the LAST N in document order.
- **Failed and skipped descriptions are never cached.**
- **No timeout on upstream forwarding.** `ReadHeaderTimeout` only; never `WriteTimeout`.

## Deviations from the spec

The spec's "核心接口" block is illustrative. Two refinements, both to preserve stated invariants. Apply them, and update the spec's interface block when the code lands.

1. **`Describer` takes `vision.Image`, not `adapter.MediaRef`.** If `vision` accepted a `MediaRef` it would import `adapter`, breaking "`adapter` and `vision` must stay mutually unaware." `vision` defines its own tiny `Image` type; `shim` converts. `shim` is the only package that imports both.
2. **`MediaRef` carries a `DecodeErr` field.** The spec requires "base64 decode failure → placeholder for that image, others normal." If `LocateMedia` dropped undecodable refs, the broken image part would survive into the upstream request and the text-only model would 400 — the exact failure we exist to prevent. So the ref is returned, flagged, and replaced with a placeholder.

## File structure

```
main.go                      startup, wiring, graceful shutdown
config.yaml.example          config template (config.yaml is gitignored)
internal/
  config/
    config.go                types, defaults, load, env expansion, validation
    config_test.go
    match.go                 text-only model matching (prefix*, case-insensitive)
    match_test.go
  adapter/
    adapter.go               Adapter interface, MediaRef, shared data-URL + replace helpers
    adapter_test.go
    openai.go                OpenAI format: locate + replace
    openai_test.go
    claude.go                Claude format: locate + replace
    claude_test.go
    registry.go              route path -> adapter
    registry_test.go
  vision/
    vision.go                Image type, Config
    client.go                HTTP call, response parsing
    client_test.go
  cache/
    lru.go                   LRU keyed by content hash + model + prompt
    lru_test.go
  shim/
    shim.go                  orchestration: parse -> locate -> describe -> replace -> serialize
    describe.go              cache lookup, dedup, cap, shared-budget concurrency
    placeholder.go           the two placeholder strings
    shim_test.go
    describe_test.go
  proxy/
    server.go                routing, auth, bounded body read, shim integration
    server_test.go
    forward.go               upstream forwarding, headers, Content-Length, SSE flush
    forward_test.go
```

Dependency direction, enforced by review: `proxy` → `shim` → `adapter` / `vision` / `cache`, all → `config`.

## Public API, fixed up front

Later tasks reference these exact names. Do not rename them mid-flight.

```go
// internal/config
type Config struct { Listen string; APIKeys []string; MaxBodyBytes int64;
    Upstream UpstreamConfig; Vision VisionConfig; TextOnlyModels []string;
    Cache CacheConfig; LogLevel string }
func Load(path string) (*Config, error)
func (c *Config) IsTextOnly(model string) bool
func (c *Config) AuthRequired() bool
func (c *Config) ValidKey(key string) bool
func MatchModel(model string, patterns []string) bool

// internal/adapter
type MediaKind string
const KindImage MediaKind = "image"
type MediaRef struct { Kind MediaKind; MIMEType string; Data []byte; URL string;
    DecodeErr error; container map[string]any }
type Adapter interface {
    Format() string
    LocateMedia(body map[string]any) ([]MediaRef, error)
    ReplaceMedia(ref MediaRef, text string) error
}
func ForPath(path string) (Adapter, bool)

// internal/vision
type Image struct { MIMEType string; Data []byte; URL string }
type Client struct { /* ... */ }
func NewClient(cfg Config) *Client
func (c *Client) Describe(ctx context.Context, img Image) (string, error)

// internal/cache
func Key(contentHash, model, prompt string) string
func HashContent(data []byte, url string) string
type LRU struct { /* ... */ }
func New(maxEntries int) *LRU
func (l *LRU) Get(key string) (string, bool)
func (l *LRU) Put(key, value string)

// internal/shim
type Describer interface { Describe(ctx context.Context, img vision.Image) (string, error) }
type Cache interface { Get(key string) (string, bool); Put(key, value string) }
type Result struct { Body []byte; Rewritten bool }
func New(opts Options) *Shim
func (s *Shim) Process(ctx context.Context, ad adapter.Adapter, raw []byte) Result

// internal/proxy
func NewServer(cfg *config.Config, sh *shim.Shim, logger *slog.Logger) *Server
func (s *Server) Handler() http.Handler
```

`Describer` lives in `shim` (consumer-side interface); `vision.Client` satisfies it structurally. `Describer` implementations MUST honor `ctx` — the shared-budget invariant depends on it.

---

### Task 1: Scaffolding and config template

**Files:**
- Create: `config.yaml.example`

- [ ] **Step 1: Write the config template**

This is the file users copy to `config.yaml`. Every comment here is load-bearing — it is the only place a user learns that `timeout` is a phase budget and that an empty `api_keys` refuses to boot on a non-loopback address.

```yaml
# Listen address. Use 0.0.0.0 when LAN devices (NextChat on a phone, etc.) must
# reach it. Default port 8318 avoids colliding with CLIProxyAPI's 8317.
listen: "0.0.0.0:8318"

# Client credentials. A client must present one of these, or it gets 401.
# Leaving this empty means no auth check, and is only allowed when `listen` binds
# a loopback address — otherwise startup fails on purpose.
api_keys:
  - "${VISIONSHIM_API_KEY}"

# Upper bound on the body we buffer for rewriting. Larger bodies stream through
# untouched. base64 images are big; without a cap this is an OOM vector.
max_body_bytes: 33554432 # 32 MiB

upstream:
  # Backend root, WITHOUT /v1. Points at CLIProxyAPI.
  base_url: "http://127.0.0.1:8317"
  # Credential for the backend. Leave empty to relay the client's own credential.
  api_key: "${UPSTREAM_API_KEY}"

vision:
  model: "gemini-3.5-flash"
  prompt: |
    详细描述这张图片的内容。如果包含文字、表格、代码或报错信息，
    请完整转录，不要概括。
  # Leave empty to reuse upstream's address and credential.
  base_url: ""
  api_key: ""
  # Budget for the ENTIRE vision phase, not per call.
  timeout: "60s"
  # Max vision CALLS per request. Cache hits do not count.
  max_images: 8
  concurrency: 4

# Text-only model list. Trailing * is a prefix match. Case-insensitive.
text_only_models:
  - "deepseek-chat"
  - "deepseek-reasoner"
  - "glm-4-*"

cache:
  max_entries: 1000

log_level: "info"
```

- [ ] **Step 2: Verify the toolchain and module**

Run: `go version && go mod tidy && go build ./...`
Expected: Go 1.26+, `go.mod` keeps `gopkg.in/yaml.v3`, build succeeds with no packages yet.

- [ ] **Step 3: Commit**

```bash
git add config.yaml.example go.mod go.sum
git commit -m "chore: add config template"
```

### Task 2: Model matching

Matching decides whether we touch a request at all. Get it wrong in the permissive direction and we rewrite requests for vision-capable models that never needed it.

**Files:**
- Create: `internal/config/match.go`
- Test: `internal/config/match_test.go`

- [ ] **Step 1: Write the failing test**

```go
package config

import "testing"

func TestMatchModel(t *testing.T) {
	patterns := []string{"deepseek-chat", "deepseek-reasoner", "glm-4-*"}

	tests := []struct {
		name  string
		model string
		want  bool
	}{
		{"exact match", "deepseek-chat", true},
		{"case insensitive", "DeepSeek-Chat", true},
		{"prefix wildcard", "glm-4-plus", true},
		{"prefix wildcard other suffix", "glm-4-air", true},
		{"prefix wildcard bare stem does not match", "glm-4-", true},
		{"no match", "gpt-4o", false},
		{"partial is not a match", "deepseek", false},
		{"wildcard must not match different stem", "glm-3-turbo", false},
		{"empty model", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MatchModel(tt.model, patterns); got != tt.want {
				t.Errorf("MatchModel(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

func TestMatchModelEmptyPatterns(t *testing.T) {
	if MatchModel("deepseek-chat", nil) {
		t.Error("empty pattern list must match nothing")
	}
}

func TestMatchModelCatchAll(t *testing.T) {
	if !MatchModel("anything", []string{"*"}) {
		t.Error(`"*" must match everything`)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config/ -run TestMatchModel -v`
Expected: FAIL — `undefined: MatchModel`

- [ ] **Step 3: Write minimal implementation**

```go
// Package config loads and validates visionshim configuration.
package config

import "strings"

// MatchModel reports whether model matches any pattern. Matching is
// case-insensitive. A trailing "*" makes the pattern a prefix match.
func MatchModel(model string, patterns []string) bool {
	if model == "" {
		return false
	}
	m := strings.ToLower(model)
	for _, pattern := range patterns {
		p := strings.ToLower(strings.TrimSpace(pattern))
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "*") {
			if strings.HasPrefix(m, strings.TrimSuffix(p, "*")) {
				return true
			}
			continue
		}
		if m == p {
			return true
		}
	}
	return false
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/config/ -run TestMatchModel -v`
Expected: PASS, all subtests.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/config/
git commit -m "feat(config): add text-only model matching"
```

### Task 3: Config types, defaults, env expansion, URL normalization

Three behaviors that are easy to get subtly wrong and are all tested here:

- `${VAR}` expansion. An **unset** var must produce **no key**, not an empty-string key. An empty-string key would be a credential that matches an empty header.
- `upstream.base_url` must have a trailing `/v1` and extra slashes stripped. Users copy the URL out of a client config where `/v1` is expected, so this is the single most common misconfiguration.
- `vision.base_url` / `vision.api_key` fall back to `upstream`'s values when empty.

**Files:**
- Create: `internal/config/config.go`
- Test: `internal/config/config_test.go`

- [ ] **Step 1: Write the failing test**

```go
package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadDefaults(t *testing.T) {
	path := writeConfig(t, `
listen: "127.0.0.1:8318"
upstream:
  base_url: "http://127.0.0.1:8317"
vision:
  model: "gemini-3.5-flash"
  prompt: "describe"
text_only_models:
  - "deepseek-chat"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxBodyBytes != defaultMaxBodyBytes {
		t.Errorf("MaxBodyBytes = %d, want %d", cfg.MaxBodyBytes, defaultMaxBodyBytes)
	}
	if cfg.Vision.Timeout != 60*time.Second {
		t.Errorf("Vision.Timeout = %v, want 60s", cfg.Vision.Timeout)
	}
	if cfg.Vision.MaxImages != 8 {
		t.Errorf("Vision.MaxImages = %d, want 8", cfg.Vision.MaxImages)
	}
	if cfg.Vision.Concurrency != 4 {
		t.Errorf("Vision.Concurrency = %d, want 4", cfg.Vision.Concurrency)
	}
	if cfg.Cache.MaxEntries != 1000 {
		t.Errorf("Cache.MaxEntries = %d, want 1000", cfg.Cache.MaxEntries)
	}
	if cfg.LogLevel != "info" {
		t.Errorf("LogLevel = %q, want info", cfg.LogLevel)
	}
}

func TestLoadParsesTimeoutString(t *testing.T) {
	path := writeConfig(t, `
listen: "127.0.0.1:8318"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p", timeout: "90s" }
text_only_models: ["deepseek-chat"]
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Vision.Timeout != 90*time.Second {
		t.Errorf("Vision.Timeout = %v, want 90s", cfg.Vision.Timeout)
	}
}

func TestLoadStripsV1Suffix(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"http://127.0.0.1:8317/v1", "http://127.0.0.1:8317"},
		{"http://127.0.0.1:8317/v1/", "http://127.0.0.1:8317"},
		{"http://127.0.0.1:8317//", "http://127.0.0.1:8317"},
		{"http://127.0.0.1:8317", "http://127.0.0.1:8317"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			path := writeConfig(t, `
listen: "127.0.0.1:8318"
upstream: { base_url: "`+tt.in+`" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`)
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Upstream.BaseURL != tt.want {
				t.Errorf("BaseURL = %q, want %q", cfg.Upstream.BaseURL, tt.want)
			}
		})
	}
}

func TestLoadExpandsEnvAndDropsUnset(t *testing.T) {
	t.Setenv("VS_TEST_KEY", "secret-key")
	// VS_TEST_MISSING is deliberately not set.
	path := writeConfig(t, `
listen: "127.0.0.1:8318"
api_keys:
  - "${VS_TEST_KEY}"
  - "${VS_TEST_MISSING}"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.APIKeys) != 1 {
		t.Fatalf("APIKeys = %v, want exactly 1 (unset vars must be dropped)", cfg.APIKeys)
	}
	if cfg.APIKeys[0] != "secret-key" {
		t.Errorf("APIKeys[0] = %q, want secret-key", cfg.APIKeys[0])
	}
	if cfg.ValidKey("") {
		t.Error("empty key must never validate")
	}
	if !cfg.ValidKey("secret-key") {
		t.Error("configured key must validate")
	}
}

func TestLoadVisionFallsBackToUpstream(t *testing.T) {
	t.Setenv("VS_UP_KEY", "up-key")
	path := writeConfig(t, `
listen: "127.0.0.1:8318"
upstream:
  base_url: "http://127.0.0.1:8317/v1"
  api_key: "${VS_UP_KEY}"
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Vision.BaseURL != "http://127.0.0.1:8317" {
		t.Errorf("Vision.BaseURL = %q, want upstream's normalized URL", cfg.Vision.BaseURL)
	}
	if cfg.Vision.APIKey != "up-key" {
		t.Errorf("Vision.APIKey = %q, want up-key", cfg.Vision.APIKey)
	}
}

func TestIsTextOnly(t *testing.T) {
	cfg := &Config{TextOnlyModels: []string{"glm-4-*"}}
	if !cfg.IsTextOnly("GLM-4-Plus") {
		t.Error("expected glm-4-plus to be text-only")
	}
	if cfg.IsTextOnly("gpt-4o") {
		t.Error("expected gpt-4o not to be text-only")
	}
}

func TestAuthRequired(t *testing.T) {
	if (&Config{}).AuthRequired() {
		t.Error("no keys means no auth check")
	}
	if !(&Config{APIKeys: []string{"k"}}).AuthRequired() {
		t.Error("configured keys means auth required")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config/ -v`
Expected: FAIL — `undefined: Load`, `undefined: Config`, `undefined: defaultMaxBodyBytes`

- [ ] **Step 3: Write the types and defaults**

Note `Timeout time.Duration` with a YAML string value like `"60s"`: `yaml.v3` calls `time.ParseDuration` for duration-typed fields, so no custom unmarshaler is needed. `TestLoadParsesTimeoutString` is what guards that assumption.

```go
package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults applied when a field is absent from the config file.
const (
	defaultListen       = "0.0.0.0:8318"
	defaultMaxBodyBytes = 32 << 20 // 32 MiB
	defaultVisionModel  = "gemini-3.5-flash"
	defaultTimeout      = 60 * time.Second
	defaultMaxImages    = 8
	defaultConcurrency  = 4
	defaultCacheEntries = 1000
	defaultLogLevel     = "info"
)

// Config is the full service configuration.
type Config struct {
	Listen         string         `yaml:"listen"`
	APIKeys        []string       `yaml:"api_keys"`
	MaxBodyBytes   int64          `yaml:"max_body_bytes"`
	Upstream       UpstreamConfig `yaml:"upstream"`
	Vision         VisionConfig   `yaml:"vision"`
	TextOnlyModels []string       `yaml:"text_only_models"`
	Cache          CacheConfig    `yaml:"cache"`
	LogLevel       string         `yaml:"log_level"`
}

// UpstreamConfig points at the backend that serves the text-only models.
type UpstreamConfig struct {
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
}

// VisionConfig configures the image-to-text model and the phase that calls it.
type VisionConfig struct {
	Model  string `yaml:"model"`
	Prompt string `yaml:"prompt"`
	// BaseURL and APIKey fall back to the upstream values when empty.
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
	// Timeout budgets the ENTIRE vision phase, not a single call.
	Timeout time.Duration `yaml:"timeout"`
	// MaxImages caps vision CALLS per request; cache hits do not count.
	MaxImages   int `yaml:"max_images"`
	Concurrency int `yaml:"concurrency"`
}

// CacheConfig bounds the description cache.
type CacheConfig struct {
	MaxEntries int `yaml:"max_entries"`
}

// IsTextOnly reports whether model is in the text-only list.
func (c *Config) IsTextOnly(model string) bool {
	return MatchModel(model, c.TextOnlyModels)
}

// AuthRequired reports whether client credentials are checked.
func (c *Config) AuthRequired() bool { return len(c.APIKeys) > 0 }

// ValidKey reports whether key is one of the configured client credentials.
// An empty key never validates, so a missing header cannot pass.
func (c *Config) ValidKey(key string) bool {
	if key == "" {
		return false
	}
	for _, k := range c.APIKeys {
		if k == key {
			return true
		}
	}
	return false
}
```

- [ ] **Step 4: Write Load, expansion and normalization**

Append to `internal/config/config.go`:

```go
var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${VAR} with the environment value. Unset vars expand to "".
func expandEnv(s string) string {
	return envPattern.ReplaceAllStringFunc(s, func(match string) string {
		return os.Getenv(envPattern.FindStringSubmatch(match)[1])
	})
}

// normalizeBaseURL strips a trailing /v1 and any redundant trailing slashes.
// Clients expect /v1 in their own config, so users paste it here by habit.
func normalizeBaseURL(raw string) string {
	u := strings.TrimSpace(raw)
	u = strings.TrimRight(u, "/")
	u = strings.TrimSuffix(u, "/v1")
	return strings.TrimRight(u, "/")
}

// Load reads, expands, defaults and validates the config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var cfg Config
	if errUnmarshal := yaml.Unmarshal(data, &cfg); errUnmarshal != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, errUnmarshal)
	}

	cfg.applyEnv()
	cfg.applyDefaults()

	return &cfg, nil
}

// applyEnv expands ${VAR} in every value that may hold one, and drops API keys
// that expanded to nothing — an empty key would match an empty header.
func (c *Config) applyEnv() {
	c.Listen = expandEnv(c.Listen)
	c.Upstream.BaseURL = expandEnv(c.Upstream.BaseURL)
	c.Upstream.APIKey = expandEnv(c.Upstream.APIKey)
	c.Vision.BaseURL = expandEnv(c.Vision.BaseURL)
	c.Vision.APIKey = expandEnv(c.Vision.APIKey)
	c.Vision.Model = expandEnv(c.Vision.Model)

	keys := make([]string, 0, len(c.APIKeys))
	for _, k := range c.APIKeys {
		if expanded := strings.TrimSpace(expandEnv(k)); expanded != "" {
			keys = append(keys, expanded)
		}
	}
	c.APIKeys = keys
}

// applyDefaults fills absent fields and resolves the vision fallbacks.
func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = defaultListen
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = defaultMaxBodyBytes
	}
	c.Upstream.BaseURL = normalizeBaseURL(c.Upstream.BaseURL)

	if c.Vision.Model == "" {
		c.Vision.Model = defaultVisionModel
	}
	if c.Vision.Timeout <= 0 {
		c.Vision.Timeout = defaultTimeout
	}
	if c.Vision.MaxImages <= 0 {
		c.Vision.MaxImages = defaultMaxImages
	}
	if c.Vision.Concurrency <= 0 {
		c.Vision.Concurrency = defaultConcurrency
	}
	// Reuse upstream's endpoint and credential unless overridden.
	if c.Vision.BaseURL == "" {
		c.Vision.BaseURL = c.Upstream.BaseURL
	} else {
		c.Vision.BaseURL = normalizeBaseURL(c.Vision.BaseURL)
	}
	if c.Vision.APIKey == "" {
		c.Vision.APIKey = c.Upstream.APIKey
	}

	if c.Cache.MaxEntries <= 0 {
		c.Cache.MaxEntries = defaultCacheEntries
	}
	if c.LogLevel == "" {
		c.LogLevel = defaultLogLevel
	}
}
```

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test ./internal/config/ -v`
Expected: PASS, every test.

- [ ] **Step 6: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/config/
git commit -m "feat(config): add types, defaults, env expansion and URL normalization"
```

### Task 4: Validation, including the loopback hard check

This is the one place the service is allowed to refuse to start. The reason is in the spec: `listen` defaults to `0.0.0.0`, so a user who copies the template, edits `upstream.base_url` and runs it would otherwise get a globally unauthenticated open proxy that exposes their upstream account pool to the whole LAN.

The subtle case is `":8318"` — an omitted host means **all interfaces**, not loopback. Treat it as non-loopback.

**Files:**
- Modify: `internal/config/config.go` (add `validate`, `Warnings`; call `validate` from `Load`)
- Modify: `internal/config/config_test.go` (append)

- [ ] **Step 1: Write the failing test**

Append to `internal/config/config_test.go`:

```go
func TestValidateRejectsOpenProxy(t *testing.T) {
	tests := []struct {
		name      string
		listen    string
		wantError bool
	}{
		{"wildcard v4 without keys", "0.0.0.0:8318", true},
		{"omitted host means all interfaces", ":8318", true},
		{"wildcard v6 without keys", "[::]:8318", true},
		{"routable address without keys", "192.168.1.10:8318", true},
		{"loopback v4 is fine", "127.0.0.1:8318", false},
		{"loopback v4 alt is fine", "127.0.0.2:8318", false},
		{"loopback v6 is fine", "[::1]:8318", false},
		{"localhost is fine", "localhost:8318", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, `
listen: "`+tt.listen+`"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`)
			_, err := Load(path)
			if tt.wantError && err == nil {
				t.Fatal("expected Load to refuse an unauthenticated non-loopback listener")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestValidateAllowsWildcardWithKeys(t *testing.T) {
	t.Setenv("VS_KEY", "k")
	path := writeConfig(t, `
listen: "0.0.0.0:8318"
api_keys: ["${VS_KEY}"]
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`)
	if _, err := Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

func TestValidateRequiredFields(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"missing upstream base_url", `
listen: "127.0.0.1:8318"
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`},
		{"non-http upstream scheme", `
listen: "127.0.0.1:8318"
upstream: { base_url: "ftp://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`},
		{"missing vision prompt", `
listen: "127.0.0.1:8318"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m" }
text_only_models: ["deepseek-chat"]
`},
		{"empty text_only_models", `
listen: "127.0.0.1:8318"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
`},
		{"malformed listen", `
listen: "not-an-address"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, tt.body)); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestWarningsFlagsMissingVisionCredential(t *testing.T) {
	path := writeConfig(t, `
listen: "127.0.0.1:8318"
upstream: { base_url: "http://127.0.0.1:8317" }
vision: { model: "m", prompt: "p" }
text_only_models: ["deepseek-chat"]
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings()) == 0 {
		t.Error("expected a warning when vision has no resolvable credential")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config/ -run 'TestValidate|TestWarnings' -v`
Expected: FAIL — `cfg.Warnings undefined`, and the open-proxy cases pass Load instead of erroring.

- [ ] **Step 3: Write the implementation**

Append to `internal/config/config.go`:

```go
// isLoopbackListen reports whether addr binds only the loopback interface.
// An omitted host (":8318") binds ALL interfaces and is therefore not loopback.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validate enforces the constraints that must hold before the server starts.
func (c *Config) validate() error {
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q is not a valid host:port: %w", c.Listen, err)
	}

	// The only hard security gate. See the design doc: the default listen
	// address is 0.0.0.0, so booting without keys would expose the upstream
	// account pool to the whole LAN.
	if !c.AuthRequired() && !isLoopbackListen(c.Listen) {
		return fmt.Errorf(
			"api_keys is empty while listen %q is not loopback: this would be an "+
				"open proxy. Either set api_keys, or bind 127.0.0.1", c.Listen)
	}

	if c.Upstream.BaseURL == "" {
		return fmt.Errorf("upstream.base_url is required")
	}
	u, err := url.Parse(c.Upstream.BaseURL)
	if err != nil {
		return fmt.Errorf("upstream.base_url %q is not a valid URL: %w", c.Upstream.BaseURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("upstream.base_url must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("upstream.base_url %q has no host", c.Upstream.BaseURL)
	}

	if strings.TrimSpace(c.Vision.Prompt) == "" {
		return fmt.Errorf("vision.prompt is required: description quality is the ceiling of this feature")
	}
	if _, errVision := url.Parse(c.Vision.BaseURL); errVision != nil {
		return fmt.Errorf("vision.base_url %q is not a valid URL: %w", c.Vision.BaseURL, errVision)
	}
	if len(c.TextOnlyModels) == 0 {
		return fmt.Errorf("text_only_models is empty: nothing would ever be rewritten")
	}
	return nil
}

// Warnings reports configurations that are legal but likely mistakes. main logs
// these at startup; they never block booting.
func (c *Config) Warnings() []string {
	var out []string
	if c.Vision.APIKey == "" {
		out = append(out, "vision has no credential (vision.api_key and upstream.api_key are both "+
			"empty): if the vision endpoint requires auth, every image will fall back to a placeholder")
	}
	if !c.AuthRequired() {
		out = append(out, "api_keys is empty: client authentication is disabled")
	}
	return out
}
```

Extend the import block to `"net"` and `"net/url"`, then wire validation into `Load` by replacing its final `return`:

```go
	cfg.applyEnv()
	cfg.applyDefaults()

	if errValidate := cfg.validate(); errValidate != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, errValidate)
	}

	return &cfg, nil
```

- [ ] **Step 4: Run the whole package**

Run: `go test ./internal/config/ -v`
Expected: PASS. If `TestLoadDefaults` now fails, it is because its fixture uses a loopback listener — confirm it does.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/config/
git commit -m "feat(config): validate config and refuse unauthenticated open proxy"
```

### Task 5: Cache key and LRU

The cache key is **not** just the image hash. It is `sha256(content) + model + sha256(prompt)`. Without the model and prompt in the key, editing the prompt keeps serving descriptions produced by the old one, and you conclude your config change had no effect. That is the single most likely time-waster during tuning.

Remote URL images hash the URL string; we never download them.

The LRU must be safe for concurrent use — one shim serves many requests.

**Files:**
- Create: `internal/cache/lru.go`
- Test: `internal/cache/lru_test.go`

- [ ] **Step 1: Write the failing test**

```go
package cache

import (
	"sync"
	"testing"
)

func TestKeyVariesByModelAndPrompt(t *testing.T) {
	h := HashContent([]byte("image-bytes"), "")

	base := Key(h, "gemini-3.5-flash", "describe this")
	otherModel := Key(h, "gpt-4o", "describe this")
	otherPrompt := Key(h, "gemini-3.5-flash", "transcribe everything")

	if base == otherModel {
		t.Error("changing the vision model must change the key")
	}
	if base == otherPrompt {
		t.Error("changing the prompt must change the key")
	}
	if base != Key(h, "gemini-3.5-flash", "describe this") {
		t.Error("same inputs must produce the same key")
	}
}

func TestHashContent(t *testing.T) {
	if HashContent([]byte("a"), "") == HashContent([]byte("b"), "") {
		t.Error("different bytes must hash differently")
	}
	if HashContent(nil, "http://x/1.png") == HashContent(nil, "http://x/2.png") {
		t.Error("different URLs must hash differently")
	}
	// A URL identifies the image; we do not fetch it, so the URL wins.
	if HashContent(nil, "http://x/1.png") != HashContent([]byte("ignored"), "http://x/1.png") {
		t.Error("when a URL is present it must determine the hash")
	}
}

func TestLRUGetPut(t *testing.T) {
	c := New(2)
	if _, ok := c.Get("missing"); ok {
		t.Error("empty cache must miss")
	}
	c.Put("a", "desc-a")
	got, ok := c.Get("a")
	if !ok || got != "desc-a" {
		t.Errorf("Get(a) = %q, %v; want desc-a, true", got, ok)
	}
}

func TestLRUEvictsOldest(t *testing.T) {
	c := New(2)
	c.Put("a", "1")
	c.Put("b", "2")
	c.Put("c", "3") // evicts "a"

	if _, ok := c.Get("a"); ok {
		t.Error("a should have been evicted")
	}
	if _, ok := c.Get("b"); !ok {
		t.Error("b should still be present")
	}
	if _, ok := c.Get("c"); !ok {
		t.Error("c should be present")
	}
}

func TestLRUGetRefreshesRecency(t *testing.T) {
	c := New(2)
	c.Put("a", "1")
	c.Put("b", "2")
	c.Get("a")      // "a" is now the most recently used
	c.Put("c", "3") // so "b" is the one evicted

	if _, ok := c.Get("b"); ok {
		t.Error("b should have been evicted after a was refreshed")
	}
	if _, ok := c.Get("a"); !ok {
		t.Error("a should have survived")
	}
}

func TestLRUPutOverwrites(t *testing.T) {
	c := New(2)
	c.Put("a", "old")
	c.Put("a", "new")
	if got, _ := c.Get("a"); got != "new" {
		t.Errorf("Get(a) = %q, want new", got)
	}
	if c.Len() != 1 {
		t.Errorf("Len() = %d, want 1", c.Len())
	}
}

func TestLRUConcurrent(t *testing.T) {
	c := New(64)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := Key(HashContent([]byte{byte(n)}, ""), "m", "p")
			c.Put(key, "value")
			c.Get(key)
		}(i)
	}
	wg.Wait()
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/cache/ -v`
Expected: FAIL — `undefined: Key`, `undefined: HashContent`, `undefined: New`

- [ ] **Step 3: Write the implementation**

```go
// Package cache stores vision descriptions keyed by content, model and prompt.
package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

// HashContent identifies an image. A remote URL identifies the image on its own
// and is used verbatim, because we deliberately never download it.
func HashContent(data []byte, url string) string {
	sum := sha256.New()
	if url != "" {
		sum.Write([]byte("url:"))
		sum.Write([]byte(url))
	} else {
		sum.Write([]byte("data:"))
		sum.Write(data)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// Key combines the content hash with the vision model and prompt fingerprint.
// Model and prompt MUST be part of the key: otherwise a prompt change keeps
// serving descriptions produced by the previous prompt.
func Key(contentHash, model, prompt string) string {
	promptSum := sha256.Sum256([]byte(prompt))
	return contentHash + "|" + model + "|" + hex.EncodeToString(promptSum[:])
}

type entry struct {
	key   string
	value string
}

// LRU is a fixed-capacity, concurrency-safe description cache.
type LRU struct {
	mu         sync.Mutex
	maxEntries int
	order      *list.List               // front = most recently used
	items      map[string]*list.Element // key -> element holding *entry
}

// New returns an LRU holding at most maxEntries descriptions.
func New(maxEntries int) *LRU {
	if maxEntries <= 0 {
		maxEntries = 1
	}
	return &LRU{
		maxEntries: maxEntries,
		order:      list.New(),
		items:      make(map[string]*list.Element, maxEntries),
	}
}

// Get returns the cached description for key, if present.
func (l *LRU) Get(key string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	el, ok := l.items[key]
	if !ok {
		return "", false
	}
	l.order.MoveToFront(el)
	return el.Value.(*entry).value, true
}

// Put stores a description, evicting the least recently used entry if needed.
func (l *LRU) Put(key, value string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if el, ok := l.items[key]; ok {
		el.Value.(*entry).value = value
		l.order.MoveToFront(el)
		return
	}

	l.items[key] = l.order.PushFront(&entry{key: key, value: value})

	for l.order.Len() > l.maxEntries {
		oldest := l.order.Back()
		if oldest == nil {
			return
		}
		l.order.Remove(oldest)
		delete(l.items, oldest.Value.(*entry).key)
	}
}

// Len returns the number of cached descriptions.
func (l *LRU) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.order.Len()
}
```

- [ ] **Step 4: Run tests, including the race detector**

Run: `go test ./internal/cache/ -race -v`
Expected: PASS with no race reports.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/cache/
git commit -m "feat(cache): add LRU keyed by content hash, model and prompt"
```

### Task 6: Adapter interface and shared helpers

Two helpers both format adapters need.

`parseDataURL` handles `data:image/png;base64,...`. Real clients sometimes omit base64 padding, so fall back to the raw (unpadded) encoding rather than declaring the image broken.

`replaceWithText` is where the lossless invariant is easy to violate. It must delete **only** the media-specific keys and leave every unknown sibling key alone. If it cleared the whole map, a `cache_control` breakpoint or a client extension sitting next to `image_url` would silently vanish — a rewrite we were never asked to make.

**Files:**
- Create: `internal/adapter/adapter.go`
- Test: `internal/adapter/adapter_test.go`

- [ ] **Step 1: Write the failing test**

```go
package adapter

import (
	"encoding/base64"
	"testing"
)

func TestParseDataURL(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString([]byte("PNGDATA"))

	mime, data, err := parseDataURL("data:image/png;base64," + raw)
	if err != nil {
		t.Fatalf("parseDataURL: %v", err)
	}
	if mime != "image/png" {
		t.Errorf("mime = %q, want image/png", mime)
	}
	if string(data) != "PNGDATA" {
		t.Errorf("data = %q, want PNGDATA", data)
	}
}

func TestParseDataURLUnpadded(t *testing.T) {
	// Some clients strip base64 padding. That is not a broken image.
	unpadded := base64.RawStdEncoding.EncodeToString([]byte("abcde"))
	_, data, err := parseDataURL("data:image/jpeg;base64," + unpadded)
	if err != nil {
		t.Fatalf("parseDataURL on unpadded input: %v", err)
	}
	if string(data) != "abcde" {
		t.Errorf("data = %q, want abcde", data)
	}
}

func TestParseDataURLDefaultsMIME(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString([]byte("x"))
	mime, _, err := parseDataURL("data:;base64," + raw)
	if err != nil {
		t.Fatalf("parseDataURL: %v", err)
	}
	if mime != "application/octet-stream" {
		t.Errorf("mime = %q, want application/octet-stream", mime)
	}
}

func TestParseDataURLErrors(t *testing.T) {
	tests := []string{
		"https://example.com/a.png",       // not a data URL
		"data:image/png;base64",           // no comma
		"data:image/png;base64,!!!not!!!", // undecodable payload
	}
	for _, in := range tests {
		t.Run(in, func(t *testing.T) {
			if _, _, err := parseDataURL(in); err == nil {
				t.Errorf("parseDataURL(%q) should have failed", in)
			}
		})
	}
}

func TestReplaceWithTextPreservesSiblings(t *testing.T) {
	part := map[string]any{
		"type":          "image",
		"source":        map[string]any{"type": "base64"},
		"cache_control": map[string]any{"type": "ephemeral"},
		"x-client-ext":  "keep-me",
	}

	replaceWithText(part, "a description", "source")

	if part["type"] != "text" {
		t.Errorf("type = %v, want text", part["type"])
	}
	if part["text"] != "a description" {
		t.Errorf("text = %v, want the description", part["text"])
	}
	if _, present := part["source"]; present {
		t.Error("the media-specific key must be removed")
	}
	// Lossless forwarding: we were asked to replace the image, nothing else.
	if _, present := part["cache_control"]; !present {
		t.Error("cache_control must survive replacement")
	}
	if part["x-client-ext"] != "keep-me" {
		t.Error("unknown client extensions must survive replacement")
	}
}

func TestReplaceWithTextNilContainer(t *testing.T) {
	// Must not panic; a ref with no container is a bug elsewhere, not a crash here.
	if err := replaceWithText(nil, "text", "source"); err == nil {
		t.Error("expected an error for a nil container")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/adapter/ -v`
Expected: FAIL — `undefined: parseDataURL`, `undefined: replaceWithText`

- [ ] **Step 3: Write the implementation**

```go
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

	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		// Some clients omit padding. Try the raw encoding before giving up.
		data, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			return "", nil, fmt.Errorf("decode base64 data URL: %w", err)
		}
	}
	return mimeType, data, nil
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
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/adapter/ -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/adapter/
git commit -m "feat(adapter): add interface, MediaRef and shared helpers"
```

### Task 7: OpenAI adapter

Part shape: `{"type":"image_url","image_url":{"url":"data:image/png;base64,..."}}`. The `url` may also be `http(s):`.

In OpenAI format the system prompt is a normal entry in `messages`, so a single pass over `messages` covers everything.

Recognize **only** `type == "image_url"`. Do not sniff for anything that merely looks like an image, or a business field shaped like one gets rewritten — the reason the spec rejects generic JSON tree walking.

The most important test in this task is the negative one: a body with no images yields zero refs. That is what lets the caller forward original bytes.

**Files:**
- Create: `internal/adapter/openai.go`
- Test: `internal/adapter/openai_test.go`

- [ ] **Step 1: Write the failing test**

```go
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
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/adapter/ -run TestOpenAI -v`
Expected: FAIL — `undefined: OpenAI`

- [ ] **Step 3: Write the implementation**

```go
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
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/adapter/ -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/adapter/
git commit -m "feat(adapter): add OpenAI format adapter"
```

### Task 8: Claude adapter

Part shape: `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"..."}}`. Claude also allows `{"source":{"type":"url","url":"https://..."}}`.

Two differences from OpenAI that make separate location logic necessary:

- The part type is `image`, and the payload lives in `source`, with the MIME type in `source.media_type` rather than inside a data URL.
- `system` is a **top-level** field, not an entry in `messages`. Claude's system field holds text only, so there is nothing to locate there — but you must not assume the OpenAI layout and walk it looking for parts.

The replacement product is identical to OpenAI's, because `{"type":"text","text":"..."}` is the same in both formats.

**Files:**
- Create: `internal/adapter/claude.go`
- Test: `internal/adapter/claude_test.go`

- [ ] **Step 1: Write the failing test**

```go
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
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/adapter/ -run TestClaude -v`
Expected: FAIL — `undefined: Claude`

- [ ] **Step 3: Write the implementation**

```go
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
```

- [ ] **Step 4: Add the shared base64 helper**

`parseDataURL` already decodes with a raw-encoding fallback. Factor that out in `internal/adapter/adapter.go` so Claude reuses it, and have `parseDataURL` call it.

Add to `internal/adapter/adapter.go`:

```go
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
```

Then replace the base64 block at the end of `parseDataURL` with:

```go
	data, err := decodeBase64(payload)
	if err != nil {
		return "", nil, fmt.Errorf("decode base64 data URL: %w", err)
	}
	return mimeType, data, nil
```

- [ ] **Step 5: Run the whole package**

Run: `go test ./internal/adapter/ -v`
Expected: PASS, including the Task 6 and 7 tests.

- [ ] **Step 6: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/adapter/
git commit -m "feat(adapter): add Claude format adapter"
```

### Task 9: Adapter registry

Selection is **by route path, not by model name**. The endpoint a client posts to is a declaration of which format it is speaking; guessing from the model name would be inference where we already have a fact.

**Files:**
- Create: `internal/adapter/registry.go`
- Test: `internal/adapter/registry_test.go`

- [ ] **Step 1: Write the failing test**

```go
package adapter

import "testing"

func TestForPath(t *testing.T) {
	tests := []struct {
		path       string
		wantFormat string
		wantFound  bool
	}{
		{"/v1/chat/completions", "openai", true},
		{"/v1/chat/completions/", "openai", true},
		{"/v1/messages", "claude", true},
		{"/v1/messages/", "claude", true},
		{"/v1/models", "", false},
		{"/v1/embeddings", "", false},
		{"/", "", false},
		{"/v1/chat/completions/extra", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			ad, found := ForPath(tt.path)
			if found != tt.wantFound {
				t.Fatalf("ForPath(%q) found = %v, want %v", tt.path, found, tt.wantFound)
			}
			if found && ad.Format() != tt.wantFormat {
				t.Errorf("Format() = %q, want %q", ad.Format(), tt.wantFormat)
			}
		})
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/adapter/ -run TestForPath -v`
Expected: FAIL — `undefined: ForPath`

- [ ] **Step 3: Write the implementation**

```go
package adapter

import "strings"

// byPath maps a request path to the adapter for that format. Selection is by
// path, never by model name: the endpoint the client chose tells us the format.
var byPath = map[string]Adapter{
	"/v1/chat/completions": OpenAI{},
	"/v1/messages":         Claude{},
}

// ForPath returns the adapter registered for path, if any. A path with no
// adapter is a pass-through route.
func ForPath(path string) (Adapter, bool) {
	normalized := path
	if len(normalized) > 1 {
		normalized = strings.TrimSuffix(normalized, "/")
	}
	ad, ok := byPath[normalized]
	return ad, ok
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/adapter/ -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/adapter/
git commit -m "feat(adapter): add route-based adapter registry"
```

### Task 10: Vision client

`vision` turns image bytes into text and knows nothing about JSON request shapes. It defines its own `Image` type rather than importing `adapter.MediaRef`, which is what keeps `adapter` and `vision` mutually unaware.

**The HTTP client must NOT set its own `Timeout`.** The budget arrives through `ctx`, shared by every call in the phase. A per-client timeout would reintroduce exactly the stacking latency the shared budget exists to prevent.

An empty description is treated as a failure, per the spec: it would otherwise become a text part that says nothing while the model believes it saw the image.

**Files:**
- Create: `internal/vision/vision.go`, `internal/vision/client.go`
- Test: `internal/vision/client_test.go`

- [ ] **Step 1: Write the failing test**

```go
package vision

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testConfig(baseURL string) Config {
	return Config{
		BaseURL: baseURL,
		APIKey:  "vision-key",
		Model:   "gemini-3.5-flash",
		Prompt:  "describe this image",
	}
}

func TestDescribeSuccess(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"a red square"}}]}`))
	}))
	defer srv.Close()

	client := NewClient(testConfig(srv.URL))
	got, err := client.Describe(context.Background(), Image{
		MIMEType: "image/png",
		Data:     []byte("IMG"),
	})
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if got != "a red square" {
		t.Errorf("Describe = %q, want a red square", got)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer vision-key" {
		t.Errorf("Authorization = %q, want Bearer vision-key", gotAuth)
	}
	if gotBody["model"] != "gemini-3.5-flash" {
		t.Errorf("model = %v, want gemini-3.5-flash", gotBody["model"])
	}
	if stream, _ := gotBody["stream"].(bool); stream {
		t.Error("vision calls must not stream")
	}
	// The prompt and the inline image must both reach the model.
	raw, _ := json.Marshal(gotBody)
	if !strings.Contains(string(raw), "describe this image") {
		t.Error("configured prompt missing from the request")
	}
	if !strings.Contains(string(raw), "data:image/png;base64,") {
		t.Error("inline image must be sent as a data URL")
	}
}

func TestDescribeRemoteURLIsNotDownloaded(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	client := NewClient(testConfig(srv.URL))
	if _, err := client.Describe(context.Background(), Image{URL: "https://example.com/a.png"}); err != nil {
		t.Fatalf("Describe: %v", err)
	}
	raw, _ := json.Marshal(gotBody)
	if !strings.Contains(string(raw), "https://example.com/a.png") {
		t.Error("the remote URL must be passed through to the vision model")
	}
}

func TestDescribeUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer srv.Close()

	client := NewClient(testConfig(srv.URL))
	if _, err := client.Describe(context.Background(), Image{Data: []byte("IMG")}); err == nil {
		t.Fatal("expected an error on a 5xx response")
	}
}

func TestDescribeEmptyContentIsAnError(t *testing.T) {
	tests := map[string]string{
		"empty content": `{"choices":[{"message":{"content":""}}]}`,
		"no choices":    `{"choices":[]}`,
		"blank content": `{"choices":[{"message":{"content":"   "}}]}`,
	}
	for name, response := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(response))
			}))
			defer srv.Close()

			client := NewClient(testConfig(srv.URL))
			if _, err := client.Describe(context.Background(), Image{Data: []byte("IMG")}); err == nil {
				t.Error("an empty description must be reported as a failure")
			}
		})
	}
}

func TestDescribeHonorsContextDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // hang until the test lets go
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"late"}}]}`))
	}))
	defer srv.Close()
	defer close(release)

	client := NewClient(testConfig(srv.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.Describe(ctx, Image{Data: []byte("IMG")})
	if err == nil {
		t.Fatal("expected an error when the context deadline passes")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want it to wrap context.DeadlineExceeded", err)
	}
	// The client must not impose its own longer timeout.
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v; the client must return as soon as ctx expires", elapsed)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/vision/ -v`
Expected: FAIL — `undefined: NewClient`, `undefined: Config`, `undefined: Image`

- [ ] **Step 3: Write the types**

`internal/vision/vision.go`:

```go
// Package vision turns media bytes into text descriptions. It knows nothing
// about request JSON shapes; that belongs to the adapter package.
package vision

// Image is one image to describe: inline bytes, or a remote URL we deliberately
// do not download.
type Image struct {
	MIMEType string
	Data     []byte
	URL      string
}

// Config configures the vision endpoint and model.
type Config struct {
	BaseURL string
	APIKey  string
	Model   string
	Prompt  string
}
```

- [ ] **Step 4: Write the client**

`internal/vision/client.go`:

```go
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
```

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test ./internal/vision/ -v`
Expected: PASS. If `TestDescribeHonorsContextDeadline` fails on the `errors.Is` check, the error is being wrapped with `%v` somewhere instead of `%w`.

- [ ] **Step 6: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/vision/
git commit -m "feat(vision): add vision client with context-driven budget"
```

### Task 11: Placeholders

Two placeholders, deliberately worded differently:

```
[图片解析失败: vision model timeout]
[图片未解析: 超过单请求上限 8 张]
```

Exceeding `max_images` is not a malfunction — we chose to skip it. Saying "解析失败" there would make the model report a fault when the honest answer is "I did not look at that image." The two situations call for different replies to the user, so they get different wording. The number comes from `max_images`; do not hardcode it.

**Files:**
- Create: `internal/shim/placeholder.go`
- Test: `internal/shim/placeholder_test.go`

- [ ] **Step 1: Write the failing test**

```go
package shim

import (
	"errors"
	"strings"
	"testing"
)

func TestFailurePlaceholder(t *testing.T) {
	got := failurePlaceholder(errors.New("vision model timeout"))
	if !strings.Contains(got, "图片解析失败") {
		t.Errorf("placeholder = %q, want it to say 解析失败", got)
	}
	if !strings.Contains(got, "vision model timeout") {
		t.Errorf("placeholder = %q, want it to carry the reason", got)
	}
}

func TestFailurePlaceholderNilError(t *testing.T) {
	if got := failurePlaceholder(nil); !strings.Contains(got, "图片解析失败") {
		t.Errorf("placeholder = %q, want a usable string even with a nil error", got)
	}
}

func TestSkippedPlaceholder(t *testing.T) {
	got := skippedPlaceholder(8)
	if !strings.Contains(got, "图片未解析") {
		t.Errorf("placeholder = %q, want it to say 未解析", got)
	}
	if strings.Contains(got, "失败") {
		t.Error("a skipped image must not be reported as a failure")
	}
	if !strings.Contains(got, "8") {
		t.Errorf("placeholder = %q, want it to name the configured limit", got)
	}
}

func TestSkippedPlaceholderUsesConfiguredLimit(t *testing.T) {
	// The number must come from config, not a hardcoded 8.
	if got := skippedPlaceholder(3); !strings.Contains(got, "3") {
		t.Errorf("placeholder = %q, want it to say 3", got)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/shim/ -v`
Expected: FAIL — `undefined: failurePlaceholder`, `undefined: skippedPlaceholder`

- [ ] **Step 3: Write the implementation**

```go
// Package shim orchestrates image description: locate, describe, replace.
// It never touches HTTP.
package shim

import "fmt"

// failurePlaceholder is substituted when we tried to describe an image and could
// not. It carries the reason so the model can be honest about what it cannot see
// and the operator can tell which stage broke.
func failurePlaceholder(err error) string {
	reason := "unknown error"
	if err != nil {
		reason = err.Error()
	}
	return fmt.Sprintf("[图片解析失败: %s]", reason)
}

// skippedPlaceholder is substituted when we deliberately did not look at an
// image because the per-request vision-call limit was reached. This is NOT a
// failure, and must not be worded as one.
func skippedPlaceholder(maxImages int) string {
	return fmt.Sprintf("[图片未解析: 超过单请求上限 %d 张]", maxImages)
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/shim/ -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/shim/
git commit -m "feat(shim): add failure and skipped placeholders"
```

### Task 12: Shim orchestration

`Process` is the whole pipeline: parse → locate → describe → replace → serialize. It returns `Result{Body, Rewritten}`. **`Rewritten == false` means the caller must forward the original bytes** — that is how lossless forwarding is enforced physically rather than by discipline.

Every failure path here returns `Rewritten: false`. `Process` returns no error at all, because there is no error the caller could act on: the answer is always "forward what you already have."

This task builds `describeAll` in its simple form (cache lookup, dedup, sequential). Task 13 replaces the scheduling half with the cap and the shared budget.

**Files:**
- Create: `internal/shim/shim.go`, `internal/shim/describe.go`
- Test: `internal/shim/shim_test.go`

- [ ] **Step 1: Write the failing test**

```go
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
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/shim/ -v`
Expected: FAIL — `undefined: New`, `undefined: Options`, `undefined: Describer`, `undefined: Shim`

- [ ] **Step 3: Add the round-trip fidelity tests**

Two ways a JSON round-trip silently corrupts a request that nobody notices until a client misbehaves. Both are one-line fixes in the implementation, and both need a test that would catch a regression.

Append to `internal/shim/shim_test.go`:

```go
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
```

- [ ] **Step 4: Write the orchestration**

`internal/shim/shim.go`:

```go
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
```

- [ ] **Step 5: Write describeAll, simple sequential form**

`internal/shim/describe.go`. Task 13 replaces the scheduling half of this; the cache and dedup half stays.

```go
package shim

import (
	"context"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/vision"
)

// job is one vision call, plus every ref index that wants its result.
type job struct {
	key     string
	image   vision.Image
	indexes []int
}

// describeAll returns one description per ref, in the same order as refs.
func (s *Shim) describeAll(ctx context.Context, refs []adapter.MediaRef) []string {
	out := make([]string, len(refs))

	jobs, order := s.planJobs(refs, out)

	var todo []*job
	for _, key := range order {
		j := jobs[key]
		if description, hit := s.opts.Cache.Get(key); hit {
			for _, index := range j.indexes {
				out[index] = description
			}
			continue
		}
		todo = append(todo, j)
	}

	for _, j := range todo {
		description, err := s.opts.Describer.Describe(ctx, j.image)
		if err != nil || description == "" {
			if err == nil {
				err = errEmptyDescription
			}
			s.opts.Logger.Warn("describe image failed, using placeholder", "error", err)
			placeholder := failurePlaceholder(err)
			for _, index := range j.indexes {
				out[index] = placeholder
			}
			continue
		}
		// Only successful descriptions are cached: a transient blip must not
		// make this image permanently broken in every later turn.
		s.opts.Cache.Put(j.key, description)
		for _, index := range j.indexes {
			out[index] = description
		}
	}

	return out
}

// planJobs groups refs into one job per distinct cache key, preserving document
// order, and fills out[i] for refs that need no vision call at all.
func (s *Shim) planJobs(refs []adapter.MediaRef, out []string) (map[string]*job, []string) {
	jobs := make(map[string]*job)
	var order []string

	for i, ref := range refs {
		if ref.DecodeErr != nil {
			// Located but unusable. It still must be replaced, or the broken
			// part reaches the text-only model and the request is rejected.
			out[i] = failurePlaceholder(ref.DecodeErr)
			continue
		}

		key := cache.Key(cache.HashContent(ref.Data, ref.URL), s.opts.Model, s.opts.Prompt)
		if existing, seen := jobs[key]; seen {
			// Same image again, typically the same picture repeated through the
			// conversation history. One call serves all of them.
			existing.indexes = append(existing.indexes, i)
			continue
		}
		jobs[key] = &job{key: key, image: toImage(ref), indexes: []int{i}}
		order = append(order, key)
	}

	return jobs, order
}

// toImage converts a located ref into the vision package's own type. This
// conversion is why adapter and vision never need to know about each other.
func toImage(ref adapter.MediaRef) vision.Image {
	return vision.Image{MIMEType: ref.MIMEType, Data: ref.Data, URL: ref.URL}
}
```

Add the sentinel to `internal/shim/placeholder.go`:

```go
// errEmptyDescription marks a describer that returned success with no text.
var errEmptyDescription = fmt.Errorf("vision model returned an empty description")
```

- [ ] **Step 6: Run tests to verify they pass**

Run: `go test ./internal/shim/ -v`
Expected: PASS.

- [ ] **Step 7: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/shim/
git commit -m "feat(shim): add orchestration with cache, dedup and placeholders"
```

### Task 13: The cap and the shared budget

The behavioral core of the service. Three rules, each with a specific failure mode if you get it wrong:

1. **Cache hits do not consume `max_images`.** A cached description costs no call and no time, so there is no reason to limit it.
2. **When the uncached set exceeds the cap, keep the LAST N in document order.** A multi-turn request carries the whole history, so images run oldest-first and the one the user is asking about right now is last. Keeping the first N would give eight history images full descriptions and hand the freshly pasted screenshot a placeholder — losing exactly the image that mattered.
3. **One shared deadline for the whole phase.** Per-call timeouts stack: 8 images at concurrency 4 with 60s each is 120s of total silence before the first byte reaches the client, which trips the client's own timeout. We degrade every step and the user still sees a hung request.

Rules 1 and 2 together produce the intended behavior on turn nine: eight old images hit cache, the new one is described, one vision call total.

**Files:**
- Modify: `internal/shim/describe.go` (replace the scheduling half of `describeAll`)
- Test: `internal/shim/describe_test.go`

- [ ] **Step 1: Fix the test helper to use time.Duration**

In `internal/shim/shim_test.go`, replace the hand-written nanoseconds with a readable duration and add the import:

```go
		Timeout:     5 * time.Second,
```

Add `"time"` to that file's import block.

- [ ] **Step 2: Write the failing test**

`internal/shim/describe_test.go`:

```go
package shim

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/vision"
)

// recordingDescriber remembers which images it was asked about.
type recordingDescriber struct {
	mu   sync.Mutex
	seen []string
}

func (r *recordingDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	r.mu.Lock()
	r.seen = append(r.seen, string(img.Data))
	r.mu.Unlock()
	return "described:" + string(img.Data), nil
}

func (r *recordingDescriber) images() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.seen))
	copy(out, r.seen)
	return out
}

// blockingDescriber waits for ctx to expire. It honors ctx, which every
// Describer implementation is required to do.
type blockingDescriber struct {
	started atomic.Int64
}

func (b *blockingDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	b.started.Add(1)
	<-ctx.Done()
	return "", ctx.Err()
}

// trackingDescriber measures peak concurrency.
type trackingDescriber struct {
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (t *trackingDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	current := t.inFlight.Add(1)
	for {
		peak := t.peak.Load()
		if current <= peak || t.peak.CompareAndSwap(peak, current) {
			break
		}
	}
	time.Sleep(20 * time.Millisecond)
	t.inFlight.Add(-1)
	return "described:" + string(img.Data), nil
}

func TestCapKeepsTheLastImages(t *testing.T) {
	d := &recordingDescriber{}
	sh := newTestShim(d, func(o *Options) { o.MaxImages = 2 })

	result := sh.Process(context.Background(), adapter.OpenAI{},
		openAIBody("IMG1", "IMG2", "IMG3", "IMG4", "IMG5"))

	// The last two are the ones closest to what the user just asked about.
	seen := d.images()
	if len(seen) != 2 {
		t.Fatalf("describer saw %v, want exactly 2 calls", seen)
	}
	wantSeen := map[string]bool{"IMG4": true, "IMG5": true}
	for _, image := range seen {
		if !wantSeen[image] {
			t.Errorf("describer saw %q; the cap must keep the LAST images, not the first", image)
		}
	}

	texts := extractTexts(t, result.Body)
	// texts[0] is the original "look" text; images follow in document order.
	if len(texts) != 6 {
		t.Fatalf("texts = %v, want 6 entries", texts)
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(texts[i], "图片未解析") {
			t.Errorf("texts[%d] = %q, want a skipped placeholder", i, texts[i])
		}
		if strings.Contains(texts[i], "失败") {
			t.Errorf("texts[%d] = %q: a skipped image must not be reported as a failure", i, texts[i])
		}
	}
	if texts[4] != "described:IMG4" {
		t.Errorf("texts[4] = %q, want described:IMG4", texts[4])
	}
	if texts[5] != "described:IMG5" {
		t.Errorf("texts[5] = %q, want described:IMG5", texts[5])
	}
}

func TestCacheHitsDoNotConsumeBudget(t *testing.T) {
	// The turn-nine scenario from the design doc: eight images already described
	// in earlier turns, plus one the user just pasted, with max_images = 8.
	c := cache.New(64)
	history := []string{"H1", "H2", "H3", "H4", "H5", "H6", "H7", "H8"}

	warm := &recordingDescriber{}
	shWarm := newTestShim(warm, func(o *Options) {
		o.Cache = c
		o.MaxImages = 8
	})
	shWarm.Process(context.Background(), adapter.OpenAI{}, openAIBody(history...))
	if got := len(warm.images()); got != 8 {
		t.Fatalf("warm-up made %d calls, want 8", got)
	}

	fresh := &recordingDescriber{}
	shNext := newTestShim(fresh, func(o *Options) {
		o.Cache = c
		o.MaxImages = 8
	})
	result := shNext.Process(context.Background(), adapter.OpenAI{},
		openAIBody(append(append([]string{}, history...), "NEW")...))

	seen := fresh.images()
	if len(seen) != 1 || seen[0] != "NEW" {
		t.Fatalf("describer saw %v, want exactly [NEW]: cache hits must not consume the cap", seen)
	}

	texts := extractTexts(t, result.Body)
	last := texts[len(texts)-1]
	if last != "described:NEW" {
		t.Errorf("last text = %q, want the new image described", last)
	}
	for i, text := range texts {
		if strings.Contains(text, "未解析") {
			t.Errorf("texts[%d] = %q: nothing should have been skipped here", i, text)
		}
	}
}

func TestSharedBudgetDoesNotStack(t *testing.T) {
	d := &blockingDescriber{}
	sh := newTestShim(d, func(o *Options) {
		o.MaxImages = 6
		o.Concurrency = 2
		o.Timeout = 150 * time.Millisecond
	})

	start := time.Now()
	result := sh.Process(context.Background(), adapter.OpenAI{},
		openAIBody("A", "B", "C", "D", "E", "F"))
	elapsed := time.Since(start)

	// Six images at concurrency two would be three batches. With a per-call
	// timeout that is ~450ms; with one shared deadline it is ~150ms.
	if elapsed > 400*time.Millisecond {
		t.Errorf("took %v; the budget must cover the whole phase, not each call", elapsed)
	}
	if !result.Rewritten {
		t.Fatal("the body must still be rewritten with placeholders")
	}
	texts := extractTexts(t, result.Body)
	for i := 1; i < len(texts); i++ {
		if !strings.Contains(texts[i], "图片解析失败") {
			t.Errorf("texts[%d] = %q, want a failure placeholder after the budget expired", i, texts[i])
		}
	}
}

func TestConcurrencyIsCapped(t *testing.T) {
	d := &trackingDescriber{}
	sh := newTestShim(d, func(o *Options) {
		o.MaxImages = 8
		o.Concurrency = 2
	})

	sh.Process(context.Background(), adapter.OpenAI{},
		openAIBody("A", "B", "C", "D", "E", "F"))

	if peak := d.peak.Load(); peak > 2 {
		t.Errorf("peak in-flight = %d, want at most 2", peak)
	}
}

func TestBudgetDoesNotApplyWhenEverythingIsCached(t *testing.T) {
	// No vision calls means the phase should not wait on a deadline at all.
	c := cache.New(64)
	warm := &recordingDescriber{}
	shWarm := newTestShim(warm, func(o *Options) { o.Cache = c })
	shWarm.Process(context.Background(), adapter.OpenAI{}, openAIBody("X"))

	blocked := &blockingDescriber{}
	sh := newTestShim(blocked, func(o *Options) {
		o.Cache = c
		o.Timeout = 2 * time.Second
	})

	start := time.Now()
	sh.Process(context.Background(), adapter.OpenAI{}, openAIBody("X"))
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("took %v; an all-cached request must not wait on the vision budget", elapsed)
	}
	if blocked.started.Load() != 0 {
		t.Error("no describer call should have been made")
	}
}
```

Add `"sync"` to the import block in this file.

- [ ] **Step 3: Run test to verify it fails**

Run: `go test ./internal/shim/ -run 'TestCap|TestCache|TestShared|TestConcurrency|TestBudget' -v`
Expected: FAIL — `TestCapKeepsTheLastImages` sees IMG1/IMG2 instead of IMG4/IMG5, and `TestSharedBudgetDoesNotStack` never returns placeholders because the sequential version has no deadline.

- [ ] **Step 4: Replace the scheduling half of describeAll**

In `internal/shim/describe.go`, replace `describeAll` with this. `planJobs` and `toImage` stay as they are.

```go
// describeAll returns one description per ref, in the same order as refs.
//
// Three rules from the design doc are enforced here:
//   - cache hits do not consume the max_images budget
//   - when the uncached set exceeds the budget, the LAST N survive
//   - one deadline covers the whole phase, shared by every concurrent call
func (s *Shim) describeAll(ctx context.Context, refs []adapter.MediaRef) []string {
	out := make([]string, len(refs))
	jobs, order := s.planJobs(refs, out)

	var todo []*job
	for _, key := range order {
		j := jobs[key]
		if description, hit := s.opts.Cache.Get(key); hit {
			for _, index := range j.indexes {
				out[index] = description
			}
			continue
		}
		todo = append(todo, j)
	}

	// Apply the cap to the UNCACHED set only, keeping the last N. Later in
	// document order means closer to what the user is asking about now.
	if len(todo) > s.opts.MaxImages {
		skipped := todo[:len(todo)-s.opts.MaxImages]
		placeholder := skippedPlaceholder(s.opts.MaxImages)
		for _, j := range skipped {
			for _, index := range j.indexes {
				out[index] = placeholder
			}
		}
		s.opts.Logger.Info("skipped images over the per-request limit",
			"skipped", len(skipped), "limit", s.opts.MaxImages)
		todo = todo[len(todo)-s.opts.MaxImages:]
	}

	if len(todo) == 0 {
		// Everything was cached or skipped. Do not create a deadline we would
		// then have nothing to spend it on.
		return out
	}

	s.runJobs(ctx, todo, out)
	return out
}

// runJobs executes the vision calls under one shared deadline and a concurrency
// cap, writing each result (or placeholder) into out.
func (s *Shim) runJobs(ctx context.Context, todo []*job, out []string) {
	// ONE deadline for the whole phase. Per-call timeouts would stack across
	// batches and make us the reason the client times out.
	phaseCtx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()

	slots := make(chan struct{}, s.opts.Concurrency)
	var wg sync.WaitGroup

	for _, j := range todo {
		wg.Add(1)
		go func(j *job) {
			defer wg.Done()

			// Acquiring a slot is itself cancellable, so queued jobs stop
			// waiting the moment the budget is gone.
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-phaseCtx.Done():
				fill(out, j.indexes, failurePlaceholder(phaseCtx.Err()))
				return
			}

			description, err := s.opts.Describer.Describe(phaseCtx, j.image)
			switch {
			case err != nil:
				s.opts.Logger.Warn("describe image failed, using placeholder", "error", err)
				fill(out, j.indexes, failurePlaceholder(err))
			case strings.TrimSpace(description) == "":
				s.opts.Logger.Warn("vision model returned an empty description, using placeholder")
				fill(out, j.indexes, failurePlaceholder(errEmptyDescription))
			default:
				// Only successes are cached. A transient blip must not make this
				// image permanently broken in every later turn.
				s.opts.Cache.Put(j.key, description)
				fill(out, j.indexes, description)
			}
		}(j)
	}

	wg.Wait()
}

// fill writes value at every index. Each job owns a disjoint set of indexes, so
// concurrent writes into out never overlap.
func fill(out []string, indexes []int, value string) {
	for _, index := range indexes {
		out[index] = value
	}
}
```

Update the import block in `internal/shim/describe.go` to:

```go
import (
	"context"
	"strings"
	"sync"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/vision"
)
```

- [ ] **Step 5: Run the package with the race detector**

Run: `go test ./internal/shim/ -race -v`
Expected: PASS, no races. Concurrent writes into `out` are safe because each job owns a disjoint index set, and `-race` is what proves it.

- [ ] **Step 6: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/shim/
git commit -m "feat(shim): cap vision calls and share one phase budget"
```

### Task 14: Upstream forwarder

Five things this must get right, four of which are invisible until a real client hits them:

- **No timeout.** Answers stream for minutes. The `http.Client` gets no `Timeout`, and there is no `WriteTimeout` anywhere.
- **`Content-Length` matches the body actually sent.** After a rewrite the length changed. Set `req.ContentLength` and let `net/http` emit the header; never copy the client's old value across.
- **Hop-by-hop headers are dropped**, both directions. Relaying `Connection` or `Transfer-Encoding` corrupts the connection.
- **Compression stays off in our transport.** With `DisableCompression: true`, Go never injects its own `Accept-Encoding`, so whatever the client asked for is what upstream sees and the response body passes through untouched.
- **Flush after every write.** Without it, SSE frames pile up in a buffer and the user watches a spinner, then gets the whole answer at once.

**Files:**
- Create: `internal/proxy/forward.go`
- Test: `internal/proxy/forward_test.go`

- [ ] **Step 1: Write the failing test**

```go
package proxy

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestForwardRelaysMethodPathQueryAndHeaders(t *testing.T) {
	var gotMethod, gotPath, gotQuery, gotCustom, gotConnection string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotQuery = r.URL.RawQuery
		gotCustom = r.Header.Get("X-Client-Ext")
		gotConnection = r.Header.Get("Connection")
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pong"))
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "", discardLogger())

	req := httptest.NewRequest(http.MethodPost, "/v1/models?limit=5", strings.NewReader("ping"))
	req.Header.Set("X-Client-Ext", "keep-me")
	req.Header.Set("Connection", "keep-alive")
	rec := httptest.NewRecorder()

	fwd.Forward(rec, req, strings.NewReader("ping"), 4)

	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/v1/models" {
		t.Errorf("path = %q, want /v1/models", gotPath)
	}
	if gotQuery != "limit=5" {
		t.Errorf("query = %q, want limit=5", gotQuery)
	}
	if gotCustom != "keep-me" {
		t.Errorf("X-Client-Ext = %q, want keep-me", gotCustom)
	}
	if gotConnection != "" {
		t.Error("hop-by-hop headers must not be forwarded")
	}
	if rec.Header().Get("X-Upstream") != "yes" {
		t.Error("response headers must be relayed")
	}
	if rec.Body.String() != "pong" {
		t.Errorf("body = %q, want pong", rec.Body.String())
	}
}

func TestForwardSetsContentLengthFromTheBodySent(t *testing.T) {
	var gotContentLength int64
	var gotBody string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentLength = r.ContentLength
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "", discardLogger())

	// Simulates a rewrite: the incoming request declared a short body, the body
	// we actually send is longer. Copying the old length would truncate it.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("short"))
	req.Header.Set("Content-Length", "5")
	rewritten := "a much longer rewritten body"
	fwd.Forward(httptest.NewRecorder(), req, strings.NewReader(rewritten), int64(len(rewritten)))

	if gotContentLength != int64(len(rewritten)) {
		t.Errorf("upstream saw Content-Length %d, want %d", gotContentLength, len(rewritten))
	}
	if gotBody != rewritten {
		t.Errorf("upstream body = %q, want %q", gotBody, rewritten)
	}
}

func TestForwardReplacesCredentialWhenConfigured(t *testing.T) {
	var gotAuth, gotAPIKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-Api-Key")
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "upstream-secret", discardLogger())

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("X-Api-Key", "client-key")
	fwd.Forward(httptest.NewRecorder(), req, nil, 0)

	if gotAuth != "Bearer upstream-secret" {
		t.Errorf("Authorization = %q, want the upstream credential", gotAuth)
	}
	if gotAPIKey != "upstream-secret" {
		t.Errorf("X-Api-Key = %q, want the upstream credential", gotAPIKey)
	}
}

func TestForwardRelaysClientCredentialWhenUpstreamKeyIsEmpty(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "", discardLogger())

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer client-key")
	fwd.Forward(httptest.NewRecorder(), req, nil, 0)

	if gotAuth != "Bearer client-key" {
		t.Errorf("Authorization = %q, want the client credential relayed", gotAuth)
	}
}

func TestForwardPassesUpstreamErrorThrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "", discardLogger())
	rec := httptest.NewRecorder()
	fwd.Forward(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), nil, 0)

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 relayed verbatim", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "rate limited") {
		t.Errorf("body = %q, want the upstream error relayed", rec.Body.String())
	}
}

func TestForwardUnreachableUpstreamReturns502(t *testing.T) {
	// Nothing is listening here. There is no upstream status to relay, so the
	// honest answer is 502.
	fwd := NewForwarder("http://127.0.0.1:1", "", discardLogger())
	rec := httptest.NewRecorder()
	fwd.Forward(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), nil, 0)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

func TestForwardStreamsSSEWithoutBuffering(t *testing.T) {
	release := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("test upstream cannot flush")
			return
		}
		_, _ = w.Write([]byte("data: first\n\n"))
		flusher.Flush()

		<-release // hold the second frame back
		_, _ = w.Write([]byte("data: second\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "", discardLogger())
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fwd.Forward(w, r, nil, 0)
	}))
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	firstFrame := make(chan string, 1)
	go func() {
		line, errRead := reader.ReadString('\n')
		if errRead != nil {
			firstFrame <- "read error: " + errRead.Error()
			return
		}
		firstFrame <- line
	}()

	// The first frame must arrive while the second is still unsent. If the
	// forwarder buffered, this times out.
	select {
	case line := <-firstFrame:
		if !strings.Contains(line, "first") {
			t.Errorf("first line = %q, want the first frame", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first SSE frame never arrived: the response is being buffered")
	}

	close(release)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	if !strings.Contains(string(rest), "second") {
		t.Errorf("rest = %q, want the second frame", rest)
	}
}

func TestForwardHasNoClientTimeout(t *testing.T) {
	// A long answer must not be cut off. 700ms stands in for minutes.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(700 * time.Millisecond)
		_, _ = w.Write([]byte("finally"))
	}))
	defer upstream.Close()

	fwd := NewForwarder(upstream.URL, "", discardLogger())
	rec := httptest.NewRecorder()
	fwd.Forward(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(context.Background()), nil, 0)

	if rec.Body.String() != "finally" {
		t.Errorf("body = %q, want finally", rec.Body.String())
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/proxy/ -v`
Expected: FAIL — `undefined: NewForwarder`

- [ ] **Step 3: Write the implementation**

`internal/proxy/forward.go`:

```go
// Package proxy serves HTTP, authenticates clients and forwards upstream. It
// never parses media itself.
package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// hopByHopHeaders are connection-scoped and must not be relayed in either
// direction. Passing Connection or Transfer-Encoding through corrupts framing.
var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// Forwarder relays requests to the upstream backend.
type Forwarder struct {
	baseURL string
	apiKey  string
	client  *http.Client
	logger  *slog.Logger
}

// NewForwarder builds a Forwarder.
//
// The http.Client has NO Timeout, deliberately: a reply may stream for minutes
// and any deadline here would truncate it. DisableCompression keeps Go from
// injecting its own Accept-Encoding, so the client's own negotiation reaches
// upstream and the body passes through byte for byte.
func NewForwarder(baseURL, apiKey string, logger *slog.Logger) *Forwarder {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true

	return &Forwarder{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client:  &http.Client{Transport: transport},
		logger:  logger,
	}
}

// Forward relays r upstream and streams the reply back.
//
// body is what to send: the original bytes on a pass-through, or the rewritten
// bytes after a rewrite. contentLength must match body; pass -1 when unknown so
// the request is chunked. A nil body forwards no body at all.
func (f *Forwarder) Forward(w http.ResponseWriter, r *http.Request, body io.Reader, contentLength int64) {
	target := f.baseURL + r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		f.logger.Error("build upstream request failed", "error", err)
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}

	copyHeaders(req.Header, r.Header)
	f.applyCredential(req)

	// Set the length from the body we are ACTUALLY sending. After a rewrite the
	// client's original Content-Length is wrong, and copying it truncates.
	if body == nil {
		req.ContentLength = 0
	} else {
		req.ContentLength = contentLength
	}

	resp, err := f.client.Do(req)
	if err != nil {
		// There is no upstream status to relay, so 502 is the honest answer.
		f.logger.Error("upstream request failed", "error", err, "path", r.URL.Path)
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			f.logger.Debug("close upstream body failed", "error", errClose)
		}
	}()

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	f.stream(w, resp.Body)
}

// applyCredential swaps in the upstream credential when one is configured,
// otherwise the client's own credential is relayed untouched.
func (f *Forwarder) applyCredential(req *http.Request) {
	if f.apiKey == "" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	// Claude-format clients authenticate with x-api-key. Only replace it when
	// the client actually sent one, so we do not invent a header.
	if req.Header.Get("X-Api-Key") != "" {
		req.Header.Set("X-Api-Key", f.apiKey)
	}
}

// copyHeaders copies src into dst, dropping hop-by-hop headers and
// Content-Length. net/http emits Content-Length from ContentLength, and the
// incoming value may no longer describe the body.
func copyHeaders(dst, src http.Header) {
	for name, values := range src {
		if http.CanonicalHeaderKey(name) == "Content-Length" {
			continue
		}
		if isHopByHop(name) {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func isHopByHop(name string) bool {
	canonical := http.CanonicalHeaderKey(name)
	for _, header := range hopByHopHeaders {
		if canonical == header {
			return true
		}
	}
	return false
}

// stream copies the reply, flushing after every chunk. Without the flush, SSE
// frames sit in a buffer and the user stares at a spinner until the end.
func (f *Forwarder) stream(w http.ResponseWriter, src io.Reader) {
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)

	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, errWrite := w.Write(buf[:n]); errWrite != nil {
				f.logger.Debug("client went away mid-stream", "error", errWrite)
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			if err != io.EOF {
				f.logger.Debug("read upstream body failed", "error", err)
			}
			return
		}
	}
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/proxy/ -v`
Expected: PASS. `TestForwardStreamsSSEWithoutBuffering` timing out means the flush is missing or a buffering writer wraps the response.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/proxy/
git commit -m "feat(proxy): add upstream forwarder with SSE flushing"
```

### Task 15: Proxy server

Auth, routing, bounded reads, and the decision of whether to rewrite at all.

- **Auth covers every route, including pass-through.** Skip it on `/v1/models` and that endpoint becomes an unauthenticated way to enumerate the upstream's models.
- **Compare keys in constant time.** `crypto/subtle`. A plain `==` leaks key material through timing.
- **Bounded read.** Read at most `MaxBodyBytes`. Over the limit, stop buffering and stream the request through untouched — base64 images are large and an unbounded read is an OOM vector on a LAN-exposed port.
- **Parse only `model` first.** Most conversations carry no images, so this short-circuits before the full decode.

Order is fixed: auth → bounded read → model check → adapter lookup → shim. Anything that misses forwards the **original bytes**.

**Files:**
- Create: `internal/proxy/server.go`
- Test: `internal/proxy/server_test.go`

- [ ] **Step 1: Write the failing test**

```go
package proxy

import (
	"bytes"
	"context"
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

```

This file's import block needs `"strconv"` alongside the others. `discardLogger` comes from `forward_test.go` in the same package — do not redeclare it.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/proxy/ -run 'TestAuth|TestNoImages|TestRewrite|TestOversize' -v`
Expected: FAIL — `undefined: NewServer`

- [ ] **Step 3: Write the implementation**

`internal/proxy/server.go`:

```go
package proxy

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/config"
	"github.com/guyue625/visionshim/internal/shim"
)

// Server routes, authenticates and forwards.
type Server struct {
	cfg       *config.Config
	shim      *shim.Shim
	forwarder *Forwarder
	logger    *slog.Logger
}

// NewServer builds a Server.
func NewServer(cfg *config.Config, sh *shim.Shim, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:       cfg,
		shim:      sh,
		forwarder: NewForwarder(cfg.Upstream.BaseURL, cfg.Upstream.APIKey, logger),
		logger:    logger,
	}
}

// Handler returns the root handler. Auth wraps EVERY route, pass-through
// included: otherwise /v1/models becomes an unauthenticated way to enumerate
// the upstream's models.
func (s *Server) Handler() http.Handler {
	return s.withAuth(http.HandlerFunc(s.route))
}

// withAuth rejects requests without a valid client credential. A 401 here is the
// only rejection this service is allowed to produce.
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.AuthRequired() {
			next.ServeHTTP(w, r)
			return
		}
		if !s.validCredential(r) {
			s.logger.Warn("rejected unauthenticated request",
				"path", r.URL.Path, "remote", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// validCredential checks the Authorization bearer token and the x-api-key
// header, comparing in constant time so timing does not leak key material.
func (s *Server) validCredential(r *http.Request) bool {
	presented := []string{
		bearerToken(r.Header.Get("Authorization")),
		strings.TrimSpace(r.Header.Get("X-Api-Key")),
	}
	for _, candidate := range presented {
		if candidate == "" {
			continue
		}
		for _, known := range s.cfg.APIKeys {
			if subtle.ConstantTimeCompare([]byte(candidate), []byte(known)) == 1 {
				return true
			}
		}
	}
	return false
}

// bearerToken extracts the token from an Authorization header. The scheme is
// case-insensitive per RFC 7235.
func bearerToken(header string) string {
	fields := strings.Fields(header)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return ""
	}
	return fields[1]
}

// route dispatches to the rewrite path or straight to pass-through.
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	// Adapter selection is by PATH, never by model name: the endpoint the client
	// posted to declares which format it is speaking.
	ad, ok := adapter.ForPath(r.URL.Path)
	if !ok || r.Method != http.MethodPost {
		s.forwarder.Forward(w, r, r.Body, r.ContentLength)
		return
	}
	s.handleRewritable(w, r, ad)
}

// handleRewritable buffers a bounded body, decides whether a rewrite applies,
// and forwards. Every early return forwards the ORIGINAL bytes.
func (s *Server) handleRewritable(w http.ResponseWriter, r *http.Request, ad adapter.Adapter) {
	raw, oversize, err := readBounded(r.Body, s.cfg.MaxBodyBytes)
	if err != nil {
		s.logger.Warn("read request body failed", "error", err, "path", r.URL.Path)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if oversize {
		// Too large to buffer safely. Stream it through untouched rather than
		// holding it all in memory: an unbounded read is an OOM vector.
		s.logger.Info("body over max_body_bytes, forwarding without rewrite",
			"limit", s.cfg.MaxBodyBytes, "path", r.URL.Path)
		s.forwarder.Forward(w, r, io.MultiReader(bytes.NewReader(raw), r.Body), -1)
		return
	}

	// Parse only `model` first. Most conversations carry no images, so this
	// short-circuits before the full decode.
	model, ok := peekModel(raw)
	if !ok || !s.cfg.IsTextOnly(model) {
		s.forwarder.Forward(w, r, bytes.NewReader(raw), int64(len(raw)))
		return
	}

	result := s.shim.Process(r.Context(), ad, raw)
	if !result.Rewritten {
		// Nothing changed, so send the bytes we received. Not a re-serialized
		// copy: that is how lossless forwarding is guaranteed physically.
		s.forwarder.Forward(w, r, bytes.NewReader(raw), int64(len(raw)))
		return
	}

	s.forwarder.Forward(w, r, bytes.NewReader(result.Body), int64(len(result.Body)))
}

// readBounded reads at most limit bytes. oversize reports that more remained, in
// which case the returned bytes plus the unread remainder are the full body.
func readBounded(body io.Reader, limit int64) (raw []byte, oversize bool, err error) {
	// Read one extra byte so hitting the limit exactly is distinguishable from
	// exceeding it.
	buffered, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(buffered)) > limit {
		return buffered, true, nil
	}
	return buffered, false, nil
}

// peekModel extracts the model field without decoding the whole body.
func peekModel(raw []byte) (string, bool) {
	var envelope struct {
		Model *string `json:"model"`
	}
	// A pointer distinguishes an absent field from an empty string, and a
	// non-string model makes Unmarshal fail, which is also "do not rewrite".
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return "", false
	}
	if envelope.Model == nil || *envelope.Model == "" {
		return "", false
	}
	return *envelope.Model, true
}
```

- [ ] **Step 4: Run the package with the race detector**

Run: `go test ./internal/proxy/ -race -v`
Expected: PASS, including the Task 14 tests.

- [ ] **Step 5: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/proxy/
git commit -m "feat(proxy): add server with auth, routing and bounded body reads"
```

### Task 16: main.go

Wiring plus graceful shutdown. The server timeouts are the part to get right:

- `ReadHeaderTimeout` — set it. Cheap protection against slow-header attacks.
- `WriteTimeout` — **never**. It cuts off long answers mid-stream.
- `ReadTimeout` — **never**. A large image upload on a slow link is legitimate.

`log.Fatal` is allowed here and nowhere else, per `AGENTS.md`.

**Files:**
- Create: `main.go`

- [ ] **Step 1: Write main.go**

```go
// Command visionshim is a reverse proxy that lets text-only models answer
// questions about images.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/config"
	"github.com/guyue625/visionshim/internal/proxy"
	"github.com/guyue625/visionshim/internal/shim"
	"github.com/guyue625/visionshim/internal/vision"
)

const (
	// readHeaderTimeout bounds how long a client may take to send headers. It is
	// the ONLY server timeout we set: WriteTimeout would truncate long answers
	// and ReadTimeout would break large image uploads on slow links.
	readHeaderTimeout = 15 * time.Second
	// shutdownGrace is how long in-flight requests get to finish.
	shutdownGrace = 30 * time.Second
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		// Startup validation is allowed to refuse to boot; the request path is
		// not. See the Invariants section in AGENTS.md.
		log.Fatalf("load config: %v", err)
	}

	logger := newLogger(cfg.LogLevel)
	for _, warning := range cfg.Warnings() {
		logger.Warn(warning)
	}

	visionClient := vision.NewClient(vision.Config{
		BaseURL: cfg.Vision.BaseURL,
		APIKey:  cfg.Vision.APIKey,
		Model:   cfg.Vision.Model,
		Prompt:  cfg.Vision.Prompt,
	})

	sh := shim.New(shim.Options{
		Describer:   visionClient,
		Cache:       cache.New(cfg.Cache.MaxEntries),
		Model:       cfg.Vision.Model,
		Prompt:      cfg.Vision.Prompt,
		MaxImages:   cfg.Vision.MaxImages,
		Concurrency: cfg.Vision.Concurrency,
		Timeout:     cfg.Vision.Timeout,
		Logger:      logger,
	})

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           proxy.NewServer(cfg, sh, logger).Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
	}

	if errRun := run(server, logger); errRun != nil {
		log.Fatalf("server: %v", errRun)
	}
}

// run serves until SIGINT or SIGTERM, then drains in-flight requests.
func run(server *http.Server, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		logger.Info("shutting down", "grace", shutdownGrace)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return err
	}
	return <-errs
}

// newLogger builds a text logger at the configured level.
func newLogger(level string) *slog.Logger {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slogLevel}))
}
```

- [ ] **Step 2: Build**

Run: `gofmt -w . && go vet ./... && go build -o visionshim .`
Expected: builds clean.

- [ ] **Step 3: Verify the open-proxy gate on the real binary**

This is the one invariant a unit test cannot fully prove, because it is about what the process does at startup.

```bash
printf 'listen: "0.0.0.0:8318"\nupstream: { base_url: "http://127.0.0.1:8317" }\nvision: { model: "m", prompt: "p" }\ntext_only_models: ["deepseek-chat"]\n' > /tmp/open-proxy.yaml
./visionshim --config /tmp/open-proxy.yaml; echo "exit=$?"
```

Expected: exits non-zero with a message naming `api_keys` and suggesting either setting keys or binding `127.0.0.1`. It must NOT start listening.

- [ ] **Step 4: Verify it starts with a loopback bind**

```bash
printf 'listen: "127.0.0.1:8318"\nupstream: { base_url: "http://127.0.0.1:8317" }\nvision: { model: "m", prompt: "p" }\ntext_only_models: ["deepseek-chat"]\n' > /tmp/loopback.yaml
./visionshim --config /tmp/loopback.yaml
```

Expected: logs `listening addr=127.0.0.1:8318`, plus warnings that auth is disabled and vision has no credential. Ctrl-C logs `shutting down` and exits 0. Clean up: `rm -f /tmp/open-proxy.yaml /tmp/loopback.yaml`

- [ ] **Step 5: Commit**

```bash
git add main.go
git commit -m "feat: wire up server with graceful shutdown"
```

### Task 17: End-to-end test with the real vision client

Everything so far tested the shim against a fake `Describer`. This wires the **real** `vision.Client` against an `httptest` vision endpoint, so the one seam no other test covers is exercised: `MediaRef` → `vision.Image` → HTTP payload → parsed description → text part.

Still no real network: both the vision endpoint and the upstream are local test servers.

**Files:**
- Create: `internal/proxy/e2e_test.go`

- [ ] **Step 1: Write the test**

```go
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
		Describer:   vision.NewClient(vision.Config{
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
```

- [ ] **Step 2: Run the test**

Run: `go test ./internal/proxy/ -run TestE2E -race -v`
Expected: PASS.

- [ ] **Step 3: Commit**

```bash
gofmt -w . && go vet ./...
git add internal/proxy/
git commit -m "test(proxy): add end-to-end coverage with the real vision client"
```

### Task 18: Reconcile the spec and README with the code

The spec's `Describer` takes an `adapter.MediaRef`, which would force `vision` to import `adapter` and break the mutual-unawareness rule stated two sections earlier in the same document. The code resolves it; the spec should say so rather than leaving a future reader to rediscover the conflict.

**Files:**
- Modify: `docs/superpowers/specs/2026-08-27-visionshim-design.md`
- Modify: `README.md`

- [ ] **Step 1: Fix the interface block in the spec**

In the `## 核心接口` section, replace the `MediaRef` and `Describer` definitions with:

```go
// MediaRef 指向请求体中的一个媒体部件。
type MediaRef struct {
    Kind     MediaKind
    MIMEType string
    Data     []byte // base64 解码后的原始字节
    URL      string // 远程 URL 形态时使用
    // DecodeErr 在部件定位成功但载荷无法解码时设置。ref 仍然返回，
    // 以便上层替换成占位文字 —— 丢掉它会让损坏的图片部件流到
    // 纯文本模型，请求直接被拒，正是本服务要避免的结果。
    DecodeErr error
    // container 指向原 JSON 节点，替换时原地改写
    container map[string]any
}

// Describer 把一张图片转成文字描述。
//
// 参数是 vision 包自己的 Image 类型，不是 adapter.MediaRef —— 后者会让
// vision 反过来 import adapter，破坏「adapter 与 vision 互不相识」。
// 转换由 shim 完成，它是唯一同时认识两者的包。
//
// 实现必须尊重 ctx：共享视觉预算依赖这一点。
type Describer interface {
    Describe(ctx context.Context, img vision.Image) (string, error)
}
```

- [ ] **Step 2: Note where Describer lives**

Immediately after that code block, add:

```markdown
`Describer` 定义在 `shim` 包（消费方接口），`vision.Client` 结构上满足它。
`vision.Image` 只有 `MIMEType` / `Data` / `URL` 三个字段。
```

- [ ] **Step 3: Update the README status section**

把 `## 状态` 一节替换成下面这段（外层用四个反引号，因为内容里含 ```bash 块）：

````markdown
## 状态

已实现。见 [设计文档](docs/superpowers/specs/2026-08-27-visionshim-design.md)。

## 快速开始

```bash
cp config.yaml.example config.yaml
# 编辑 config.yaml：upstream.base_url 指向你的后端，配好 api_keys
export VISIONSHIM_API_KEY=your-client-key
export UPSTREAM_API_KEY=your-upstream-key

go build -o visionshim .
./visionshim --config config.yaml
```

把客户端的 base URL 指向 `http://<host>:8318` 即可。

**注意**：`api_keys` 留空时服务只允许绑定回环地址。默认 `listen` 是
`0.0.0.0:8318`，无凭据配置会直接拒绝启动 —— 否则局域网内任何设备都能
通过它使用你的上游账号。
````

- [ ] **Step 4: Commit**

```bash
git add README.md docs/superpowers/specs/
git commit -m "docs: reconcile spec interfaces with the implementation"
```

### Task 19: 最终验证

前面每个任务都验证过自己那一块。这一步验证整体，重点是几条测试跑通也可能被破坏的东西。

**Files:** 无新增文件

- [ ] **Step 1: 格式、vet、构建**

```bash
gofmt -l .          # 必须无输出
go vet ./...
go build -o visionshim .
```

预期：三条都干净。`gofmt -l` 有输出说明有文件没格式化。

- [ ] **Step 2: 全量测试 + 竞态检测**

```bash
go test ./... -race
```

预期：全部 PASS，无竞态报告。`-race` 不是可选项——`shim` 里多个 goroutine 并发写同一个 `out` 切片，靠的是「每个 job 持有互不重叠的下标集合」这个前提，只有竞态检测器能证明它成立。

- [ ] **Step 3: 重复跑，排查状态泄漏**

```bash
go test ./... -count=3
```

预期：三轮都 PASS。有测试第二轮才失败，说明它依赖了包级状态或者上一轮留下的缓存。

- [ ] **Step 4: 验证依赖方向**

单向依赖是架构约束，读代码容易看漏，用 `go list` 直接问编译器：

```bash
go list -deps ./internal/shim | grep visionshim
go list -deps ./internal/vision | grep visionshim
go list -deps ./internal/adapter | grep visionshim
```

预期：
- `shim` 依赖 `adapter`、`cache`、`vision`，**不含** `proxy`（shim 不碰 HTTP）
- `vision` **不含** `adapter`（两者互不相识）
- `adapter` **不含** `vision`、不含 `net/http` 相关的本项目包

任何一条不符合就是架构被破坏了，不是风格问题。

- [ ] **Step 5: 逐条核对不变量**

对着 `AGENTS.md` 的 Invariants 一条条看代码，不是看测试：

- **无损转发** — `handleRewritable` 的每个提前返回都转发 `raw`，没有任何一条走重新序列化的 body
- **绝不成为失败原因** — 我们自己产生的状态码只有 401（鉴权）、400（读 body 失败）、502（上游连不上）。没有一处因为图片处理失败而返回 5xx
- **上游无超时** — `NewForwarder` 里的 `http.Client` 没有 `Timeout` 字段；`main.go` 只设了 `ReadHeaderTimeout`
- **视觉预算共享** — `runJobs` 里只有一个 `context.WithTimeout`，在循环外面
- **鉴权覆盖所有路由** — `Handler()` 用 `withAuth` 包住整个 mux，不是逐路由挂
- **失败不进缓存** — `Cache.Put` 只出现在 `runJobs` 的 `default` 分支里
- **max_images 限制调用数** — 上限施加在过滤掉缓存命中之后的 `todo` 上，取的是 `todo[len(todo)-MaxImages:]`
- **拒绝开放代理** — 已在 Task 16 Step 3 对真实二进制验证过

- [ ] **Step 6: 清理并提交**

```bash
rm -f visionshim visionshim.exe
git status            # 必须是干净的
```

预期：工作区干净。二进制被 `.gitignore` 忽略，但删掉更省事。

---

## 值得保持严格的测试

这些测试各自锁住一个「按直觉实现就会做反」的决定。改动相关代码时如果它们红了，先怀疑改动而不是测试。

| 测试 | 锁住的东西 | 做反了会怎样 |
|---|---|---|
| `TestCapKeepsTheLastImages` | 超限保留靠后的图 | 用户刚贴的截图拿到占位，八张历史图拿到完整描述 |
| `TestCacheHitsDoNotConsumeBudget` | 缓存命中不占名额 | 多轮对话到第九轮就开始跳过新图 |
| `TestSharedBudgetDoesNotStack` | 预算覆盖整个阶段 | 8 张图静默 120s，客户端先超时 |
| `TestProcessFailedDescriptionIsNotCached` | 失败不进缓存 | 一次网络抖动让这张图永久显示解析失败 |
| `TestProcessCacheKeyIncludesModelAndPrompt` | key 含 model 和 prompt | 改完 prompt 旧描述继续命中，以为配置没生效 |
| `TestNoImagesPassesThroughByteIdentical` | 无图请求字节级穿透 | 未建模的字段在 JSON 往返中消失 |
| `TestProcessPreservesLargeNumbersExactly` | 数字字面量精度 | 客户端的 int64 seed 被 float64 改写 |
| `TestProcessDoesNotEscapeHTMLInUntouchedFields` | 不转义 HTML | 用户消息里的 `<` 变成 `<` |
| `TestAuthCoversPassThroughRoutes` | 鉴权覆盖透传路由 | `/v1/models` 成为未授权的信息泄露点 |
| `TestValidateRejectsOpenProxy` | 无 key 拒绝非回环启动 | 默认配置就是暴露上游账号池的开放代理 |
| `TestForwardStreamsSSEWithoutBuffering` | 流式不缓冲 | 用户干等一段时间，然后整段答案一次蹦出 |
| `TestRewriteReplacesImageAndFixesContentLength` | 改写后重算长度 | 上游截断请求或挂起 |

## 明确不做的

实现时不要顺手加上这些。都是设计阶段判断过的，不是遗漏：

- **视觉失败重试 / 退避** —— 占位文字就是预期行为。重试会把延迟推向共享预算上限，让首字节更晚，损失大于收益
- **模型路由、负载均衡、账号池** —— CLIProxyAPI 的职责
- **改写响应** —— 响应侧是纯文本，无需处理
- **PDF / 音频** —— 首版不做。文档转出的文字容易撑爆单模态模型上下文，需要先定长度策略
- **通用 JSON 树遍历找图片** —— 设计文档明确否决过。会误伤长得像图片部件的业务字段
- **下载远程 URL 图片** —— hash 用 URL 字符串本身，图片交给视觉模型自己取
