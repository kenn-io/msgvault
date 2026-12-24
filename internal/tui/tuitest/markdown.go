package tuitest

import (
	"strings"
)

func PlainMarkdownLines(lines []string) []string {
	plain := make([]string, len(lines))
	for i, line := range lines {
		plain[i] = strings.TrimSpace(StripANSI(line))
	}
	return plain
}
