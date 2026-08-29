// Package vision turns media bytes into text descriptions. It knows nothing
// about request JSON shapes; that belongs to the adapter package.
package vision

// Image is one image to describe: inline bytes, or a remote URL we deliberately
// do not download.
type Image struct {
	MIMEType string
	Data     []byte
	URL      string
}

// Config configures the vision endpoint and model.
type Config struct {
	BaseURL string
	APIKey  string
	Model   string
	Prompt  string
}
