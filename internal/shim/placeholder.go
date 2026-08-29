// Package shim orchestrates image description: locate, describe, replace.
// It never touches HTTP.
package shim

import "fmt"

// errEmptyDescription marks a describer that returned success with no text.
var errEmptyDescription = fmt.Errorf("vision model returned an empty description")

// failurePlaceholder is substituted when we tried to describe an image and could
// not. It carries the reason so the model can be honest about what it cannot see
// and the operator can tell which stage broke.
func failurePlaceholder(err error) string {
	reason := "unknown error"
	if err != nil {
		reason = err.Error()
	}
	return fmt.Sprintf("[图片解析失败: %s]", reason)
}

// skippedPlaceholder is substituted when we deliberately did not look at an
// image because the per-request vision-call limit was reached. This is NOT a
// failure, and must not be worded as one.
func skippedPlaceholder(maxImages int) string {
	return fmt.Sprintf("[图片未解析: 超过单请求上限 %d 张]", maxImages)
}
