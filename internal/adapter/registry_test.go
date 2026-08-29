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
