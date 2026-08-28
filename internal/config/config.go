package config

import (
	"fmt"
	"net"
	"net/url"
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

	if errValidate := cfg.validate(); errValidate != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, errValidate)
	}

	return &cfg, nil
}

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
