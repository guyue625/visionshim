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
