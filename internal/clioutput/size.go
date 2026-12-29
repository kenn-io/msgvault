// Package clioutput formats values shared by command groups.
package clioutput

import (
	"fmt"
	"strconv"
)

// FormatSize displays a byte count in compact binary units.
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

// FormatCount formats a number with thousand separators.
func FormatCount(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}

	// Format with commas
	s := strconv.FormatInt(n, 10)
	result := make([]byte, 0, len(s)+(len(s)-1)/3)
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			result = append(result, ',')
		}
		result = append(result, s[i]) // s is ASCII decimal digits
	}
	return string(result)
}
