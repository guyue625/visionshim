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
