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
