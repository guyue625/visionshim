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
