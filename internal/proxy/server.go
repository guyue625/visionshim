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
