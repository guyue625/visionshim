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
