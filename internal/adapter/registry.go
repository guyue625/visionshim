package adapter

import "strings"

// byPath maps a request path to the adapter for that format. Selection is by
// path, never by model name: the endpoint the client chose tells us the format.
var byPath = map[string]Adapter{
	"/v1/chat/completions": OpenAI{},
	"/v1/messages":         Claude{},
}

// ForPath returns the adapter registered for path, if any. A path with no
// adapter is a pass-through route.
func ForPath(path string) (Adapter, bool) {
	normalized := path
	if len(normalized) > 1 {
		normalized = strings.TrimSuffix(normalized, "/")
	}
	ad, ok := byPath[normalized]
	return ad, ok
}
