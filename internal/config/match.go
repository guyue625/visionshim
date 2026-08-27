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
