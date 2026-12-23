//go:build !darwin && !windows

package export

// Linux and the supported BSDs do not expose a portable OS download-origin
// marker. The strict passive-type allowlist remains the opening boundary.
func MarkUntrusted(string) error { return nil }
