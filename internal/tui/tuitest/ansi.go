package tuitest

import (
	"regexp"
	"testing"
)

// ANSIStart is the escape sequence prefix found in styled terminal output.
const ANSIStart = "\x1b["

// ForceColorProfile is kept for tests that need styled output. Lip Gloss v2
// no longer uses a global color profile; rendered content is deterministic.
func ForceColorProfile(t *testing.T) {
	t.Helper()
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func StripANSI(s string) string {
	return ansiPattern.ReplaceAllString(s, "")
}
