// Package clioutput formats sizes and JSON for msgvault commands.
package clioutput

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
)

// FormatSize formats a byte count in compact binary units.
func FormatSize(bytes int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
		TB = 1024 * GB
	)

	switch {
	case float64(bytes) >= 1023.95*GB:
		return fmt.Sprintf("%.1fT", float64(bytes)/float64(TB))
	case float64(bytes) >= 1023.95*MB:
		return fmt.Sprintf("%.1fG", float64(bytes)/float64(GB))
	case float64(bytes) >= 1023.95*KB:
		return fmt.Sprintf("%.1fM", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1fK", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// PrintJSON writes indented JSON with deterministic key order.
func PrintJSON(w io.Writer, value any) error {
	encoder := jsontext.NewEncoder(w, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))
	return json.MarshalEncode(encoder, value, json.Deterministic(true))
}
