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
